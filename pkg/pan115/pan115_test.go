package pan115

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testBasename = "demo-010123-01 test video_2023-01-01.mp4"
const testSize = int64(1825775250)

const testCookies = "UID=12345_testuid; CID=testcid; SEID=testseid; KID=testkid"

type fakeProapi struct {
	searchCalls int32
	videoCalls  int32
	variantBase string
	transcoding bool
	definitions []int

	searchExpired atomic.Bool // search answers errno 990001 login-timeout
	statusState   atomic.Bool // /status-probe state (default false; tests set it)
}

func (g *fakeProapi) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/status-probe", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"state": g.statusState.Load()})
	})
	mux.HandleFunc("/android/2.0/ufile/search", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "UID=12345_testuid") || r.Header.Get("User-Agent") != VideoUA {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		atomic.AddInt32(&g.searchCalls, 1)
		if g.searchExpired.Load() {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": false,
				"errno": 990001,
				"error": "登录超时，请重新登录。",
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": true,
			"data": []any{
				map[string]any{"fn": "other.mp4", "fs": "123", "pc": "otherpick", "sha1": "AAAA"},
				map[string]any{"fn": testBasename, "fs": "1825775250", "pc": "pick123", "sha1": "ABCDEF0123"},
			},
		})
	})
	mux.HandleFunc("/android/2.0/video/play", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		plain, err := fakeDecryptRequest(r.Form.Get("data"))
		if err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var payload map[string]any
		if err := json.Unmarshal(plain, &payload); err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if payload["pickcode"] != "pick123" || fmt.Sprint(payload["user_id"]) != "12345" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		atomic.AddInt32(&g.videoCalls, 1)
		w.Header().Set("Content-Type", "application/json")
		if g.transcoding {
			_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "error": "转码中，请稍后再试"})
			return
		}
		defs := g.definitions
		if len(defs) == 0 {
			defs = []int{4, 5}
		}
		entries := []any{}
		for _, d := range defs {
			entries = append(entries, map[string]any{"definition": d, "url": fmt.Sprintf("%s/%d.m3u8", g.variantBase, d)})
		}
		dataJSON, _ := json.Marshal(map[string]any{"video_url": entries})
		enc, err := fakeEncryptResponse(dataJSON)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": enc})
	})
	return mux
}

func newTestClient(apiURL string) *Client {
	installTestRSAKeys()
	c := New(testCookies)
	c.apiBase = apiURL
	return c
}

// The 115 cipher is asymmetric: the client pubkey-encrypts requests (server
// decrypts with its private key) and pubkey-decrypts responses (server
// private-encrypts). Tests swap in a generated keypair and simulate the
// server side of both directions.
var (
	testRSAOnce sync.Once
	testRSAPriv *rsa.PrivateKey
)

func installTestRSAKeys() {
	testRSAOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 1024)
		if err != nil {
			panic(err)
		}
		testRSAPriv = k
		rsaModulus = k.PublicKey.N
		rsaExponent = int64(k.PublicKey.E)
	})
}

func fakeDecryptRequest(enc string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return nil, err
	}
	var inner []byte
	for start := 0; start < len(raw); {
		end := min(start+128, len(raw))
		dec, err := rsa.DecryptPKCS1v15(rand.Reader, testRSAPriv, raw[start:end])
		if err != nil {
			return nil, err
		}
		inner = append(inner, dec...)
		start = end
	}
	if len(inner) < 16 {
		return nil, fmt.Errorf("short inner")
	}
	// Requests use the static G_key_l inner layer (per p115cipher.rsa_encrypt).
	tmp := cipherXOR(inner[16:], cipherGKeyL)
	reverseBytes(tmp)
	return cipherXOR(tmp, cipherRSAKey), nil
}

