// Package pan115 resolves 115 cloud-transcoded HLS variants for local files
// through a 115 MCP gateway server.
//
// Stash itself never talks to 115 directly for metadata: pickcode lookup and
// variant URL resolution are MCP tools/call requests to the gateway
// (115-search_files and 115-get_m3u8_urls). Only playlist/segment fetches go
// to 115 CDN hosts, using the User-Agent returned by the gateway.
//
// Rate limiting is deliberate: gateway API calls are serialized at one per
// second, results are cached (pickcodes indefinitely, variant lists for 24h,
// misses for 1h), and repeated gateway failures open a circuit breaker so a
// sick or rate-limited account is left alone instead of being hammered.
package pan115

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	envURL   = "STASH_PAN115_MCP_URL"
	envToken = "STASH_PAN115_MCP_TOKEN"

	apiInterval       = time.Second
	qualTTL           = 24 * time.Hour
	qualNegativeTTL   = time.Hour
	breakerCooldown   = 10 * time.Minute
	breakerThreshold  = 3
	gatewayToolSearch = "115-search_files"
	gatewayToolM3U8   = "115-get_m3u8_urls"
)

var errBreakerOpen = errors.New("pan115: circuit breaker open, backing off")

// Variant is one cloud-transcoded quality for a file.
type Variant struct {
	Definition int
	URL        string
}

// Qualities is the variant list for one pickcode.
type Qualities struct {
	Variants  []Variant // sorted by definition, descending
	UserAgent string
}

// DefinitionLabel returns a human-readable label for a definition code.
// DefaultDefinition is the 115 definition preferred for default playback.
const DefaultDefinition = 4

// DefaultOrder returns variants ordered for default playback: 1080p
// (definition 4, when present) first, then descending by definition, with
// original-size (100) last.
func DefaultOrder(variants []Variant) []Variant {
	out := make([]Variant, 0, len(variants))
	rest := make([]Variant, 0, len(variants))
	var orig []Variant
	for _, v := range variants {
		switch {
		case v.Definition == DefaultDefinition:
			out = append(out, v)
		case v.Definition == 100:
			orig = append(orig, v)
		default:
			rest = append(rest, v)
		}
	}
	sort.Slice(rest, func(i, j int) bool { return rest[i].Definition > rest[j].Definition })
	return append(append(out, rest...), orig...)
}

func DefinitionLabel(definition int) string {
	switch definition {
	case 1:
		return "SD 480p"
	case 3:
		return "HD 720p"
	case 4:
		return "1080p"
	case 5:
		return "4K"
	case 100:
		return "Original (transcoded)"
	default:
		return strconv.Itoa(definition)
	}
}

type fileKey struct {
	basename string
	size     int64
}

type pickEntry struct {
	pickcode string // empty means searched, not found (cached forever)
	sha1     string
}

type qualEntry struct {
	quals     Qualities
	fetchedAt time.Time
	negative  bool
}

// Client resolves 115 variants through an MCP gateway. Safe for concurrent use.
type Client struct {
	baseURL string
	token   string

	apiHTTP     *http.Client
	segmentHTTP *http.Client

	apiMu sync.Mutex // serializes gateway calls (init, throttle, rpc)

	mu         sync.Mutex
	sessionID  string
	nextID     int
	nextCall   time.Time
	breakUntil time.Time
	consecFail int
	picks      map[fileKey]pickEntry
	quals      map[string]qualEntry
}

// New creates a Client for the given MCP gateway endpoint.
func New(baseURL, token string) *Client {
	return &Client{
		baseURL:     baseURL,
		token:       token,
		apiHTTP:     &http.Client{Timeout: 15 * time.Second},
		segmentHTTP: &http.Client{},
		picks:       make(map[fileKey]pickEntry),
		quals:       make(map[string]qualEntry),
	}
}

var defaultClient = New(os.Getenv(envURL), os.Getenv(envToken))

// Default returns the env-configured shared client.
func Default() *Client { return defaultClient }

// Enabled reports whether a gateway endpoint is configured.
func (c *Client) Enabled() bool { return c.baseURL != "" }

