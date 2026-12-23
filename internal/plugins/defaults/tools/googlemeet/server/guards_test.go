package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/googlemeet/v1/googlemeetv1connect"
)

// TestSigningTheMeetingBotInIsGuarded verifies that signing the meeting bot in, which lets it join calls as the Google account, needs
// CanLower, and that reading the calls does not.
func TestSigningTheMeetingBotInIsGuarded(t *testing.T) {
	want := map[string]string{googlemeetv1connect.MeetServiceSignInProcedure: server.CanLower}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