func fakeEncryptResponse(dataJSON []byte) (string, error) {
	tmp := cipherXOR(dataJSON, cipherRSAKey)
	reverseBytes(tmp)
	// Responses use a per-message generated inner key (per p115cipher.rsa_decrypt).
	inner := append(append([]byte{}, cipherRandKey...), cipherXOR(tmp, rsaGenKey(cipherRandKey, 12))...)
	var out []byte
	for start := 0; start < len(inner); {
		end := min(start+117, len(inner))
		chunk := inner[start:end]
		em := make([]byte, 128)
		em[1] = 1
		for i := 2; i < 127-len(chunk); i++ {
			em[i] = 0xff
		}
		copy(em[128-len(chunk):], chunk)
		m := new(big.Int).SetBytes(em)
		c := new(big.Int).Exp(m, testRSAPriv.D, testRSAPriv.N)
		b := c.Bytes()
		padded := make([]byte, 128)
		copy(padded[128-len(b):], b)
		out = append(out, padded...)
		start = end
	}
	return base64.StdEncoding.EncodeToString(out), nil
}

func TestQualitiesForFileCachesGatewayCalls(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != VideoUA {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:6.0,\nseg0.ts\n"))
	}))
	defer upstream.Close()

	gw := &fakeProapi{variantBase: upstream.URL}
	gateway := httptest.NewServer(gw.handler())
	defer gateway.Close()

	c := newTestClient(gateway.URL)

	quals, pickcode, err := c.QualitiesForFile(testBasename, testSize)
	if err != nil {
		t.Fatalf("QualitiesForFile: %v", err)
	}
	if pickcode != "pick123" {
		t.Fatalf("pickcode = %q, want pick123", pickcode)
	}
	if len(quals.Variants) != 2 || quals.Variants[0].Definition != 5 || quals.Variants[1].Definition != 4 {
		t.Fatalf("variants = %+v, want definitions [5 4]", quals.Variants)
	}
	if quals.UserAgent != VideoUA {
		t.Fatalf("UA = %q, want VideoUA", quals.UserAgent)
	}

	// Second call must be served from cache: no new API calls.
	if _, _, err := c.QualitiesForFile(testBasename, testSize); err != nil {
		t.Fatalf("second QualitiesForFile: %v", err)
	}
	if got := atomic.LoadInt32(&gw.searchCalls); got != 1 {
		t.Fatalf("search calls = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&gw.videoCalls); got != 1 {
		t.Fatalf("video calls = %d, want 1", got)
	}

	// Variant playlist fetch uses the returned UA.
	body, err := c.FetchVariantPlaylist(context.Background(), upstream.URL+"/1080.m3u8", quals.UserAgent)
	if err != nil {
		t.Fatalf("FetchVariantPlaylist: %v", err)
	}
	if !strings.Contains(body, "seg0.ts") {
		t.Fatalf("playlist body = %q", body)
	}
	if _, err := c.FetchVariantPlaylist(context.Background(), upstream.URL+"/1080.m3u8", "wrong-ua"); err == nil {
		t.Fatal("FetchVariantPlaylist with wrong UA should fail")
	}
}

func TestFetchMediaPlaylistFollowsMaster(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=123\nmedia.m3u8\n"))
	})
	mux.HandleFunc("/media.m3u8", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:6.0,\nseg0.ts\n#EXT-X-ENDLIST\n"))
	})
	upstream := httptest.NewServer(mux)
	defer upstream.Close()

	c := New(testCookies)

	body, effectiveURL, err := c.FetchMediaPlaylist(context.Background(), upstream.URL+"/master.m3u8", "TestUA/1.0")
	if err != nil {
		t.Fatalf("FetchMediaPlaylist(master): %v", err)
	}
	if !strings.Contains(body, "seg0.ts") {
		t.Fatalf("media body = %q, want segment lines", body)
	}
	if effectiveURL != upstream.URL+"/media.m3u8" {
		t.Fatalf("effectiveURL = %q, want media URL", effectiveURL)
	}

	// Direct media playlist passes through with the same URL.
	body, effectiveURL, err = c.FetchMediaPlaylist(context.Background(), upstream.URL+"/media.m3u8", "TestUA/1.0")
	if err != nil {
		t.Fatalf("FetchMediaPlaylist(media): %v", err)
	}
	if !strings.Contains(body, "seg0.ts") || effectiveURL != upstream.URL+"/media.m3u8" {
		t.Fatalf("direct media: body=%q url=%q", body, effectiveURL)
	}
}

