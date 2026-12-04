package transport

import (
	"cmp"
	"context"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The scope of the provider's caches stays the same across the summaries that continue a conversation in new sessions, as alpha's
// ResolvePromptCacheScope keeps it under the root of the compression lineage: every session of the chain shares the first one's, a chat
// reset or a subagent starts a chain and a scope of its own, a chain the store did not answer for the session leaves the session alone,
// and a cron run's scope is its job's whichever names it
func TestTheCacheScopeOutlivesASummary(t *testing.T) {
	chain := []string{"20261201_090000_aaaaaa", "20261201_093000_bbbbbb", "20261201_101500_cccccc"}
	for _, session := range chain {
		if got := Root(chain, session); got != chain[0] {
			t.Errorf("%s of the chain shares %q, want %q", session, got, chain[0])
		}
	}
	cases := []struct {
		name, session string
		lineage       []string
		want          string
	}{
		{"a session no summary continues", "20261201_120000_dddddd", []string{"20261201_120000_dddddd"}, "20261201_120000_dddddd"},
		{"a chain the store did not read", "20261201_120000_dddddd", nil, "20261201_120000_dddddd"},
		{"a chain of another session", "20261201_120000_dddddd", chain, "20261201_120000_dddddd"},
	}
	for _, c := range cases {
		if got := Root(c.lineage, c.session); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	for _, c := range []struct {
		name    string
		request provider.Request
		want    string
	}{
		{"a turn after two summaries", provider.Request{SessionID: chain[2], CacheScope: chain[0]}, chain[0]},
		{"a request naming no scope", provider.Request{SessionID: chain[1]}, chain[1]},
		{"a helper call of a session", provider.Request{CacheScope: chain[0]}, chain[0]},
		{"a cron run", provider.Request{SessionID: "cron_nightly_20261201_020000"}, "cron_nightly"},
		{"a cron run that was summarized", provider.Request{SessionID: "20261201_021500_eeeeee", CacheScope: "cron_nightly_20261201_020000"},
			"cron_nightly"},
		{"a request of no session", provider.Request{}, ""},
	} {
		if got := Scope(&c.request); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// A request sticks by the key the work it is made for names, as alpha's ResolveAffinityKey reads the declared affinity scope before the
// conversation: every request made for a task of the board by the task, whatever session makes it. Any other by the scope of the
// provider's caches it shares, so the backend that wrote its cache reads it. The key never becomes that scope
func TestARequestSticksByTheWorkItIsMadeFor(t *testing.T) {
	plain, task := context.Background(), provider.WithAffinity(context.Background(), "kanban:t_0a1b2c3d")
	for _, c := range []struct {
		name    string
		ctx     context.Context
		request provider.Request
		want    string
	}{
		{"a turn of a chat", plain, provider.Request{SessionID: "20261201_101500_cccccc", CacheScope: "20261201_090000_aaaaaa"}, "20261201_090000_aaaaaa"},
		{"a cron run", plain, provider.Request{SessionID: "cron_nightly_20261201_020000"}, "cron_nightly"},
		{"a request of no session", plain, provider.Request{}, ""},
		{"a turn of a task's worker", task, provider.Request{SessionID: "20261201_101500_cccccc", CacheScope: "20261201_090000_aaaaaa"},
			"kanban:t_0a1b2c3d"},
		{"a call of a task's judge", task, provider.Request{CacheScope: "20261201_090000_aaaaaa"}, "kanban:t_0a1b2c3d"},
		{"a call for a task that names no session", task, provider.Request{}, "kanban:t_0a1b2c3d"},
	} {
		if got := Affinity(c.ctx, &c.request); got != c.want {
			t.Errorf("%s sticks by %q, want %q", c.name, got, c.want)
		}
		if scope, want := Scope(&c.request), cmp.Or(c.request.CacheScope, c.request.SessionID); c.ctx == task && scope != want {
			t.Errorf("%s shares the caches of %q, want %q", c.name, scope, want)
		}
	}
}
