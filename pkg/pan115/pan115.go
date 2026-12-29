// Package pan115 resolves 115 cloud-transcoded HLS variants for local files
// by talking to the 115 app APIs directly (proapi.115.com), authenticated by
// a configured account cookie string:
//
//   - file search (pickcode lookup by basename+size):
//     GET /android/2.0/ufile/search
//   - transcoded variant URLs:
//     POST /android/2.0/video/play (returns per-definition m3u8 URLs)
//
// Playlist/segment fetches go to 115 CDN hosts using the android app
// User-Agent the URLs were issued for.
//
// Rate limiting is deliberate: API calls are serialized at one per second,
// results are cached (pickcodes indefinitely, variant lists for 24h, misses
// for 1h), and repeated failures open a circuit breaker so a sick or
// rate-limited account is left alone instead of being hammered.
package pan115

import (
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
	envCookies     = "STASH_PAN115_COOKIES"
	envCookiesPath = "STASH_PAN115_COOKIES_PATH"

	apiInterval      = time.Second
	qualTTL          = 24 * time.Hour
	qualNegativeTTL  = time.Hour
	breakerCooldown  = 10 * time.Minute
	breakerThreshold = 3

	// VideoUA is the 115 android app User-Agent the transcoded URLs are
	// issued for and must be fetched with.
	VideoUA = "Mozilla/5.0 115disk/37.2.2 115Browser/37.2.2 115wangpan_android/37.2.2"

	defaultAPIBase = "https://proapi.115.com"
	defaultQRBase  = "https://qrcodeapi.115.com"

	// sessionProbeTTL bounds how often CheckSession probes session health
	// (via a cheap search call); results between probes come from the
	// passive expiry flag.
	sessionProbeTTL = time.Minute
	// errnoLoginTimeout is 115's "session expired, log in again" code.
	errnoLoginTimeout = 990001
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

// SupportedDefinition reports whether a 115 definition code is exposed for
// playback. Only the cloud-transcoded 720p (3), 1080p (4) and 4K (5)
// variants are offered; anything else the API returns (e.g. SD 480p or
// original-size) is filtered out — originals are reached via direct stream.
func SupportedDefinition(definition int) bool {
	switch definition {
	case 3, 4, 5:
		return true
	default:
		return false
	}
}

// DefaultOrder returns the supported variants ordered for default playback:
// 1080p (definition 4, when present) first, then descending by definition.
// Unsupported definitions are dropped.
func DefaultOrder(variants []Variant) []Variant {
	out := make([]Variant, 0, len(variants))
	rest := make([]Variant, 0, len(variants))
	for _, v := range variants {
		switch {
		case !SupportedDefinition(v.Definition):
			// dropped
		case v.Definition == DefaultDefinition:
			out = append(out, v)
		default:
			rest = append(rest, v)
		}
	}
	sort.Slice(rest, func(i, j int) bool { return rest[i].Definition > rest[j].Definition })
	return append(out, rest...)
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

// Client resolves 115 variants directly against the 115 app APIs using a
// configured account cookie string. Safe for concurrent use.
type Client struct {
	cookies string
	userID  string

	apiBase string
	qrBase  string

	apiHTTP     *http.Client
	segmentHTTP *http.Client

	apiMu sync.Mutex // serializes API calls (throttle, breaker)

	mu             sync.Mutex
	nextCall       time.Time
	breakUntil     time.Time
	consecFail     int
	picks          map[fileKey]pickEntry
	quals          map[string]qualEntry
	sessionExpired bool
	probeAt        time.Time
	probeOK        bool
	probeKnown     bool
}

// New creates a Client authenticated by the given 115 cookie string
// ("UID=...; CID=...; SEID=...; KID=...").
func New(cookies string) *Client {
	cookies = strings.TrimSpace(cookies)
	return &Client{
		cookies:     cookies,
		userID:      userIDFromCookies(cookies),
		apiBase:     defaultAPIBase,
		qrBase:      defaultQRBase,
		apiHTTP:     &http.Client{Timeout: 15 * time.Second},
		segmentHTTP: &http.Client{},
		picks:       make(map[fileKey]pickEntry),
		quals:       make(map[string]qualEntry),
	}
}

func cookiesFromEnv() string {
	if v := strings.TrimSpace(os.Getenv(envCookies)); v != "" {
		return v
	}
	if p := strings.TrimSpace(os.Getenv(envCookiesPath)); p != "" {
		if b, err := os.ReadFile(p); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return ""
}

var defaultClient = New(cookiesFromEnv())

// Default returns the env-configured shared client.
func Default() *Client { return defaultClient }

// Enabled reports whether 115 credentials are configured.
func (c *Client) Enabled() bool {
	c.apiMu.Lock()
	defer c.apiMu.Unlock()
	return c.cookies != ""
}

// Enrolled reports whether this instance is currently bound to a 115
// account (credentials loaded from env/file or a QR enrollment).
func (c *Client) Enrolled() bool { return c.Enabled() }

// SetCookies hot-swaps the account cookies (e.g. after QR enrollment or
// renewal) and drops pickcode/variant caches from the previous credentials.
func (c *Client) SetCookies(cookies string) {
	c.apiMu.Lock()
	defer c.apiMu.Unlock()
	c.cookies = strings.TrimSpace(cookies)
	c.userID = userIDFromCookies(c.cookies)
	c.mu.Lock()
	c.picks = make(map[fileKey]pickEntry)
	c.quals = make(map[string]qualEntry)
	c.sessionExpired = false
	c.probeKnown = false
	c.probeOK = false
	c.probeAt = time.Time{}
	c.mu.Unlock()
	c.nextCall = time.Time{}
	c.breakUntil = time.Time{}
	c.consecFail = 0
}

// AllowedUserID returns the numeric user id from the configured cookies
// (the UID value before "_"), or "" when unconfigured/unparseable.
func (c *Client) AllowedUserID() string {
	c.apiMu.Lock()
	defer c.apiMu.Unlock()
	return c.userID
}

func userIDFromCookies(cookies string) string {
	for _, part := range strings.Split(cookies, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "UID=") {
			v := strings.TrimSpace(strings.TrimPrefix(part, "UID="))
			if i := strings.Index(v, "_"); i >= 0 {
				return v[:i]
			}
			return v
		}
	}
	return ""
}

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
	res, err := c.searchEntries(keyword)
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
	urls, err := c.fetchVideoURLs(pickcode)
	if err != nil {
		return Qualities{}, err
	}
	q := Qualities{UserAgent: VideoUA}
	for def, u := range urls {
		if !SupportedDefinition(def) {
			continue
		}
		q.Variants = append(q.Variants, Variant{Definition: def, URL: u})
	}
	sort.Slice(q.Variants, func(i, j int) bool { return q.Variants[i].Definition > q.Variants[j].Definition })

	c.mu.Lock()
	c.quals[pickcode] = qualEntry{quals: q, fetchedAt: time.Now(), negative: len(q.Variants) == 0}
	c.mu.Unlock()
	return q, nil
}

// apiCall performs one throttled, serialized 115 app-API request and decodes
// the JSON response object.
func (c *Client) apiCall(method, urlPath string, params url.Values) (map[string]any, error) {
	c.apiMu.Lock()
	defer c.apiMu.Unlock()

	if err := c.throttleLocked(); err != nil {
		return nil, err
	}
	u := urlPath
	if !strings.HasPrefix(u, "http") {
		u = strings.TrimSuffix(c.apiBase, "/") + urlPath
	}
	var body io.Reader
	if method == http.MethodGet {
		if encoded := params.Encode(); encoded != "" {
			u += "?" + encoded
		}
	} else {
		body = strings.NewReader(params.Encode())
	}
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cookie", c.cookies)
	req.Header.Set("User-Agent", VideoUA)
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.apiHTTP.Do(req)
	if err != nil {
		c.noteFailureLocked()
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		c.noteFailureLocked()
		return nil, err
	}
	if resp.StatusCode >= 400 {
		c.noteFailureLocked()
		return nil, fmt.Errorf("pan115: 115 API HTTP %d", resp.StatusCode)
	}
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		c.noteFailureLocked()
		return nil, fmt.Errorf("pan115: invalid 115 API response: %w", err)
	}
	c.noteSuccessLocked()
	return parsed, nil
}