func TestQualitiesForFileNotFoundIsCached(t *testing.T) {
	gw := &fakeProapi{}
	gateway := httptest.NewServer(gw.handler())
	defer gateway.Close()

	c := newTestClient(gateway.URL)
	for i := 0; i < 2; i++ {
		quals, pickcode, err := c.QualitiesForFile("missing.mp4", 999)
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if pickcode != "" || len(quals.Variants) != 0 {
			t.Fatalf("call %d: pickcode=%q variants=%v, want empty", i, pickcode, quals.Variants)
		}
	}
	if got := atomic.LoadInt32(&gw.searchCalls); got != 1 {
		t.Fatalf("search calls = %d, want 1 (not-found cached)", got)
	}
	if got := atomic.LoadInt32(&gw.videoCalls); got != 0 {
		t.Fatalf("video calls = %d, want 0", got)
	}
}

func TestQualitiesTranscodingIsNegativeCached(t *testing.T) {
	gw := &fakeProapi{transcoding: true}
	gateway := httptest.NewServer(gw.handler())
	defer gateway.Close()

	c := newTestClient(gateway.URL)
	for i := 0; i < 2; i++ {
		quals, pickcode, err := c.QualitiesForFile(testBasename, testSize)
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if pickcode != "pick123" || len(quals.Variants) != 0 {
			t.Fatalf("call %d: pickcode=%q variants=%v, want pick with no variants while transcoding", i, pickcode, quals.Variants)
		}
	}
	if got := atomic.LoadInt32(&gw.videoCalls); got != 1 {
		t.Fatalf("video calls = %d, want 1 (negative cached)", got)
	}
}

func TestRewritePlaylist(t *testing.T) {
	body := "#EXTM3U\n" +
		"#EXT-X-VERSION:3\n" +
		"#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\",IV=0x0\n" +
		"#EXTINF:6.0,\n" +
		"seg0.ts\n" +
		"#EXTINF:6.0,\n" +
		"https://cdnfhnfile.115.com/abs/seg1.ts?tok=zzz\n"

	carry := url.Values{"cid": {"abc123"}, "expires": {"9999999999"}, "signature": {"sig"}}
	out := RewritePlaylist(body, "https://cdn.115cdn.net/v/1080.m3u8?definition=4", "/scene/42/stream.115.m3u8/seg", "pick123", carry)

	for _, want := range []string{
		"/scene/42/stream.115.m3u8/seg?",
		"cid=abc123",
		"signature=sig",
		"pc=pick123",
		"u=https%3A%2F%2Fcdn.115cdn.net%2Fv%2Fseg0.ts",
		"u=https%3A%2F%2Fcdn.115cdn.net%2Fv%2Fkey.bin",
		"u=https%3A%2F%2Fcdnfhnfile.115.com%2Fabs%2Fseg1.ts%3Ftok%3Dzzz",
		"#EXT-X-KEY:METHOD=AES-128,URI=\"/scene/42/stream.115.m3u8/seg?",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("rewritten playlist missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\nseg0.ts") {
		t.Fatalf("unrewritten relative segment remains:\n%s", out)
	}
}

func TestDefaultOrder(t *testing.T) {
	defs := func(vs []Variant) []int {
		out := []int{}
		for _, v := range vs {
			out = append(out, v.Definition)
		}
		return out
	}
	cases := []struct {
		name string
		in   []int
		want []int
	}{
		{"1080p first, unsupported dropped", []int{5, 4, 3, 100}, []int{4, 5, 3}},
		{"no 1080p descending", []int{3, 5, 100}, []int{5, 3}},
		{"480p and original dropped", []int{1, 4, 100, 3, 5}, []int{4, 5, 3}},
		{"only unsupported", []int{1, 100}, []int{}},
		{"only 1080p", []int{4}, []int{4}},
		{"empty", []int{}, []int{}},
	}
	for _, tc := range cases {
		in := make([]Variant, len(tc.in))
		for i, d := range tc.in {
			in[i] = Variant{Definition: d}
		}
		got := defs(DefaultOrder(in))
		if len(got) != len(tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
			}
		}
	}
}

