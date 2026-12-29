package api

import (
	"testing"

	"github.com/stashapp/stash/pkg/pan115"
)

func TestQRUIDMatches(t *testing.T) {
	cases := []struct {
		allowed, got string
		want         bool
	}{
		{"12345_abc", "12345_xyz", true},
		{"12345", "12345_xyz", true},
		{"12345_abc", "99999_xyz", false},
		{"", "12345_xyz", false},
		{"12345_abc", "", false},
		{" 12345_abc ", "12345", true},
	}
	for _, tc := range cases {
		if got := qrUIDMatches(tc.allowed, tc.got); got != tc.want {
			t.Errorf("qrUIDMatches(%q, %q) = %v, want %v", tc.allowed, tc.got, got, tc.want)
		}
	}
}

func TestQR115EnabledParsing(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want bool
	}{
		{"1", true},
		{"true", true},
		{"TRUE", true},
		{"0", false},
		{"", false},
		{"yes", false},
	} {
		t.Setenv(env115QREnabled, tc.val)
		if got := qr115Enabled(); got != tc.want {
			t.Errorf("qr115Enabled(%q) = %v, want %v", tc.val, got, tc.want)
		}
	}
}

func TestQR115ModeForState(t *testing.T) {
	cases := []struct {
		state pan115.SessionState
		want  string
	}{
		{pan115.SessionNone, "enroll"},
		{pan115.SessionOK, "active"},
		{pan115.SessionExpired, "expired"},
		{pan115.SessionUnknown, "unknown"},
		{pan115.SessionState("bogus"), "unknown"},
	}
	for _, tc := range cases {
		if got := qr115ModeForState(tc.state); got != tc.want {
			t.Errorf("qr115ModeForState(%q) = %q, want %q", tc.state, got, tc.want)
		}
	}
}

func TestQR115LoginModeDisabled(t *testing.T) {
	t.Setenv(env115QREnabled, "0")
	if got := qr115LoginMode(); got != "" {
		t.Errorf("qr115LoginMode with QR disabled = %q, want empty", got)
	}
}
