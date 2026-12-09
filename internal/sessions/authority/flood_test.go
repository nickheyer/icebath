package authority

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestFloodPolicy checks the upstream flood vectors: the flood_control form and the own wording of a chat app are floods and other
// failures are not, and the earliest resend is the time of the refusal plus the wait the app asked for, counted from the Unix epoch for
// a row without a time.
func TestFloodPolicy(t *testing.T) {
	if !IsFlood("flood_control:12") || !IsFlood("Flood control exceeded. Retry in 7 seconds") {
		t.Fatal("a flood refusal does not read as a flood")
	}
	if IsFlood("send_path_degraded") || IsFlood("") {
		t.Fatal("a failure without flood wording reads as a flood")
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

// TestFloodWait checks how the wait is read: the seconds after flood_control: as Python's float() reads them, the seconds the own wording
// names with any decimal digits and spaces, the default for a wait that is missing, not a number or not above zero, and the longest
// duration for a wait past it.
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
		t.Fatalf("FloodWaitDefault = %v, want 60 s", FloodWaitDefault)
	}
}

// TestFloodFailure checks the failure a refused send returns, and that the flood rules read back the wait it names.
func TestFloodFailure(t *testing.T) {
	if got := FloodFailure(12 * time.Second); got != "flood_control:12" {
		t.Fatalf("FloodFailure(12 s) = %q", got)
	}
	if got := FloodFailure(3500 * time.Millisecond); got != "flood_control:3.5" {
		t.Fatalf("FloodFailure(3.5 s) = %q", got)
	}
	for _, wait := range []time.Duration{time.Second, 90 * time.Second, 1250 * time.Millisecond, 15 * time.Minute} {
		failure := FloodFailure(wait)
		if !IsFlood(failure) || FloodWait(failure) != wait {
			t.Errorf("%q reads as flood %v with the wait %v, want a flood of %v", failure, IsFlood(failure), FloodWait(failure), wait)
		}
	}
}

// TestObligationVocabulary pins the obligation states in the order of the schema, the states still owed, the limits and the markers.
func TestObligationVocabulary(t *testing.T) {
	want := []ObligationState{"pending", "attempting", "delivered", "failed", "abandoned"}
	if !slices.Equal(ObligationStates(), want) {
		t.Fatalf("ObligationStates() = %v, want %v", ObligationStates(), want)
	}
	for _, state := range want {
		owed := state == ObligationPending || state == ObligationAttempting || state == ObligationFailed
		if state.Owed() != owed || !state.Valid() {
			t.Errorf("%s: owed %v, valid %v; want owed %v and valid", state, state.Owed(), state.Valid(), owed)
		}
	}
	if ObligationState("sent").Valid() || ObligationState("").Owed() {
		t.Fatal("a state outside the vocabulary reads as valid or owed")
	}
	if ObligationMaxAttempts != 3 || ObligationStaleAfter != 86400*time.Second || ObligationRetention != 7*86400*time.Second ||
		ObligationMaxRows != 500 {
		t.Fatalf("limits %d, %v, %v, %d; want 3, a day, a week and 500", ObligationMaxAttempts, ObligationStaleAfter, ObligationRetention,
			ObligationMaxRows)
	}
	markers := []string{ObligationRestartMarker, ObligationReconnectedMarker, ObligationFloodMarker}
	for i, marker := range markers {
		if !strings.HasSuffix(marker, "\n\n") || strings.TrimSpace(marker) == "" || slices.Index(markers, marker) != i {
			t.Errorf("marker %q must be its own text, ending in a blank line before the reply", marker)
		}
	}
}

// TestObligationProfile checks that a profile is stored and compared without the spaces at its ends, and as the default profile when
// nothing else is left.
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

// TestObligationError checks that a send failure is kept as valid UTF-8 and cut to 500 characters, counting characters and not bytes.
func TestObligationError(t *testing.T) {
	if got := ObligationError(strings.Repeat("x", 600)); got != strings.Repeat("x", 500) {
		t.Fatalf("a long error kept %d characters, want 500", len(got))
	}
	if got := ObligationError(strings.Repeat("é", 600)); got != strings.Repeat("é", 500) {
		t.Fatalf("a long error of two-byte characters kept %d bytes, want 500 characters", len(got))
	}
	if got := ObligationError("bad \xff byte"); got != "bad � byte" {
		t.Fatalf("ObligationError of a bad byte = %q", got)
	}
	if got := ObligationError("send_path_degraded"); got != "send_path_degraded" || ObligationErrorMax != 500 {
		t.Fatalf("a short error became %q", got)
	}
}
