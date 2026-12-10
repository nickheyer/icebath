package authority

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestFloodPolicy verifies flood-control detection and FloodNotBefore timestamp calculation.
func TestFloodPolicy(t *testing.T) {
	if !IsFlood("flood_control:12") || !IsFlood("Flood control exceeded. Retry in 7 seconds") {
		t.Fatal("IsFlood returned false for valid rate-limit error")
	}
	if IsFlood("send_path_degraded") || IsFlood("") {
		t.Fatal("IsFlood returned true for non-flood error")
	}
	cases := []struct {
		updated time.Time
		failure string
		want    time.Time
	}{
		{time.Unix(100, 0), "flood_control:12", time.Unix(112, 0)},
		{time.Unix(100, 0), "flood control exceeded, retry in 3.5", time.Unix(103, 500_000_000)},
		{time.Time{}, "flood_control:junk", time.Unix(60, 0)},
	}
	for _, c := range cases {
		if got := FloodNotBefore(c.updated, c.failure); !got.Equal(c.want) {
			t.Errorf("FloodNotBefore(%v, %q) = %v, want %v", c.updated, c.failure, got, c.want)
		}
	}
}

// TestFloodWait verifies retry delay parsing across flood_control: prefixes, platform error strings, non-ASCII digits, and invalid inputs.
func TestFloodWait(t *testing.T) {
	cases := []struct {
		failure string
		flood   bool
		want    time.Duration
	}{
		{"flood_control:12", true, 12 * time.Second},
		{"  FLOOD_CONTROL: 9 ", true, 9 * time.Second},
		{"flood_control:2.25", true, 2250 * time.Millisecond},
		{"flood_control:1_5", true, 15 * time.Second},
		{"flood_control:٤", true, 4 * time.Second},
		{"flood_control:0", true, FloodWaitDefault},
		{"flood_control:-3", true, FloodWaitDefault},
		{"flood_control:nan", true, FloodWaitDefault},
		{"flood_control:junk", true, FloodWaitDefault},
		{"flood_control:", true, FloodWaitDefault},
		{"flood_control:inf", true, time.Duration(math.MaxInt64)},
		{"flood_control:1e30", true, time.Duration(math.MaxInt64)},
		{"Flood control exceeded. Retry in 185 seconds", true, 185 * time.Second},
		{"flood control exceeded, retry in ٣", true, 3 * time.Second},
		{"flood control exceeded, retry in 7", true, 7 * time.Second},
		{"flood control exceeded, retry in\u000b2.5", true, 2500 * time.Millisecond},
		{"flood control exceeded\nretry in 5", false, FloodWaitDefault},
		{"flood control exceeded, retry in 0", true, FloodWaitDefault},
		{"please retry in 5", false, FloodWaitDefault},
		{"send_path_degraded", false, FloodWaitDefault},
		{"", false, FloodWaitDefault},
	}
	for _, c := range cases {
		if got := IsFlood(c.failure); got != c.flood {
			t.Errorf("IsFlood(%q) = %v, want %v", c.failure, got, c.flood)
		}
		if got := FloodWait(c.failure); got != c.want {
			t.Errorf("FloodWait(%q) = %v, want %v", c.failure, got, c.want)
		}
	}
	if FloodWaitDefault != 60*time.Second {
		t.Fatalf("FloodWaitDefault = %v, want 60s", FloodWaitDefault)
	}
}

// TestFloodFailure verifies FloodFailure formatting and round-tripping through IsFlood and FloodWait.
func TestFloodFailure(t *testing.T) {
	if got := FloodFailure(12 * time.Second); got != "flood_control:12" {
		t.Fatalf("FloodFailure(12s) = %q", got)
	}
	if got := FloodFailure(3500 * time.Millisecond); got != "flood_control:3.5" {
		t.Fatalf("FloodFailure(3.5s) = %q", got)
	}
	for _, wait := range []time.Duration{time.Second, 90 * time.Second, 1250 * time.Millisecond, 15 * time.Minute} {
		failure := FloodFailure(wait)
		if !IsFlood(failure) || FloodWait(failure) != wait {
			t.Errorf("%q: IsFlood=%v FloodWait=%v, want true and %v", failure, IsFlood(failure), FloodWait(failure), wait)
		}
	}
}

// TestObligationVocabulary pins obligation states, limits, and recovery marker formatting.
func TestObligationVocabulary(t *testing.T) {
	want := []ObligationState{"pending", "attempting", "delivered", "failed", "abandoned"}
	if !slices.Equal(ObligationStates(), want) {
		t.Fatalf("ObligationStates() = %v, want %v", ObligationStates(), want)
	}
	for _, state := range want {
		owed := state == ObligationPending || state == ObligationAttempting || state == ObligationFailed
		if state.Owed() != owed || !state.Valid() {
			t.Errorf("%s: Owed=%v Valid=%v; want Owed=%v Valid=true", state, state.Owed(), state.Valid(), owed)
		}
	}
	if ObligationState("sent").Valid() || ObligationState("").Owed() {
		t.Fatal("invalid obligation state reported valid or owed")
	}
	if ObligationMaxAttempts != 3 || ObligationStaleAfter != 86400*time.Second || ObligationRetention != 7*86400*time.Second ||
		ObligationMaxRows != 500 {
		t.Fatalf("limits=%d,%v,%v,%d; want 3,24h,168h,500", ObligationMaxAttempts, ObligationStaleAfter, ObligationRetention,
			ObligationMaxRows)
	}
	markers := []string{ObligationRestartMarker, ObligationReconnectedMarker, ObligationFloodMarker}
	for i, marker := range markers {
		if !strings.HasSuffix(marker, "\n\n") || strings.TrimSpace(marker) == "" || slices.Index(markers, marker) != i {
			t.Errorf("marker %q must be distinct, non-blank, and end with \\n\\n", marker)
		}
	}
}

// TestObligationProfile verifies whitespace trimming and default fallback in ObligationProfile.
func TestObligationProfile(t *testing.T) {
	cases := map[string]string{"": "default", "default": "default", " bot ": "bot", "   ": "default", " bot　": "bot",
		"main": "main"}
	for profile, want := range cases {
		if got := ObligationProfile(profile); got != want {
			t.Errorf("ObligationProfile(%q) = %q, want %q", profile, got, want)
		}
	}
	if ObligationDefaultProfile != "default" {
		t.Fatalf("ObligationDefaultProfile = %q", ObligationDefaultProfile)
	}
}

// TestObligationError verifies UTF-8 normalization and 500-rune truncation in ObligationError.
func TestObligationError(t *testing.T) {
	if got := ObligationError(strings.Repeat("x", 600)); got != strings.Repeat("x", 500) {
		t.Fatalf("truncated length = %d runes, want 500", len(got))
	}
	if got := ObligationError(strings.Repeat("é", 600)); got != strings.Repeat("é", 500) {
		t.Fatalf("truncated multi-byte string length = %d bytes, want 500 runes", len(got))
	}
	if got := ObligationError("bad \xff byte"); got != "bad � byte" {
		t.Fatalf("ObligationError of a bad byte = %q", got)
	}
	if got := ObligationError("send_path_degraded"); got != "send_path_degraded" || ObligationErrorMax != 500 {
		t.Fatalf("ObligationError = %q", got)
	}
}
