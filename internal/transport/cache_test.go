package transport

import (
	"cmp"
	"context"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Cache scopes persist across summary continuations under the lineage root, while new chats, subagents,
// and missing lineages keep their own scope, and cron runs share their job scope.
func TestTheCacheScopeOutlivesASummary(t *testing.T) {
	chain := []string{"20261201_090000_aaaaaa", "20261201_093000_bbbbbb", "20261201_101500_cccccc"}
	for _, session := range chain {
		if got := Root(chain, session); got != chain[0] {
			t.Errorf("%s in chain returned %q, want %q", session, got, chain[0])
		}
	}
	cases := []struct {
		name, session string
		lineage       []string
		want          string
	}{
		{"session with no prior summaries", "20261201_120000_dddddd", []string{"20261201_120000_dddddd"}, "20261201_120000_dddddd"},
		{"empty lineage", "20261201_120000_dddddd", nil, "20261201_120000_dddddd"},
		{"unrelated lineage", "20261201_120000_dddddd", chain, "20261201_120000_dddddd"},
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
		{"turn after summaries", provider.Request{SessionID: chain[2], CacheScope: chain[0]}, chain[0]},
		{"request without explicit cache scope", provider.Request{SessionID: chain[1]}, chain[1]},
		{"helper call with cache scope", provider.Request{CacheScope: chain[0]}, chain[0]},
		{"cron run", provider.Request{SessionID: "cron_nightly_20261201_020000"}, "cron_nightly"},
		{"summarized cron run", provider.Request{SessionID: "20261201_021500_eeeeee", CacheScope: "cron_nightly_20261201_020000"},
			"cron_nightly"},
		{"request without session", provider.Request{}, ""},
	} {
		if got := Scope(&c.request); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// Affinity prefers explicit context affinity over the request cache scope without altering Scope(request).
func TestARequestSticksByTheWorkItIsMadeFor(t *testing.T) {
	plain, task := context.Background(), provider.WithAffinity(context.Background(), "kanban:t_0a1b2c3d")
	for _, c := range []struct {
		name    string
		ctx     context.Context
		request provider.Request
		want    string
	}{
		{"chat turn", plain, provider.Request{SessionID: "20261201_101500_cccccc", CacheScope: "20261201_090000_aaaaaa"}, "20261201_090000_aaaaaa"},
		{"cron run", plain, provider.Request{SessionID: "cron_nightly_20261201_020000"}, "cron_nightly"},
		{"request without session", plain, provider.Request{}, ""},
		{"task worker turn", task, provider.Request{SessionID: "20261201_101500_cccccc", CacheScope: "20261201_090000_aaaaaa"},
			"kanban:t_0a1b2c3d"},
		{"task judge call", task, provider.Request{CacheScope: "20261201_090000_aaaaaa"}, "kanban:t_0a1b2c3d"},
		{"task call without session", task, provider.Request{}, "kanban:t_0a1b2c3d"},
	} {
		if got := Affinity(c.ctx, &c.request); got != c.want {
			t.Errorf("%s: Affinity = %q, want %q", c.name, got, c.want)
		}
		if scope, want := Scope(&c.request), cmp.Or(c.request.CacheScope, c.request.SessionID); c.ctx == task && scope != want {
			t.Errorf("%s: Scope = %q, want %q", c.name, scope, want)
		}
	}
}
