package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
)

// View pairs a configured hook spec with its approval status and script drift metadata.
type View struct {
	Spec
	// Whether the hook is approved to run.
	Allowed bool
	// Approval timestamp from the allowlist, or empty if unavailable.
	ApprovedAt string
	// Drift is 1 if the script changed since approval, 0 if unchanged, and -1 if unknown.
	Drift    int
	DriftWas string
	DriftNow string
}

// Approval says whether a shell hook or hook folder may run, and why. Its values follow hooksv1.Approval.
type Approval int

// Approvals of a shell hook or hook folder.
const (
	// ApprovalAllowed is approved for what it runs now.
	ApprovalAllowed Approval = iota + 1
	// ApprovalNotAllowed is not approved and does not run.
	ApprovalNotAllowed
	// ApprovalChanged was approved and changed since: a shell hook still runs, a hook folder does not.
	ApprovalChanged
	// ApprovalAutomatic is not approved and runs because automatic approval is on.
	ApprovalAutomatic
	// ApprovalOff is a hook folder turned off for the profile.
	ApprovalOff
	// ApprovalUnreadable is a hook folder whose HOOK.yaml cannot be read.
	ApprovalUnreadable
)

// Label returns the words that show a.
func (a Approval) Label() string {
	switch a {
	case ApprovalAllowed:
		return "Allowed"
	case ApprovalChanged:
		return "Changed since you allowed it"
	case ApprovalAutomatic:
		return "Allowed automatically"
	case ApprovalOff:
		return "Off"
	case ApprovalUnreadable:
		return "Can't be read"
	}
	return "Not allowed"
}

// Approval returns whether the hook may run, and why, with automatic approval on when accept is set.
func (v View) Approval(accept bool) Approval {
	switch {
	case v.Allowed && v.Drift == 1:
		return ApprovalChanged
	case v.Allowed:
		return ApprovalAllowed
	case accept:
		return ApprovalAutomatic
	}
	return ApprovalNotAllowed
}

// State returns the display label for the hook approval and drift state.
func (v View) State(accept bool) string {
	return v.Approval(accept).Label()
}

// Runs reports whether the hook runs when its event fires: approved, or approved automatically when accept is set.
func (v View) Runs(accept bool) bool {
	return v.Allowed || accept
}

// Pending reports whether the hook waits for approval: neither approved nor approved automatically when accept is set.
func (v View) Pending(accept bool) bool {
	return !v.Runs(accept)
}

// Failing reports whether the runs recorded in ran failed or timed out Late times or more in a row.
func Failing(ran Ran) bool {
	return ran.Failures >= Late
}

// Pending counts the shell hooks and hook folders of the profile that wait for approval.
func (r *Registrant) Pending(cfg *config.Config) (int, error) {
	views, _, err := r.Overview(cfg)
	if err != nil {
		return 0, err
	}
	accept := cfg.GetBool(shellconfig.AutoAccept)
	n := 0
	for _, view := range views {
		if view.Pending(accept) {
			n++
		}
	}
	for _, f := range r.Folders(cfg) {
		if f.Pending() {
			n++
		}
	}
	return n, nil
}

// Check stores diagnostic findings and a sample run result for one configured hook.
type Check struct {
	// Whether the script exists and has required permissions.
	Runnable bool
	Allowed  bool
	// True only when explicitly recorded in the allowlist, false for an approval held in memory or automatic approval.
	Listed bool
	// Approval timestamp from the allowlist, or empty if unavailable.
	ApprovedAt string
	// Whether recorded script metadata was available to check for drift.
	Compared bool
	Drift    int
	DriftWas string
	DriftNow string
	// Sample run result, or nil if the hook is not approved or not runnable.
	Run *Run
	// Parsed output classification: empty, json, or invalid.
	Output string
	// Number of diagnostic problems found.
	Problems int
}

// Points returns every hook point name in display order: as shellconfig.Place orders them, the points it does not list last in
// alphabetical order.
func Points() []string {
	out := hooks.Points()
	slices.SortStableFunc(out, func(a, b string) int { return shellconfig.Place(a) - shellconfig.Place(b) })
	return out
}

