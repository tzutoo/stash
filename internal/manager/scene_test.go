package manager

import (
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stashapp/stash/internal/manager/config"
	"github.com/stashapp/stash/pkg/models"
	"github.com/stashapp/stash/pkg/models/paths"
	"github.com/stashapp/stash/pkg/pan115"
)

// fakeStreamQualities substitutes the 115 quality resolver so endpoint
// selection can be pinned without network calls.
type fakeStreamQualities struct {
	enabled bool
	quals   pan115.Qualities
	err     error
}

func (f fakeStreamQualities) Enabled() bool { return f.enabled }

func (f fakeStreamQualities) QualitiesForFile(string, int64) (pan115.Qualities, string, error) {
	return f.quals, "pick123", f.err
}

func setupSceneStreamPathsTest(t *testing.T) {
	t.Helper()
	config.InitializeEmpty()

	old := instance
	p := paths.NewPaths(t.TempDir(), t.TempDir())
	instance = &Manager{Paths: &p}
	t.Cleanup(func() { instance = old })
}

func streamPathsScene(path, format, audioCodec string) *models.Scene {
	vf := &models.VideoFile{
		BaseFile: &models.BaseFile{
			Path:     path,
			Basename: filepath.Base(path),
			Size:     12345,
		},
		Format:     format,
		AudioCodec: audioCodec,
		Width:      1920,
		Height:     1080,
	}
	return &models.Scene{
		ID:    1,
		Files: models.NewRelatedVideoFiles([]*models.VideoFile{vf}),
	}
}

func endpointLabels(endpoints []*SceneStreamEndpoint) []string {
	labels := make([]string, 0, len(endpoints))
	for _, ep := range endpoints {
		label := ""
		if ep.Label != nil {
			label = *ep.Label
		}
		labels = append(labels, label)
	}
	return labels
}

func assertNoLocalTranscodeEndpoints(t *testing.T, endpoints []*SceneStreamEndpoint) {
	t.Helper()
	for _, ep := range endpoints {
		for _, suffix := range []string{"stream.mp4", "stream.webm", "stream.mkv", "stream.mpd"} {
			if strings.Contains(ep.URL, suffix) {
				t.Fatalf("local transcode endpoint leaked for /115 scene: %s", ep.URL)
			}
		}
		if strings.Contains(ep.URL, "stream.m3u8") && !strings.Contains(ep.URL, "stream.115.m3u8") {
			t.Fatalf("local HLS endpoint leaked for /115 scene: %s", ep.URL)
		}
	}
}

func hasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if l == want {
			return true
		}
	}
	return false
}

var allVariants = pan115.Qualities{Variants: []pan115.Variant{
	{Definition: 5, URL: "https://example.invalid/4k.m3u8"},
	{Definition: 4, URL: "https://example.invalid/1080.m3u8"},
	{Definition: 3, URL: "https://example.invalid/720.m3u8"},
	{Definition: 100, URL: "https://example.invalid/orig.m3u8"},
	{Definition: 1, URL: "https://example.invalid/480.m3u8"},
}}

func getEndpoints(t *testing.T, scene *models.Scene, client streamQualities) []*SceneStreamEndpoint {
	t.Helper()
	endpoints, err := getSceneStreamPaths(scene, &url.URL{Path: "/scene/1/stream"}, models.StreamingResolutionEnumOriginal, client)
	if err != nil {
		t.Fatalf("getSceneStreamPaths: %v", err)
	}
	return endpoints
}

// /115 scenes play direct or 115 cloud-transcoded (4K/1080p/720p) only:
// 1080p first (UI default), then direct, then the remaining variants.
// Unsupported definitions are dropped.
func TestSceneStreamPaths115VariantsAndDirectOnly(t *testing.T) {
	setupSceneStreamPathsTest(t)

	scene := streamPathsScene("/115/video/demo.mp4", "mp4", "aac")
	endpoints := getEndpoints(t, scene, fakeStreamQualities{enabled: true, quals: allVariants})

	labels := endpointLabels(endpoints)
	want := []string{"115 1080p", "Direct stream", "115 4K", "115 HD 720p"}
	if len(labels) != len(want) {
		t.Fatalf("labels = %v, want %v", labels, want)
	}
	for i := range want {
		if labels[i] != want[i] {
			t.Fatalf("labels = %v, want %v", labels, want)
		}
	}
	if !strings.Contains(endpoints[0].URL, ".115.m3u8?definition=4") {
		t.Fatalf("first endpoint = %s, want 115 1080p stream", endpoints[0].URL)
	}
	assertNoLocalTranscodeEndpoints(t, endpoints)
}