// QualitiesForFile returns cached or freshly resolved transcoded variants for
// the file with the given basename/size, plus its pickcode. A file with no
// match or no variants returns empty Qualities and a nil error.
func (c *Client) QualitiesForFile(basename string, size int64) (Qualities, string, error) {
	key := fileKey{basename: basename, size: size}

	c.mu.Lock()
	if e, ok := c.picks[key]; ok && e.pickcode == "" {
		c.mu.Unlock()
		return Qualities{}, "", nil
	}
	c.mu.Unlock()

	pickcode, err := c.pickcodeFor(key)
	if err != nil || pickcode == "" {
		return Qualities{}, pickcode, err
	}

	c.mu.Lock()
	if e, ok := c.quals[pickcode]; ok {
		ttl := qualTTL
		if e.negative {
			ttl = qualNegativeTTL
		}
		if time.Since(e.fetchedAt) < ttl {
			c.mu.Unlock()
			return e.quals, pickcode, nil
		}
	}
	c.mu.Unlock()

	quals, err := c.fetchQualities(pickcode)
	if err != nil {
		return Qualities{}, pickcode, err
	}
	return quals, pickcode, nil
}

// UserAgentForPickcode returns the UA strings were issued for, if cached.
func (c *Client) UserAgentForPickcode(pickcode string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.quals[pickcode]
	if !ok || e.negative {
		return "", false
	}
	return e.quals.UserAgent, true
}

// Invalidate drops cached variants for a pickcode (e.g. upstream 403).
func (c *Client) Invalidate(pickcode string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.quals, pickcode)
}

func (c *Client) pickcodeFor(key fileKey) (string, error) {
	c.mu.Lock()
	e, ok := c.picks[key]
	c.mu.Unlock()
	if ok {
		return e.pickcode, nil
	}

	// Search by filename stem; a full filename with spaces/specials matches
	// less reliably in the upstream search.
	keyword := strings.TrimSuffix(key.basename, path.Ext(key.basename))
	if keyword == "" {
		keyword = key.basename
	}
	res, err := c.callTool(gatewayToolSearch, map[string]any{
		"keyword": keyword,
		"limit":   20,
	})
	if err != nil {
		return "", err
	}
	pick, sha1, found := parseSearchResult(res, key.basename, key.size)

	c.mu.Lock()
	c.picks[key] = pickEntry{pickcode: pick, sha1: sha1}
	c.mu.Unlock()
	if !found {
		return "", nil
	}
	return pick, nil
}

func (c *Client) fetchQualities(pickcode string) (Qualities, error) {
	res, err := c.callTool(gatewayToolM3U8, map[string]any{"pick_code": pickcode})
	if err != nil {
		return Qualities{}, err
	}
	urls, ua := parseM3U8Result(res)
	q := Qualities{UserAgent: ua}
	for def, u := range urls {
		q.Variants = append(q.Variants, Variant{Definition: def, URL: u})
	}
	sort.Slice(q.Variants, func(i, j int) bool { return q.Variants[i].Definition > q.Variants[j].Definition })

	c.mu.Lock()
	c.quals[pickcode] = qualEntry{quals: q, fetchedAt: time.Now(), negative: len(q.Variants) == 0}
	c.mu.Unlock()
	return q, nil
}

// callTool performs one throttled MCP tools/call against the gateway.
func (c *Client) callTool(name string, args map[string]any) (any, error) {
	c.apiMu.Lock()
	defer c.apiMu.Unlock()

	if err := c.throttleLocked(); err != nil {
		return nil, err
	}
	if err := c.ensureInitializedLocked(); err != nil {
		c.noteFailureLocked()
		return nil, err
	}
	res, err := c.rpcLocked("tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		c.mu.Lock()
		c.sessionID = ""
		c.mu.Unlock()
		c.noteFailureLocked()
		return nil, err
	}
	c.noteSuccessLocked()
	return parseToolResult(res)
}

// throttleLocked enforces the 1/sec gateway budget and the circuit breaker.
// Caller must hold apiMu.
func (c *Client) throttleLocked() error {
	c.mu.Lock()
	if time.Now().Before(c.breakUntil) {
		c.mu.Unlock()
		return errBreakerOpen
	}
	now := time.Now()
	wait := time.Duration(0)
	if now.Before(c.nextCall) {
		wait = c.nextCall.Sub(now)
	}
	c.nextCall = now.Add(wait).Add(apiInterval)
	c.mu.Unlock()
	if wait > 0 {
		time.Sleep(wait)
	}
	return nil
}