// Events returns the hook point names that support shell hooks, in the display order of Points.
func Events() []string {
	var out []string
	for _, name := range Points() {
		if point, _ := hooks.PointOf(name); !point.NoShell {
			out = append(out, name)
		}
	}
	return out
}

// Unknown is the refusal for event when no shell hook can run on it, naming the events that can.
func Unknown(event string) error {
	return &Refusal{Message: fmt.Sprintf("Unknown hook event %q. Valid events: %s.", event, strings.Join(Events(), ", "))}
}

// Shell reports whether shell hooks can run on event.
func Shell(event string) bool {
	point, known := hooks.PointOf(event)
	return known && !point.NoShell
}

// Ignored returns sorted event keys in the shell hooks config that do not support shell hooks.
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

// Overview returns configured hook views with approval and drift details alongside configured outbound webhooks.
func (r *Registrant) Overview(cfg *config.Config) ([]View, []*Target, error) {
	specs := r.Configured(cfg)
	targets := r.Targets(cfg)
	views := make([]View, 0, len(specs))
	// Read the allowlist once to get both approval status and entry metadata.
	list := r.list(cfg)
	allowed := r.consented(cfg, list.pairs)
	// Deduplicate current script mtime/digest lookups across hooks sharing the same command.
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

// scriptNow captures the current modification timestamp and SHA-256 digest of a hook script.
type scriptNow struct {
	at, sum string
}

func scriptOf(command string) scriptNow {
	at, _ := Mtime(command)
	return scriptNow{at: at, sum: ScriptDigest(command)}
}

// drift checks whether a hook script changed since approval using its digest when recorded, falling back to mtime.
// It returns 1 if changed, 0 if unchanged, and -1 if unknown, along with recorded and current timestamps.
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

// driftByTime compares script modification timestamps when no approval digest was recorded.
func driftByTime(now string, recorded any, at string) (int, string, string, error) {
	if now == "" || !config.Truthy(recorded) {
		return -1, at, now, nil
	}
	text, ok := recorded.(string)
	if !ok {
		return 0, at, now, fmt.Errorf("Allowlist stores script mtime as %s instead of a string.", kindOf(recorded))
	}
	switch {
	case now > text:
		return 1, at, now, nil
	case now == text:
		return 0, at, now, nil
	}
	return -1, at, now, nil
}

// Sample builds an example payload for event, optionally overriding tool_name.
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

// Input formats the sample JSON payload passed to a shell hook stdin for event.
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

// Payload builds the sample payload of event with the fields of fields in place of its own, as a call of tool when tool is not empty.
func Payload(event, tool string, fields map[string]any) map[string]any {
	payload := Sample(event, "")
	maps.Copy(payload, fields)
	if tool != "" {
		payload["tool_name"] = tool
	}
	return payload
}

// TestOne runs the configured hook of event with command once against the sample payload of event, its fields replaced by those of
// fields, as a call of tool when tool is not empty. It records no run.
func (r *Registrant) TestOne(ctx context.Context, cfg *config.Config, event, command, tool string, fields map[string]any) (*Run, error) {
	spec, ok := r.Find(cfg, event, command)
	if !ok {
		return nil, &Refusal{Message: "Hook " + command + " was not found on " + title(event) + "."}
	}
	return r.once(ctx, cfg, spec, Payload(event, tool, fields))
}

// Check inspects a hook for runnability, approval, and drift, then executes a sample run if ready.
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
	case run.cutStdout():
		check.Output = "invalid"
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

// Inspect checks a hook's runnability, approval status, and script drift without executing it.
func (r *Registrant) Inspect(cfg *config.Config, spec Spec) (*Check, error) {
	check := &Check{Runnable: Runnable(spec.Command), Drift: -1}
	if !check.Runnable {
		check.Problems++
	}
	list := r.list(cfg)
	entry, allowed := list.entries[spec.pair()], r.consented(cfg, list.pairs)
	// A hook can run when present in the allowlist, approved in memory until the server restarts, or permitted by automatic approval.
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