// When 115 resolution fails, /115 scenes fall back to direct only — never
// to local FFmpeg transcode endpoints.
func TestSceneStreamPaths115LookupFailureIsDirectOnly(t *testing.T) {
	setupSceneStreamPathsTest(t)

	scene := streamPathsScene("/115/video/demo.mp4", "mp4", "aac")

	endpoints := getEndpoints(t, scene, fakeStreamQualities{enabled: true, err: errors.New("115 api down")})
	if labels := endpointLabels(endpoints); len(labels) != 1 || labels[0] != "Direct stream" {
		t.Fatalf("lookup error: labels = %v, want [Direct stream]", labels)
	}
	assertNoLocalTranscodeEndpoints(t, endpoints)

	endpoints = getEndpoints(t, scene, fakeStreamQualities{enabled: true, quals: pan115.Qualities{}})
	if labels := endpointLabels(endpoints); len(labels) != 1 || labels[0] != "Direct stream" {
		t.Fatalf("no variants: labels = %v, want [Direct stream]", labels)
	}
	assertNoLocalTranscodeEndpoints(t, endpoints)
}

// A /115 scene whose audio cannot play direct gets only the 115 variants,
// and no endpoints at all when 115 resolution is unavailable.
func TestSceneStreamPaths115DirectIneligible(t *testing.T) {
	setupSceneStreamPathsTest(t)

	scene := streamPathsScene("/115/video/demo.mkv", "matroska", "ac3")

	endpoints := getEndpoints(t, scene, fakeStreamQualities{enabled: true, quals: allVariants})
	labels := endpointLabels(endpoints)
	want := []string{"115 1080p", "115 4K", "115 HD 720p"}
	if len(labels) != len(want) {
		t.Fatalf("labels = %v, want %v", labels, want)
	}
	for i := range want {
		if labels[i] != want[i] {
			t.Fatalf("labels = %v, want %v", labels, want)
		}
	}
	assertNoLocalTranscodeEndpoints(t, endpoints)

	endpoints = getEndpoints(t, scene, fakeStreamQualities{enabled: true, err: errors.New("115 api down")})
	if len(endpoints) != 0 {
		t.Fatalf("lookup error with ineligible direct: labels = %v, want none", endpointLabels(endpoints))
	}
}

// Files outside /115 keep the stock endpoint list (direct + local
// transcodes); 115 variants are appended only when 115 is enabled, and
// unsupported definitions are still filtered out.
func TestSceneStreamPathsLocalFileUnchanged(t *testing.T) {
	setupSceneStreamPathsTest(t)

	scene := streamPathsScene("/data/demo.mp4", "mp4", "aac")

	endpoints := getEndpoints(t, scene, fakeStreamQualities{enabled: false})
	labels := endpointLabels(endpoints)
	if !hasLabel(labels, "Direct stream") {
		t.Fatalf("local labels = %v, want Direct stream present", labels)
	}
	hasStock := false
	for _, ep := range endpoints {
		if strings.Contains(ep.URL, ".115.m3u8") {
			t.Fatalf("115 endpoint present with 115 disabled: %s", ep.URL)
		}
		if strings.Contains(ep.URL, "stream.mp4") || strings.Contains(ep.URL, "stream.mpd") {
			hasStock = true
		}
	}
	if !hasStock {
		t.Fatalf("local labels = %v, want stock transcode endpoints present", labels)
	}

	endpoints = getEndpoints(t, scene, fakeStreamQualities{enabled: true, quals: allVariants})
	labels = endpointLabels(endpoints)
	if !hasLabel(labels, "115 1080p") || !hasLabel(labels, "115 4K") || !hasLabel(labels, "115 HD 720p") {
		t.Fatalf("local+115 labels = %v, want 115 4K/1080p/720p appended", labels)
	}
	if hasLabel(labels, "115 Original (transcoded)") || hasLabel(labels, "115 SD 480p") {
		t.Fatalf("local+115 labels = %v, want unsupported definitions filtered", labels)
	}
}