func (c *Client) noteFailureLocked() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.consecFail++
	if c.consecFail >= breakerThreshold {
		c.breakUntil = time.Now().Add(breakerCooldown)
		c.consecFail = 0
	}
}

func (c *Client) noteSuccessLocked() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.consecFail = 0
}

func (c *Client) ensureInitializedLocked() error {
	c.mu.Lock()
	ready := c.sessionID != ""
	c.mu.Unlock()
	if ready {
		return nil
	}
	if _, err := c.rpcLocked("initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "stash-pan115", "version": "1.0"},
	}); err != nil {
		return err
	}
	// Best-effort; stateless servers may not need the notification.
	_, _ = c.rpcLocked("notifications/initialized", nil)
	return nil
}

func (c *Client) rpcLocked(method string, params any) (any, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	sid := c.sessionID
	c.mu.Unlock()

	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, c.baseURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.token != "" {
		req.Header.Set("Authorization", c.token)
	}
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	resp, err := c.apiHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if s := resp.Header.Get("Mcp-Session-Id"); s != "" {
		c.mu.Lock()
		c.sessionID = s
		c.mu.Unlock()
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("pan115: gateway %s HTTP %d", method, resp.StatusCode)
	}
	parsed := parseRPCBody(body)
	if e, ok := parsed["error"]; ok && e != nil {
		return nil, fmt.Errorf("pan115: gateway %s error: %v", method, e)
	}
	if r, ok := parsed["result"]; ok {
		return r, nil
	}
	return parsed, nil
}

func parseRPCBody(body []byte) map[string]any {
	text := strings.TrimSpace(string(body))
	// SSE framing: last data: line wins.
	last := ""
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "data:") {
			last = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
	}
	if last != "" {
		text = last
	}
	out := map[string]any{}
	_ = json.Unmarshal([]byte(text), &out)
	return out
}

