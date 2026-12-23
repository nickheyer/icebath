// Package servertest runs test code inside the context of a request that a ticket authenticated, for tests of handlers that apply the
// server's standing rules themselves (server.Demand, server.Scoped, server.Here).
package servertest

import (
	"context"
	"net/http"
	"os"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
)

// capture hands the request context that ticket authentication produced to the check the test set.
type capture struct {
	mu  sync.Mutex
	run func(ctx context.Context)
}

func (*capture) Mount(*connect.Server) {}

func (c *capture) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	for _, prefix := range []string{"", "/p/{profile}"} {
		mux.Handle("GET "+prefix+"/v1/servertest", keyed(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c.mu.Lock()
			run := c.run
			c.mu.Unlock()
			run(r.Context())
			w.WriteHeader(http.StatusNoContent)
		})))
	}
}

// Ticketed hosts a test server over cfg, which must name a settings folder of the test's own, and returns a function that runs check
// inside a request authenticated by a ticket minted over the control channel for profile with purpose and scope. The request is a plain
// HTTP route keyed like the HTTP API, so purpose is server.PurposeNativeHTTP and scope server.ScopeProfile: a grant that is seated
// (proven), since the test process asks for the ticket itself, but carries none of the interactive capabilities, such as
// server.CanLower, and is neither server.Here nor host-wide. The server closes when the test ends.
func Ticketed(t testing.TB, cfg *config.Config) func(profile, purpose, scope string, check func(ctx context.Context)) {
	t.Helper()
	if err := cfg.Load(); err != nil {
		t.Fatalf("loading settings: %v", err)
	}
	hooked := &capture{}
	srv := server.New(cfg)
	srv.Register(hooked)
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatalf("hosting test server: %v", err)
	}
	t.Cleanup(hosted.Close)
	return func(profile, purpose, scope string, check func(ctx context.Context)) {
		t.Helper()
		if err := os.MkdirAll(cfg.ProfileDir(profile), 0o700); err != nil {
			t.Fatalf("creating profile %s: %v", profile, err)
		}
		ran := false
		hooked.mu.Lock()
		hooked.run = func(ctx context.Context) {
			ran = true
			check(ctx)
		}
		hooked.mu.Unlock()
		var issued server.TicketAnswer
		if err := server.Query(t.Context(), cfg.Dir(), server.VerbTicket, server.TicketAsk{Profile: profile, Instance: srv.Instance(),
			Purpose: purpose, Scope: scope}, &issued); err != nil {
			t.Fatalf("minting a %s ticket: %v", purpose, err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+hosted.Address()+"/p/"+profile+"/v1/servertest", nil)
		if err != nil {
			t.Fatalf("building the request: %v", err)
		}
		req.Header.Set(server.TicketHeader, issued.Ticket)
		req.Header.Set(server.ProfileHeader, profile)
		// A ticket authenticates its connection, so each request dials a connection of its own.
		dialing := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := dialing.Do(req)
		if err != nil {
			t.Fatalf("calling the test route: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent || !ran {
			t.Fatalf("ticketed request status = %d (ran=%t), want 204", resp.StatusCode, ran)
		}
	}
}
