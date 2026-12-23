package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/server"
)

// TestRoutesActAsTheProfilesOwner verifies that every rooms route hands the verbs the caller as the profile's owner on the HTTP API
// (From.API), whom /rooms approve and /rooms deny through /api/rooms/command answer for as a run's approval is answered there.
func TestRoutesActAsTheProfilesOwner(t *testing.T) {
	cfg := config.New(t.TempDir()).In("default")
	var got server.From
	handle := served{}.answer(func(_ http.ResponseWriter, _ *http.Request, from server.From) error {
		got = from
		return nil
	})
	if err := handle(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/rooms/command", nil), cfg); err != nil {
		t.Fatalf("answer = %v", err)
	}
	if want := (server.From{Profile: "default", API: true}); got != want {
		t.Fatalf("route caller = %+v, want %+v", got, want)
	}
}