func TestSupportedDefinition(t *testing.T) {
	for _, def := range []int{3, 4, 5} {
		if !SupportedDefinition(def) {
			t.Errorf("SupportedDefinition(%d) = false, want true", def)
		}
	}
	for _, def := range []int{-1, 0, 1, 2, 6, 100} {
		if SupportedDefinition(def) {
			t.Errorf("SupportedDefinition(%d) = true, want false", def)
		}
	}
}

func TestQualitiesForFileFiltersUnsupportedDefinitions(t *testing.T) {
	gw := &fakeProapi{variantBase: "https://example.invalid", definitions: []int{1, 3, 4, 5, 100}}
	gateway := httptest.NewServer(gw.handler())
	defer gateway.Close()

	c := newTestClient(gateway.URL)
	quals, _, err := c.QualitiesForFile(testBasename, testSize)
	if err != nil {
		t.Fatalf("QualitiesForFile: %v", err)
	}
	if len(quals.Variants) != 3 || quals.Variants[0].Definition != 5 || quals.Variants[1].Definition != 4 || quals.Variants[2].Definition != 3 {
		t.Fatalf("variants = %+v, want definitions [5 4 3] (unsupported dropped)", quals.Variants)
	}
}

func TestSessionStatePassiveExpiry(t *testing.T) {
	gw := &fakeProapi{variantBase: "https://example.invalid"}
	gateway := httptest.NewServer(gw.handler())
	defer gateway.Close()

	c := newTestClient(gateway.URL)
	if got := c.SessionState(); got != SessionUnknown {
		t.Fatalf("initial SessionState = %q, want unknown", got)
	}

	gw.searchExpired.Store(true)
	if _, _, err := c.QualitiesForFile(testBasename, testSize); err == nil {
		t.Fatalf("QualitiesForFile with expired search: err = nil, want error")
	}
	if got := c.SessionState(); got != SessionExpired {
		t.Fatalf("SessionState after 990001 = %q, want expired", got)
	}

	// A subsequent successful search clears the passive expiry flag.
	gw.searchExpired.Store(false)
	if _, _, err := c.QualitiesForFile(testBasename, testSize); err != nil {
		t.Fatalf("QualitiesForFile after recovery: %v", err)
	}
	if got := c.SessionState(); got == SessionExpired {
		t.Fatalf("SessionState after successful search = expired, want cleared (unknown until probed)")
	}
}

func TestCheckSessionProbe(t *testing.T) {
	gw := &fakeProapi{variantBase: "https://example.invalid"}
	gateway := httptest.NewServer(gw.handler())
	defer gateway.Close()

	if got := New("").CheckSession(); got != SessionNone {
		t.Fatalf("CheckSession with no cookies = %q, want none", got)
	}

	c := newTestClient(gateway.URL)
	c.statusURL = gateway.URL + "/status-probe"

	gw.statusState.Store(false)
	if got := c.CheckSession(); got != SessionExpired {
		t.Fatalf("CheckSession state=false = %q, want expired", got)
	}
	// Cached within the TTL: flipping the server state is not re-probed yet.
	gw.statusState.Store(true)
	if got := c.CheckSession(); got != SessionExpired {
		t.Fatalf("CheckSession cached = %q, want expired (cached)", got)
	}
	c.mu.Lock()
	c.probeAt = time.Now().Add(-2 * sessionProbeTTL)
	c.mu.Unlock()
	if got := c.CheckSession(); got != SessionOK {
		t.Fatalf("CheckSession after TTL = %q, want ok", got)
	}
	if got := c.SessionState(); got != SessionOK {
		t.Fatalf("SessionState after ok probe = %q, want ok", got)
	}
}

func TestDefinitionLabel(t *testing.T) {
	cases := map[int]string{1: "SD 480p", 3: "HD 720p", 4: "1080p", 5: "4K", 100: "Original (transcoded)", 7: "7"}
	for def, want := range cases {
		if got := DefinitionLabel(def); got != want {
			t.Errorf("DefinitionLabel(%d) = %q, want %q", def, got, want)
		}
	}
}
