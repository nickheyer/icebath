package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/spotify/v1/spotifyv1connect"
)

// TestSigningInToSpotifyIsGuarded verifies that starting a Spotify sign-in and handing it the pasted address, which save the account's
// tokens, need CanLower, and that cancelling and signing out do not.
func TestSigningInToSpotifyIsGuarded(t *testing.T) {
	want := map[string]string{
		spotifyv1connect.SpotifyServiceSignInProcedure: server.CanLower,
		spotifyv1connect.SpotifyServicePasteProcedure:  server.CanLower,
	}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
