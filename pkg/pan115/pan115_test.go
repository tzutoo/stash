package pan115

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

const testBasename = "demo-010123-01 test video_2023-01-01.mp4"
const testSize = int64(1825775250)

const testCookies = "UID=12345_testuid; CID=testcid; SEID=testseid; KID=testkid"

type fakeProapi struct {
	searchCalls int32
	videoCalls  int32
	variantBase string
	transcoding bool
}

func (g *fakeProapi) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/android/2.0/ufile/search", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "UID=12345_testuid") || r.Header.Get("User-Agent") != VideoUA {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		atomic.AddInt32(&g.searchCalls, 1)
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
		if err := r.ParseForm(); err != nil || r.Form.Get("pickcode") != "pick123" || r.Form.Get("user_id") != "12345" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		atomic.AddInt32(&g.videoCalls, 1)
		w.Header().Set("Content-Type", "application/json")
		if g.transcoding {
			_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "error": "转码中，请稍后再试"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": true,
			"data": map[string]any{"video_url": []any{
				map[string]any{"definition": 4, "url": g.variantBase + "/1080.m3u8"},
				map[string]any{"definition": 5, "url": g.variantBase + "/4k.m3u8"},
			}},
		})
	})
	return mux
}

func newTestClient(apiURL string) *Client {
	c := New(testCookies)
	c.apiBase = apiURL
	return c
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
		{"1080p first", []int{5, 4, 3, 100}, []int{4, 5, 3, 100}},
		{"no 1080p descending", []int{3, 5, 100}, []int{5, 3, 100}},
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

func TestDefinitionLabel(t *testing.T) {
	cases := map[int]string{1: "SD 480p", 3: "HD 720p", 4: "1080p", 5: "4K", 100: "Original (transcoded)", 7: "7"}
	for def, want := range cases {
		if got := DefinitionLabel(def); got != want {
			t.Errorf("DefinitionLabel(%d) = %q, want %q", def, got, want)
		}
	}
}
