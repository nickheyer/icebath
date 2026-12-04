package hookroutes

import (
	"slices"
	"strings"
	"testing"
)

// Routes declared in the settings read on alpha's rules of a static route (webhook.go validateRoute, ValidateCoalesceConfig,
// WebhookIsUsableSecret and their tests): what reads, and each refusal naming its key
func TestDeclaredRoutesReadOrSayWhyByTheirKey(t *testing.T) {
	posted := func(kind string) bool { return kind != "graph" }
	parse := func(table map[string]any, shared string) map[string]Route {
		out := map[string]Route{}
		for _, r := range Parse("webhooks.routes", table, shared, posted) {
			out[r.Key] = r
		}
		return out
	}
	reads := func(name string, r Route) {
		t.Helper()
		if len(r.Problems) > 0 {
			t.Fatalf("%s does not read: %v", name, r.Problems)
		}
	}
	refused := func(name string, r Route, says ...string) {
		t.Helper()
		if len(r.Problems) == 0 {
			t.Fatalf("%s read, and it should not", name)
		}
		all := strings.Join(r.Problems, " ")
		for _, want := range says {
			if !strings.Contains(all, want) {
				t.Fatalf("%s: the refusal %q does not say %q", name, all, want)
			}
		}
		for _, problem := range r.Problems {
			if !strings.HasPrefix(problem, r.Key) || !strings.HasSuffix(problem, ".") {
				t.Fatalf("%s: %q does not name its key or is no sentence", name, problem)
			}
		}
	}

	routes := parse(map[string]any{
		"github": map[string]any{"secret": "s3cret", "events": []any{"pull_request", "push"}, "prompt": "PR {pull_request.title}",
			"deliver": "telegram", "skills": "review, ship", "toolsets": []string{"web"}, "restricted": "yes", "scheme": "GitHub",
			"coalesce": map[string]any{"key": "pull_request.number", "window_seconds": 30, "max_wait_seconds": 300.0}},
		"Shared Route": map[string]any{"prompt": "x"},
		"local":        map[string]any{"secret": NoAuth},
		"teams":        map[string]any{"kind": "graph", "resources": []any{"communications/onlineMeetings/getAllTranscripts"}},
		"off":          map[string]any{"secret": "s", "enabled": false},
	}, "shared-secret")
	github := routes["webhooks.routes.github"]
	reads("github", github)
	if github.Name != "github" || github.Secret != "s3cret" || !slices.Equal(github.Events, []string{"pull_request", "push"}) ||
		!slices.Equal(github.Skills, []string{"review", "ship"}) || !github.Restricted || github.Scheme != "github" ||
		github.CoalesceKey != "pull_request.number" || github.CoalesceWindow != 30 || github.CoalesceMaxWait != 300 || !github.Enabled ||
		github.Shared {
		t.Fatalf("github read %+v", github)
	}
	shared := routes["webhooks.routes.Shared Route"]
	reads("a route of the shared secret", shared)
	if shared.Name != "shared-route" || shared.Secret != "shared-secret" || !shared.Shared {
		t.Fatalf("the shared route read %+v", shared)
	}
	if local := routes["webhooks.routes.local"]; !local.Unsigned || local.Secret != "" || len(local.Problems) > 0 {
		t.Fatalf("alpha's INSECURE_NO_AUTH read %+v", local)
	}
	if teams := routes["webhooks.routes.teams"]; len(teams.Problems) > 0 || teams.Kind != "graph" || len(teams.Resources) != 1 {
		t.Fatalf("a route of Microsoft Graph, which needs no secret given, read %+v", teams)
	}
	if off := routes["webhooks.routes.off"]; off.Enabled || len(off.Problems) > 0 {
		t.Fatalf("a route turned off read %+v", off)
	}

	// alpha's unusable secrets: blank, of tabs or newlines, a number. None at all with no shared one
	for i, secret := range []any{"   ", "\t", "\n", int64(123)} {
		r := parse(map[string]any{"hook": map[string]any{"secret": secret}}, "shared-secret")["webhooks.routes.hook"]
		refused("an unusable secret "+string(rune('0'+i)), r, "webhooks.routes.hook.secret")
	}
	refused("no secret", parse(map[string]any{"hook": map[string]any{"prompt": "x"}}, "")["webhooks.routes.hook"], "no secret",
		"webhooks.secret")
	refused("a secret of a variable not set", parse(map[string]any{"hook": map[string]any{"secret": "${GITHUB_WEBHOOK_SECRET}"}},
		"")["webhooks.routes.hook"], "${GITHUB_WEBHOOK_SECRET}", "does not set")
	refused("a shared secret of a variable not set", parse(map[string]any{"hook": map[string]any{}}, "${WEBHOOK_SECRET}")["webhooks.routes.hook"],
		"webhooks.secret")

	// alpha's deliver_only and cron_job rules, and coalescing only for runs of the agent
	refused("relay with nowhere", parse(map[string]any{"hook": map[string]any{"secret": "s", "deliver_only": true}}, "")["webhooks.routes.hook"],
		"webhooks.routes.hook.deliver")
	refused("relay to local", parse(map[string]any{"hook": map[string]any{"secret": "s", "deliver_only": true, "deliver": "local"}},
		"")["webhooks.routes.hook"], "needs a delivery target")
	refused("relay and a job", parse(map[string]any{"hook": map[string]any{"secret": "s", "deliver_only": true, "deliver": "telegram",
		"cron_job": "nightly"}}, "")["webhooks.routes.hook"], "not both")
	refused("a group of a job", parse(map[string]any{"hook": map[string]any{"secret": "s", "cron_job": "nightly",
		"coalesce": map[string]any{"key": "x"}}}, "")["webhooks.routes.hook"], "Grouping")
	refused("waits with no key", parse(map[string]any{"hook": map[string]any{"secret": "s", "coalesce_window": 10}}, "")["webhooks.routes.hook"],
		"webhooks.routes.hook.coalesce_key")
	refused("a wait below zero", parse(map[string]any{"hook": map[string]any{"secret": "s", "coalesce_key": "x", "coalesce_window": -5}},
		"")["webhooks.routes.hook"], "less than zero")
	refused("a coalesce of no table", parse(map[string]any{"hook": map[string]any{"secret": "s", "coalesce": "pull_request.number"}},
		"")["webhooks.routes.hook"], "webhooks.routes.hook.coalesce")

	// Fields of the wrong kind, a name no webhook may have, two names of one webhook, a scheme of no name, filters of no JSON
	refused("events of a number", parse(map[string]any{"hook": map[string]any{"secret": "s", "events": 7}}, "")["webhooks.routes.hook"],
		"webhooks.routes.hook.events", "a list of texts")
	refused("on of a word", parse(map[string]any{"hook": map[string]any{"secret": "s", "enabled": "maybe"}}, "")["webhooks.routes.hook"],
		"webhooks.routes.hook.enabled", "true or false")
	refused("a name of a slash", parse(map[string]any{"a/b": map[string]any{"secret": "s"}}, "")["webhooks.routes.a/b"], "can't be a webhook's name")
	twice := parse(map[string]any{"GitHub": map[string]any{"secret": "s"}, "github": map[string]any{"secret": "s"}}, "")
	reads("the first of two names", twice["webhooks.routes.GitHub"])
	refused("the second of two names", twice["webhooks.routes.github"], "has the same webhook name as webhooks.routes.GitHub")
	refused("a scheme of no name", parse(map[string]any{"hook": map[string]any{"secret": "s", "scheme": "pigeon"}}, "")["webhooks.routes.hook"],
		"webhooks.routes.hook.scheme")
	refused("filters of no JSON", parse(map[string]any{"hook": map[string]any{"secret": "s", "filters": "{action"}}, "")["webhooks.routes.hook"],
		"webhooks.routes.hook.filters")
	refused("a route of no table", parse(map[string]any{"hook": "github"}, "s")["webhooks.routes.hook"], "a route must be a table")
}
