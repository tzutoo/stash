package api

import (
	"testing"

	"github.com/stashapp/stash/pkg/pan115"
)

func TestPick115VariantDefaultPrefers1080p(t *testing.T) {
	variants := []pan115.Variant{
		{Definition: 5, URL: "https://example/4k.m3u8"},
		{Definition: 4, URL: "https://example/1080.m3u8"},
		{Definition: 3, URL: "https://example/720.m3u8"},
	}
	v, ok := pick115Variant(variants, 0)
	if !ok || v.Definition != 4 {
		t.Fatalf("default pick = %+v ok=%v, want definition 4", v, ok)
	}
	v, ok = pick115Variant(variants, 3)
	if !ok || v.Definition != 3 {
		t.Fatalf("explicit pick = %+v ok=%v, want definition 3", v, ok)
	}
	// Without 1080p, default falls back to highest supported variant.
	v, ok = pick115Variant([]pan115.Variant{{Definition: 3}, {Definition: 100}}, 0)
	if !ok || v.Definition != 3 {
		t.Fatalf("fallback pick = %+v ok=%v, want definition 3", v, ok)
	}
	v, ok = pick115Variant([]pan115.Variant{{Definition: 5}, {Definition: 3}}, 0)
	if !ok || v.Definition != 5 {
		t.Fatalf("fallback pick = %+v ok=%v, want definition 5", v, ok)
	}
	// Unsupported definitions are rejected even when present in the list.
	if v, ok := pick115Variant(variants, 100); ok {
		t.Fatalf("explicit 100 pick = %+v ok=%v, want rejected", v, ok)
	}
	if v, ok := pick115Variant(variants, 1); ok {
		t.Fatalf("explicit 1 pick = %+v ok=%v, want rejected", v, ok)
	}
	if v, ok := pick115Variant([]pan115.Variant{{Definition: 1}, {Definition: 100}}, 0); ok {
		t.Fatalf("unsupported-only default pick = %+v ok=%v, want rejected", v, ok)
	}
}
