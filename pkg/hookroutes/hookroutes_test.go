package hookroutes

import (
	"math"
	"slices"
	"strings"
	"testing"
)

// TestDeclaredRoutesReadOrSayWhyByTheirKey verifies static webhook route parsing and key-prefixed validation errors.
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
			t.Fatalf("%s reported unexpected problems: %v", name, r.Problems)
		}
	}
	refused := func(name string, r Route, says ...string) {
		t.Helper()
		if len(r.Problems) == 0 {
			t.Fatalf("%s succeeded unexpectedly; expected validation errors", name)
		}
		all := strings.Join(r.Problems, " ")
		for _, want := range says {
			if !strings.Contains(all, want) {
				t.Fatalf("%s: errors %q missing %q", name, all, want)
			}
		}
		for _, problem := range r.Problems {
			if !strings.HasPrefix(problem, r.Key) || !strings.HasSuffix(problem, ".") {
				t.Fatalf("%s: %q missing key prefix or trailing period", name, problem)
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
		t.Fatalf("github route = %+v", github)
	}
	shared := routes["webhooks.routes.Shared Route"]
	reads("shared-secret route", shared)
	if shared.Name != "shared-route" || shared.Secret != "shared-secret" || !shared.Shared {
		t.Fatalf("shared route = %+v", shared)
	}
	if local := routes["webhooks.routes.local"]; !local.Unsigned || local.Secret != "" || len(local.Problems) > 0 {
		t.Fatalf("NoAuth route = %+v", local)
	}
	if teams := routes["webhooks.routes.teams"]; len(teams.Problems) > 0 || teams.Kind != "graph" || len(teams.Resources) != 1 {
		t.Fatalf("Microsoft Graph route = %+v", teams)
	}
	if off := routes["webhooks.routes.off"]; off.Enabled || len(off.Problems) > 0 {
		t.Fatalf("disabled route = %+v", off)
	}

	// Unusable secrets: blank, whitespace, non-string, or missing without a shared secret.
	for i, secret := range []any{"   ", "\t", "\n", int64(123)} {
		r := parse(map[string]any{"hook": map[string]any{"secret": secret}}, "shared-secret")["webhooks.routes.hook"]
		refused("unusable secret "+string(rune('0'+i)), r, "webhooks.routes.hook.secret")
	}
	refused("missing secret", parse(map[string]any{"hook": map[string]any{"prompt": "x"}}, "")["webhooks.routes.hook"], "missing secret",
		"webhooks.secret")
	refused("unset env var secret", parse(map[string]any{"hook": map[string]any{"secret": "${GITHUB_WEBHOOK_SECRET}"}},
		"")["webhooks.routes.hook"], "${GITHUB_WEBHOOK_SECRET}", "unset variable")
	refused("unset env var shared secret", parse(map[string]any{"hook": map[string]any{}}, "${WEBHOOK_SECRET}")["webhooks.routes.hook"],
		"webhooks.secret")

	// Validation rules for deliver_only, cron_job, and coalescing.
	refused("deliver_only without target", parse(map[string]any{"hook": map[string]any{"secret": "s", "deliver_only": true}}, "")["webhooks.routes.hook"],
		"webhooks.routes.hook.deliver")
	refused("deliver_only to local", parse(map[string]any{"hook": map[string]any{"secret": "s", "deliver_only": true, "deliver": "local"}},
		"")["webhooks.routes.hook"], "requires a delivery target")
	refused("deliver_only with cron_job", parse(map[string]any{"hook": map[string]any{"secret": "s", "deliver_only": true, "deliver": "telegram",
		"cron_job": "nightly"}}, "")["webhooks.routes.hook"], "cannot both")
	refused("coalescing on cron_job", parse(map[string]any{"hook": map[string]any{"secret": "s", "cron_job": "nightly",
		"coalesce": map[string]any{"key": "x"}}}, "")["webhooks.routes.hook"], "agent routes")
	refused("coalesce window without key", parse(map[string]any{"hook": map[string]any{"secret": "s", "coalesce_window": 10}}, "")["webhooks.routes.hook"],
		"webhooks.routes.hook.coalesce_key")
	refused("negative coalesce window", parse(map[string]any{"hook": map[string]any{"secret": "s", "coalesce_key": "x", "coalesce_window": -5}},
		"")["webhooks.routes.hook"], "cannot be negative")
	refused("non-mapping coalesce", parse(map[string]any{"hook": map[string]any{"secret": "s", "coalesce": "pull_request.number"}},
		"")["webhooks.routes.hook"], "webhooks.routes.hook.coalesce")

	// Invalid field types, route names, duplicate names, unknown schemes, and malformed JSON filters.
	refused("numeric events", parse(map[string]any{"hook": map[string]any{"secret": "s", "events": 7}}, "")["webhooks.routes.hook"],
		"webhooks.routes.hook.events", "a list of strings")
	refused("non-bool enabled", parse(map[string]any{"hook": map[string]any{"secret": "s", "enabled": "maybe"}}, "")["webhooks.routes.hook"],
		"webhooks.routes.hook.enabled", "true or false")
	refused("slash in route name", parse(map[string]any{"a/b": map[string]any{"secret": "s"}}, "")["webhooks.routes.a/b"], "not a valid webhook name")
	twice := parse(map[string]any{"GitHub": map[string]any{"secret": "s"}, "github": map[string]any{"secret": "s"}}, "")
	reads("first route of duplicate pair", twice["webhooks.routes.GitHub"])
	refused("second route of duplicate pair", twice["webhooks.routes.github"], "already defined at webhooks.routes.GitHub")
	refused("unknown scheme", parse(map[string]any{"hook": map[string]any{"secret": "s", "scheme": "pigeon"}}, "")["webhooks.routes.hook"],
		"webhooks.routes.hook.scheme")
	refused("invalid JSON filters", parse(map[string]any{"hook": map[string]any{"secret": "s", "filters": "{action"}}, "")["webhooks.routes.hook"],
		"webhooks.routes.hook.filters")
	refused("non-mapping route", parse(map[string]any{"hook": "github"}, "s")["webhooks.routes.hook"], "route must be a mapping")
}

// TestDurationBoundsAndNullSecret verifies duration limits (NaN, infinity, int32 cap, negative) and secret: nil fallback.
func TestDurationBoundsAndNullSecret(t *testing.T) {
	posted := func(string) bool { return true }

	cases := []struct {
		name    string
		value   any
		wantErr string
	}{
		{name: "NaN", value: math.NaN(), wantErr: "duration must be a finite number of seconds below 68 years."},
		{name: "+Inf", value: math.Inf(1), wantErr: "duration must be a finite number of seconds below 68 years."},
		{name: "-Inf", value: math.Inf(-1), wantErr: "duration must be a finite number of seconds below 68 years."},
		{name: "at int32 cap", value: float64(math.MaxInt32), wantErr: "duration must be a finite number of seconds below 68 years."},
		{name: "negative", value: -1.0, wantErr: "duration cannot be negative."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			routes := Parse("webhooks.routes", map[string]any{
				"hook": map[string]any{"secret": "s", "coalesce_key": "repo", "coalesce_window": tc.value},
			}, "", posted)
			if len(routes) != 1 || len(routes[0].Problems) == 0 {
				t.Fatalf("Parse(%v) = %+v, want validation error %q", tc.value, routes, tc.wantErr)
			}
			if got := strings.Join(routes[0].Problems, " "); !strings.Contains(got, tc.wantErr) {
				t.Fatalf("Parse(%v) problems = %q, want %q", tc.value, got, tc.wantErr)
			}
		})
	}

	// Just below the cap is accepted.
	okRoutes := Parse("webhooks.routes", map[string]any{
		"hook": map[string]any{"secret": "s", "coalesce_key": "repo", "coalesce_max_wait": float64(math.MaxInt32) - 1},
	}, "", posted)
	if len(okRoutes) != 1 || len(okRoutes[0].Problems) > 0 || okRoutes[0].CoalesceMaxWait != float64(math.MaxInt32)-1 {
		t.Fatalf("Parse(below cap) = %+v, want valid route", okRoutes)
	}

	// Explicit secret: nil falls back to the shared secret.
	nullSecret := Parse("webhooks.routes", map[string]any{
		"hook": map[string]any{"secret": nil, "prompt": "x"},
	}, "shared-secret", posted)
	if len(nullSecret) != 1 || len(nullSecret[0].Problems) > 0 || !nullSecret[0].Shared || nullSecret[0].Secret != "shared-secret" {
		t.Fatalf("Parse(secret: nil) = %+v, want Shared=true and Secret=shared-secret", nullSecret)
	}
}