// SessionState describes the health of the configured 115 session.
type SessionState string

const (
	SessionNone    SessionState = "none"    // no credentials configured
	SessionOK      SessionState = "ok"      // session verified live
	SessionExpired SessionState = "expired" // credentials present but rejected by 115
	SessionUnknown SessionState = "unknown" // enrolled, health not yet known
)

// noteSessionState records passive expiry evidence from an API response:
// state:false with errno 990001 / a re-login message marks the session
// expired; state:true clears it.
func (c *Client) noteSessionState(resp map[string]any) {
	state, _ := resp["state"].(bool)
	c.mu.Lock()
	defer c.mu.Unlock()
	if state {
		c.sessionExpired = false
		return
	}
	errno, _ := resp["errno"].(float64)
	msg, _ := resp["error"].(string)
	if int(errno) == errnoLoginTimeout || strings.Contains(msg, "重新登录") || strings.Contains(msg, "登录超时") {
		c.sessionExpired = true
	}
}

// SessionState returns the last known session health without probing.
func (c *Client) SessionState() SessionState {
	if !c.Enabled() {
		return SessionNone
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionExpired {
		return SessionExpired
	}
	if c.probeKnown && c.probeOK && time.Since(c.probeAt) < 5*time.Minute {
		return SessionOK
	}
	return SessionUnknown
}

// CheckSession returns session health, probing with a cheap search call
// when the cached probe is stale (older than sessionProbeTTL) and the
// circuit breaker is closed. The search endpoint is the probe because it
// answers state:false/errno 990001 for expired sessions (the my.115.com
// status endpoint now returns an HTML page, and open/user/info answers
// state:true even for expired sessions). The probe rides the normal API
// throttle/breaker via apiCall.
func (c *Client) CheckSession() SessionState {
	if !c.Enabled() {
		return SessionNone
	}
	c.mu.Lock()
	if c.probeKnown && time.Since(c.probeAt) < sessionProbeTTL {
		state := SessionUnknown
		switch {
		case c.sessionExpired:
			state = SessionExpired
		case c.probeOK:
			state = SessionOK
		}
		c.mu.Unlock()
		return state
	}
	breakerOpen := time.Now().Before(c.breakUntil)
	c.mu.Unlock()
	if breakerOpen {
		return c.SessionState()
	}
	params := url.Values{}
	params.Set("aid", "1")
	params.Set("cid", "0")
	params.Set("limit", "1")
	params.Set("offset", "0")
	params.Set("show_dir", "1")
	params.Set("search_value", "pan115-health-check")
	resp, err := c.apiCall(http.MethodGet, "/android/2.0/ufile/search", params)
	c.mu.Lock()
	c.probeAt = time.Now()
	if err != nil {
		c.probeKnown = false
		c.mu.Unlock()
		return SessionUnknown
	}
	c.mu.Unlock()
	c.noteSessionState(resp)
	state, _ := resp["state"].(bool)
	c.mu.Lock()
	c.probeKnown = true
	c.probeOK = state
	expired := c.sessionExpired
	c.mu.Unlock()
	if state {
		return SessionOK
	}
	if expired {
		return SessionExpired
	}
	return SessionUnknown
}

func apiStateError(resp map[string]any) (msg string, failed bool) {
	if st, ok := resp["state"].(bool); ok && !st {
		if e, ok := resp["error"].(string); ok {
			return e, true
		}
		return "request failed", true
	}
	return "", false
}

// searchEntries calls GET /android/2.0/ufile/search and returns its data payload.
func (c *Client) searchEntries(keyword string) (any, error) {
	params := url.Values{}
	params.Set("aid", "1")
	params.Set("cid", "0")
	params.Set("limit", "50")
	params.Set("offset", "0")
	params.Set("show_dir", "1")
	params.Set("search_value", keyword)
	resp, err := c.apiCall(http.MethodGet, "/android/2.0/ufile/search", params)
	if err != nil {
		return nil, err
	}
	c.noteSessionState(resp)
	if msg, failed := apiStateError(resp); failed {
		return nil, fmt.Errorf("pan115: search failed: %s", msg)
	}
	return resp["data"], nil
}

// fetchVideoURLs calls POST /android/2.0/video/play with an RSA/XOR-encrypted
// payload (see cipher.go) and returns definition -> transcoded m3u8 URL from
// the encrypted response. A still-transcoding file returns an empty map
// (fail-open: no 115 endpoints).
func (c *Client) fetchVideoURLs(pickcode string) (map[int]string, error) {
	c.apiMu.Lock()
	uid := c.userID
	c.apiMu.Unlock()
	uidJSON := strconv.Quote(uid)
	if n, err := strconv.ParseInt(uid, 10, 64); err == nil {
		uidJSON = strconv.FormatInt(n, 10)
	}
	payload := fmt.Sprintf(`{"pickcode":%s,"user_id":%s,"local":0}`, strconv.Quote(pickcode), uidJSON)
	enc, err := rsaEncryptPayload([]byte(payload))
	if err != nil {
		return nil, err
	}
	params := url.Values{}
	params.Set("data", enc)
	resp, err := c.apiCall(http.MethodPost, "/android/2.0/video/play", params)
	if err != nil {
		return nil, err
	}
	c.noteSessionState(resp)
	state, _ := resp["state"].(bool)
	errno, _ := resp["errno"].(float64)
	msg, _ := resp["error"].(string)
	if !state && strings.Contains(msg, "转码中") {
		return map[int]string{}, nil
	}
	if state || int(errno) == 409 {
		dataStr, _ := resp["data"].(string)
		if dataStr == "" {
			return map[int]string{}, nil
		}
		plain, err := rsaDecryptPayload(dataStr)
		if err != nil {
			if !state {
				return map[int]string{}, nil
			}
			return nil, err
		}
		var dataObj map[string]any
		if err := json.Unmarshal(plain, &dataObj); err != nil {
			return nil, fmt.Errorf("pan115: invalid video/play payload: %w", err)
		}
		return parseVideoURLs(dataObj), nil
	}
	return nil, fmt.Errorf("pan115: video/play failed: %s", msg)
}

// throttleLocked enforces the 1/sec 115 API budget and the circuit breaker.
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

// parseSearchResult finds the entry matching basename+size anywhere in the
// 115 search response shape (app API fields fn/fs/pc, tolerating name/size/
// pick_code spellings).
func parseSearchResult(v any, basename string, size int64) (pickcode, sha1 string, found bool) {
	var walk func(n any) bool
	walk = func(n any) bool {
		switch t := n.(type) {
		case map[string]any:
			if entryString(t, "fn", "name", "file_name") == basename && entryInt64(t, "fs", "size", "file_size") == size {
				if pc := entryString(t, "pc", "pick_code", "pickcode"); pc != "" {
					pickcode = pc
					sha1 = entryString(t, "sha1")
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

func entryString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func entryInt64(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			return int64(v)
		case string:
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return n
			}
		}
	}
	return 0
}

// parseVideoURLs extracts definition->URL from a decrypted video/play data
// object: {video_url:[{definition,url}, ...]}.
func parseVideoURLs(data map[string]any) map[int]string {
	urls := map[int]string{}
	if data == nil {
		return urls
	}
	list, _ := data["video_url"].([]any)
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		u := entryString(m, "url")
		if u != "" && strings.HasPrefix(u, "http") {
			urls[int(entryInt64(m, "definition"))] = u
		}
	}
	return urls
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
