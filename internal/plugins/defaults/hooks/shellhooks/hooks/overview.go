package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
)

// One configured hook with its consent
type View struct {
	Spec
	// On the allowlist, so it runs
	Allowed bool
	// When it was allowed, empty when the allowlist does not say
	ApprovedAt string
	// 1 when the script changed since it was allowed, 0 when it did not, -1 when that cannot be told. With its time then and now
	Drift    int
	DriftWas string
	DriftNow string
}

// What checking one configured hook found
type Check struct {
	// The script is there and can run as the command runs it
	Runnable bool
	Allowed  bool
	// On the allowlist, a person having allowed it. false for a hook that runs with no approval of its own: one the launch accepted, or any
	// while Run without asking is on
	Listed bool
	// When it was allowed, empty when the allowlist does not say
	ApprovedAt string
	// Whether the allowlist holds a script time to compare, with Drift as a View has it when it does
	Compared bool
	Drift    int
	DriftWas string
	DriftNow string
	// Run on a sample event, nil for a hook that is not allowed or cannot run
	Run *Run
	// What a finished run printed: empty, json or invalid
	Output string
	// How many of the findings are problems
	Problems int
}

// Events a shell hook may be set on: every point but those whose answer a command cannot give
func Events() []string {
	var out []string
	for _, name := range hooks.Points() {
		if point, _ := hooks.PointOf(name); !point.NoShell {
			out = append(out, name)
		}
	}
	return out
}

// Names the events setting keeps hooks under that no shell hook runs on, sorted: their hooks are left out
func Ignored(cfg *config.Config) []string {
	block, _ := cfg.Written(shellconfig.Events).(map[string]any)
	var out []string
	for _, name := range slices.Sorted(maps.Keys(block)) {
		if point, known := hooks.PointOf(name); !known || point.NoShell {
			out = append(out, name)
		}
	}
	return out
}

// Every configured hook of the profile with its consent, and every outbound webhook
func (r *Registrant) Overview(cfg *config.Config) ([]View, []*Target, error) {
	specs := r.Configured(cfg)
	targets := r.Targets(cfg)
	views := make([]View, 0, len(specs))
	// One read of the allowlist gives both what is allowed and the approval of each hook
	list := r.list(cfg)
	allowed := r.consented(cfg, list.pairs)
	// Each script as it is now, by the command that runs it, so a script several hooks run is looked at once
	scripts := map[string]scriptNow{}
	for _, spec := range specs {
		view := View{Spec: spec, Allowed: allowed[spec.pair()], Drift: -1}
		if view.Allowed {
			if entry := list.entries[spec.pair()]; config.Truthy(entry["approved_at"]) {
				view.ApprovedAt = fmt.Sprint(entry["approved_at"])
				now, seen := scripts[spec.Command]
				if !seen {
					now = scriptOf(spec.Command)
					scripts[spec.Command] = now
				}
				var err error
				if view.Drift, view.DriftWas, view.DriftNow, err = drift(now, entry); err != nil {
					return nil, nil, err
				}
			}
		}
		views = append(views, view)
	}
	return views, targets, nil
}

// A hook's script as it is now: its time as the allowlist writes it and the digest of its bytes, each empty when it is missing
type scriptNow struct {
	at, sum string
}

func scriptOf(command string) scriptNow {
	at, _ := Mtime(command)
	return scriptNow{at: at, sum: ScriptDigest(command)}
}

// drift reports whether the hook's script changed since it was allowed. It compares digests when the approval has a digest, because a
// script changed in its approval's clock tick, or restored with an older time, has a misleading time. Otherwise it compares the script's
// current time. It returns 1 when the script changed, 0 when it did not and -1 when this is unknown, with the recorded and current times
func drift(now scriptNow, entry map[string]any) (int, string, string, error) {
	recorded := entry["script_mtime_at_approval"]
	at := show(recorded)
	if text, ok := recorded.(string); ok {
		at = text
	}
	if was, ok := entry["script_digest_at_approval"].(string); ok && was != "" && now.sum != "" {
		if was != now.sum {
			return 1, at, now.at, nil
		}
		return 0, at, now.at, nil
	}
	return driftByTime(now.at, recorded, at)
}

// driftByTime reports whether the hook's script changed since it was allowed, using only its time, for an approval without a digest
func driftByTime(now string, recorded any, at string) (int, string, string, error) {
	if now == "" || !config.Truthy(recorded) {
		return -1, at, now, nil
	}
	text, ok := recorded.(string)
	if !ok {
		return 0, at, now, fmt.Errorf("The allowlist keeps the time of the hook script as %s, where it should be text.", kindOf(recorded))
	}
	switch {
	case now > text:
		return 1, at, now, nil
	case now == text:
		return 0, at, now, nil
	}
	return -1, at, now, nil
}