func parseToolResult(result any) (any, error) {
	m, ok := result.(map[string]any)
	if !ok {
		return result, nil
	}
	if sc, ok := m["structuredContent"]; ok && sc != nil {
		return sc, nil
	}
	if content, ok := m["content"].([]any); ok {
		for _, item := range content {
			im, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if txt, ok := im["text"].(string); ok && txt != "" {
				var v any
				if err := json.Unmarshal([]byte(txt), &v); err == nil {
					return v, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("pan115: unparsable gateway tool result: %T", result)
}

// parseSearchResult finds the entry matching basename+size anywhere in the
// gateway's search response shape.
func parseSearchResult(v any, basename string, size int64) (pickcode, sha1 string, found bool) {
	var walk func(n any) bool
	walk = func(n any) bool {
		switch t := n.(type) {
		case map[string]any:
			name, _ := t["name"].(string)
			sz, _ := t["size"].(float64)
			if name == basename && int64(sz) == size {
				if pc, ok := t["pick_code"].(string); ok && pc != "" {
					pickcode = pc
					sha1, _ = t["sha1"].(string)
					return true
				}
				if pc, ok := t["pickcode"].(string); ok && pc != "" {
					pickcode = pc
					sha1, _ = t["sha1"].(string)
					return true
				}
			}
			for _, val := range t {
				if walk(val) {
					return true
				}
			}
		case []any:
			for _, val := range t {
				if walk(val) {
					return true
				}
			}
		}
		return false
	}
	found = walk(v)
	return pickcode, sha1, found
}

// parseM3U8Result extracts definition->URL and User-Agent from the gateway's
// get_m3u8_urls response: {data:{urls:{"4":"https://…"},headers:{…}}}.
func parseM3U8Result(v any) (map[int]string, string) {
	urls := map[int]string{}
	ua := ""
	var walk func(n any)
	walk = func(n any) {
		switch t := n.(type) {
		case map[string]any:
			if raw, ok := t["urls"].(map[string]any); ok {
				for k, val := range raw {
					if s, ok := val.(string); ok && strings.HasPrefix(s, "http") {
						if def, err := strconv.Atoi(k); err == nil {
							urls[def] = s
						}
					}
				}
			}
			if hdrs, ok := t["headers"].(map[string]any); ok {
				if s, ok := hdrs["User-Agent"].(string); ok {
					ua = s
				} else if s, ok := hdrs["user-agent"].(string); ok {
					ua = s
				}
			}
			for _, val := range t {
				walk(val)
			}
		case []any:
			for _, val := range t {
				walk(val)
			}
		}
	}
	walk(v)
	return urls, ua
}

// FetchVariantPlaylist GETs one upstream variant playlist with the given UA.
func (c *Client) FetchVariantPlaylist(ctx context.Context, variantURL, userAgent string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, variantURL, nil)
	if err != nil {
		return "", err
	}
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	resp, err := c.segmentHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("pan115: variant playlist HTTP %d", resp.StatusCode)
	}
	return string(body), nil
}

// FetchMediaPlaylist GETs a variant playlist, following one level of master
// playlist (115 definition URLs return a master whose STREAM-INF entry points
// at the media playlist). Returns the media playlist body and the effective
// URL to resolve relative segment URIs against.
func (c *Client) FetchMediaPlaylist(ctx context.Context, variantURL, userAgent string) (string, string, error) {
	body, err := c.FetchVariantPlaylist(ctx, variantURL, userAgent)
	if err != nil {
		return "", "", err
	}
	if strings.Contains(body, "#EXTINF") || !strings.Contains(body, "#EXT-X-STREAM-INF") {
		return body, variantURL, nil
	}
	sub, ok := firstStreamInfURI(body)
	if !ok {
		return "", "", fmt.Errorf("pan115: master playlist without variant URI")
	}
	base, err := url.Parse(variantURL)
	if err != nil {
		return "", "", err
	}
	ref, err := base.Parse(sub)
	if err != nil {
		return "", "", err
	}
	subURL := ref.String()
	subBody, err := c.FetchVariantPlaylist(ctx, subURL, userAgent)
	if err != nil {
		return "", "", err
	}
	return subBody, subURL, nil
}

func firstStreamInfURI(body string) (string, bool) {
	lines := strings.Split(body, "\n")
	for i, ln := range lines {
		if strings.HasPrefix(strings.TrimSpace(ln), "#EXT-X-STREAM-INF") {
			for _, next := range lines[i+1:] {
				if t := strings.TrimSpace(next); t != "" {
					return t, true
				}
			}
			return "", false
		}
	}
	return "", false
}

// FetchSegment GETs one upstream segment/key with the given UA. Caller closes Body.
func (c *Client) FetchSegment(ctx context.Context, segURL, userAgent string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, segURL, nil)
	if err != nil {
		return nil, err
	}
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	return c.segmentHTTP.Do(req)
}

// RewritePlaylist rewrites segment/key/map URIs in a variant playlist to the
// local segment proxy (segBase?u=<absolute upstream URL>&pc=<pickcode>…),
// preserving carry query params (auth signing) on every rewritten URL.
func RewritePlaylist(body, variantURL, segBase, pickcode string, carry url.Values) string {
	base, _ := url.Parse(variantURL)
	makeSeg := func(ref string) string {
		abs := ref
		if base != nil {
			if u, err := url.Parse(ref); err == nil {
				abs = base.ResolveReference(u).String()
			}
		}
		q := url.Values{}
		for k, vs := range carry {
			for _, v := range vs {
				q.Add(k, v)
			}
		}
		q.Set("pc", pickcode)
		q.Set("u", abs)
		return segBase + "?" + q.Encode()
	}

	lines := strings.Split(body, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			lines[i] = rewriteURIAttr(line, makeSeg)
			continue
		}
		lines[i] = makeSeg(trimmed)
	}
	return strings.Join(lines, "\n")
}

func rewriteURIAttr(line string, makeSeg func(string) string) string {
	start := strings.Index(line, `URI="`)
	if start < 0 {
		return line
	}
	rest := line[start+len(`URI="`):]
	end := strings.Index(rest, `"`)
	if end < 0 {
		return line
	}
	return line[:start] + `URI="` + makeSeg(rest[:end]) + rest[end:]
}