// Sample event of the point for a run of a hook: the example the hooks declare of the event the point fires, so a hook is tried on every
// field it is handed when the point fires, naming the tool when one is given. No field for a name that is no point
func Sample(event, tool string) map[string]any {
	payload, ok := hooks.Example(event)
	if !ok {
		payload = map[string]any{}
	}
	if tool != "" {
		payload["tool_name"] = tool
	}
	return payload
}

// What a shell hook of the event reads on its input when the event fires, as indented JSON a user reads, made of the sample event: the
// event's name, the tool and its arguments, the session, the folder and the profile, and every other field of the event under extra
func Input(ctx context.Context, cfg *config.Config, event string) (string, error) {
	compact, err := raw(input(ctx, cfg, event, Sample(event, "")))
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, compact, "", "  "); err != nil {
		return "", err
	}
	return out.String(), nil
}

// Runs every configured hook of the event once on its sample event, the fields given laid over it. With a tool, only the hooks of tool
// calls whose matcher names it. The hooks it ran, each with how it went
func (r *Registrant) Test(ctx context.Context, cfg *config.Config, event, tool string, fields map[string]any) ([]Spec, []*Run, error) {
	payload := Sample(event, tool)
	for k, v := range fields {
		payload[k] = v
	}
	var specs []Spec
	for _, spec := range r.Configured(cfg) {
		if spec.Event != event {
			continue
		}
		if point, _ := hooks.PointOf(spec.Event); tool != "" && point.Tool {
			matches, err := spec.Matcher.Matches(tool)
			if err != nil {
				return nil, nil, err
			}
			if !matches {
				continue
			}
		}
		specs = append(specs, spec)
	}
	runs := make([]*Run, 0, len(specs))
	for _, spec := range specs {
		run, err := r.once(ctx, cfg, spec, payload)
		if err != nil {
			return nil, nil, err
		}
		runs = append(runs, run)
	}
	return specs, runs, nil
}

// Runs one configured hook once on its sample event, naming the tool when one is given
func (r *Registrant) TestOne(ctx context.Context, cfg *config.Config, event, command, tool string) (*Run, error) {
	spec, ok := r.Find(cfg, event, command)
	if !ok {
		return nil, &Refusal{Message: "There is no hook " + command + " on " + title(event) + "."}
	}
	return r.once(ctx, cfg, spec, Sample(event, tool))
}

// Checks a configured hook: whether its script can run, whether it is allowed and unchanged since, and how a run of an allowed hook that
// can run ends on its sample event
func (r *Registrant) Check(ctx context.Context, cfg *config.Config, spec Spec) (*Check, error) {
	check, err := r.Inspect(cfg, spec)
	if err != nil || !check.Allowed || !check.Runnable {
		return check, err
	}
	run, err := r.once(ctx, cfg, spec, Sample(spec.Event, ""))
	if err != nil {
		return check, err
	}
	check.Run = run
	switch stdout := strings.TrimSpace(run.Stdout); {
	case run.TimedOut, run.Error != "":
		check.Problems++
	case stdout == "":
		check.Output = "empty"
	case json.Valid([]byte(stdout)):
		check.Output = "json"
	default:
		check.Output = "invalid"
		check.Problems++
	}
	return check, nil
}

// Looks at a configured hook without running it: whether its script can run, and whether it is allowed and unchanged since
func (r *Registrant) Inspect(cfg *config.Config, spec Spec) (*Check, error) {
	check := &Check{Runnable: Runnable(spec.Command), Drift: -1}
	if !check.Runnable {
		check.Problems++
	}
	list := r.list(cfg)
	entry, allowed := list.entries[spec.pair()], r.consented(cfg, list.pairs)
	// A hook runs once the allowlist holds it, the launch accepted it or Run without asking lets every hook run, as the list of hooks says it
	if check.Allowed = len(entry) > 0 || allowed[spec.pair()] || cfg.GetBool(shellconfig.AutoAccept); !check.Allowed {
		check.Problems++
		return check, nil
	}
	if check.Listed = len(entry) > 0; check.Listed {
		if at, ok := entry["approved_at"]; ok && at != nil {
			check.ApprovedAt = fmt.Sprint(at)
		}
	}
	if config.Truthy(entry["script_mtime_at_approval"]) || config.Truthy(entry["script_digest_at_approval"]) {
		var err error
		if check.Drift, check.DriftWas, check.DriftNow, err = drift(scriptOf(spec.Command), entry); err != nil {
			return check, err
		}
		check.Compared = true
		if check.Drift == 1 {
			check.Problems++
		}
	}
	return check, nil
}
