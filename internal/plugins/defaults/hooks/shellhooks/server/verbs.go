package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	shellhooks "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	hooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs is what HooksService and /hooks do to the hooks, hook folders and webhooks of a profile. Each verb takes the settings of the
// profile it acts on and the request message of its RPC, so a slash command and an RPC client get the same answer.
type Verbs struct {
	config *config.Config
	shell  *shellhooks.Registrant
	// Hook host whose fire sites describe each event, nil when nothing fires events.
	hooks *hooks.Hooks
	// catalog lists the registered tools a hook matcher can name, nil when there are none to list.
	catalog *tools.Registry
}

// refused maps *shellhooks.Refusal errors to Connect FailedPrecondition errors.
func refused(err error) error {
	if refusal, ok := errors.AsType[*shellhooks.Refusal](err); ok {
		return connect.NewError(connect.CodeFailedPrecondition, refusal.Message)
	}
	return err
}

// Said returns the message of err a person reads: the message of a Connect error without its code, else the error as it is.
func Said(err error) string {
	if failure, ok := errors.AsType[*connect.Error](err); ok {
		return failure.Message()
	}
	return err.Error()
}

// tool is a tool a session of a profile can call, as a hook matcher names it.
type tool struct {
	name, title, about, group string
}

// callable lists the tools a session of cfg's profile can call, the shared tools and the profile's own, never a tool only another
// profile has, ordered by group then title.
func (v *Verbs) callable(cfg *config.Config) []tool {
	if v.catalog == nil {
		return nil
	}
	defs := slices.DeleteFunc(v.catalog.Tools(), func(def tools.Def) bool { return def.Profile != "" && def.Profile != cfg.Profile() })
	groups := tools.Groups(defs)
	out := make([]tool, 0, len(defs))
	seen := map[string]bool{}
	for _, def := range defs {
		if seen[def.Name] {
			continue
		}
		seen[def.Name] = true
		out = append(out, tool{name: def.Name, title: cmp.Or(def.Title, def.Name), about: def.About,
			group: cmp.Or(groups[def.Toolset], def.Group, def.Toolset, "Tools")})
	}
	slices.SortStableFunc(out, func(a, b tool) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.group), strings.ToLower(b.group)), strings.Compare(a.title, b.title),
			strings.Compare(a.name, b.name))
	})
	return out
}

// words names the tools the written matcher names, by their titles where cfg's profile has them, or "every tool". It is empty when
// the matcher is not for tool calls.
func (v *Verbs) words(cfg *config.Config, calls bool, written string) string {
	if !calls {
		return ""
	}
	if shellconfig.Every(written) {
		return "every tool"
	}
	titles := map[string]string{}
	for _, t := range v.callable(cfg) {
		titles[t.name] = t.title
	}
	var said []string
	for _, part := range shellconfig.Parts(written) {
		said = append(said, cmp.Or(titles[part], part))
	}
	return strs.And(said)
}

// approval converts a shellhooks.Approval to its wire value.
func approval(a shellhooks.Approval) hooksv1.Approval {
	switch a {
	case shellhooks.ApprovalAllowed:
		return hooksv1.Approval_APPROVAL_ALLOWED
	case shellhooks.ApprovalNotAllowed:
		return hooksv1.Approval_APPROVAL_NOT_ALLOWED
	case shellhooks.ApprovalChanged:
		return hooksv1.Approval_APPROVAL_CHANGED
	case shellhooks.ApprovalAutomatic:
		return hooksv1.Approval_APPROVAL_AUTOMATIC
	case shellhooks.ApprovalOff:
		return hooksv1.Approval_APPROVAL_OFF
	case shellhooks.ApprovalUnreadable:
		return hooksv1.Approval_APPROVAL_UNREADABLE
	}
	return hooksv1.Approval_APPROVAL_UNSPECIFIED
}

// List builds the full hooks, hook folders, and webhooks state for cfg, preserving unexpanded config values.
func (v *Verbs) List(cfg *config.Config) (*hooksv1.ListResponse, error) {
	views, targets, err := v.shell.Overview(cfg)
	if err != nil {
		return nil, err
	}
	accept := cfg.GetBool(shellconfig.AutoAccept)
	runs := v.shell.Runs(cfg)
	out := &hooksv1.ListResponse{Hooks: []*hooksv1.Hook{}, Webhooks: []*hooksv1.Webhook{}, Events: shellhooks.Events(),
		Points: shellhooks.Points(), AcceptAll: accept, Ignored: shellhooks.Ignored(cfg), Folders: []*hooksv1.Folder{},
		FoldersOn: cfg.GetBool(shellconfig.Folders), Roots: shellhooks.Roots(cfg)}
	for _, name := range out.Points {
		out.Described = append(out.Described, v.described(cfg, name))
	}
	for _, view := range views {
		point, _ := hooks.PointOf(view.Event)
		ran, ok := runs[shellhooks.HookKey(view.Spec)]
		hook := &hooksv1.Hook{Event: view.Event, Command: view.Written, Matcher: view.Matcher.Written, Timeout: int32(view.Timeout),
			FailClosed: view.FailClosed, Allowed: view.Allowed, ApprovedAt: instant(view.ApprovedAt), Changed: view.Drift == 1,
			ChangedWas: instant(view.DriftWas), ChangedNow: instant(view.DriftNow), State: view.State(accept), Tool: point.Tool,
			Blocking: point.Blocking, Unasked: accept && !view.Allowed, Last: lastRun(ran, ok), Unfired: v.shell.Unfired(view.Event),
			MatcherWords: v.words(cfg, point.Tool, view.Matcher.Written), Approval: approval(view.Approval(accept)), Runs: view.Runs(accept),
			Pending: view.Pending(accept), Failing: ok && shellhooks.Failing(ran), Runnable: shellhooks.Runnable(view.Command)}
		if hook.Pending {
			out.Pending++
		}
		out.Hooks = append(out.Hooks, hook)
	}
	for _, f := range v.shell.Folders(cfg) {
		ran, ok := runs[shellhooks.FolderKey(f.Dir)]
		folder := &hooksv1.Folder{Name: f.Base, Title: f.Folder.Name, Description: f.Folder.Description, Path: f.Dir, From: f.From,
			Command: f.Folder.Command, Timeout: int32(f.Folder.Timeout), Off: f.Off, Allowed: f.Allowed, Changed: f.Changed, Unasked: f.Unasked,
			ApprovedAt: instant(f.ApprovedAt), State: f.State(), Notes: f.Folder.Notes, Last: lastRun(ran, ok), Approval: approval(f.Approval()),
			Runs: f.Runs(), Pending: f.Pending(), Failing: ok && shellhooks.Failing(ran)}
		if f.Err != nil {
			folder.Title, folder.Problem = f.Base, f.Err.Error()
		} else {
			folder.Present = f.Present()
		}
		for _, event := range f.Folder.Events {
			folder.Events = append(folder.Events, event.Name)
		}
		folder.Unfired = v.shell.Idle(f)
		if folder.Pending {
			out.Pending++
		}
		out.Folders = append(out.Folders, folder)
	}
	for _, target := range targets {
		webhook := &hooksv1.Webhook{Label: target.Label(), Url: target.Address, Events: target.Events, Matcher: target.Matcher.Written,
			Timeout: int32(target.Timeout), Signed: target.Secret != "", Key: target.Key, Name: target.Name, SecretEnv: target.Variable,
			State: target.State(), PausedBy: target.PausedBy(), Paused: target.Missing}
		for _, event := range target.Events {
			if point, _ := hooks.PointOf(event); point.Tool {
				webhook.Tool = true
			}
		}
		webhook.MatcherWords = v.words(cfg, webhook.Tool, target.Matcher.Written)
		webhook.Unfired = v.shell.Unposted(target)
		out.Webhooks = append(out.Webhooks, webhook)
	}
	return out, nil
}

// described builds metadata, sample payload JSON, and emission sites for hook point name.
func (v *Verbs) described(cfg *config.Config, name string) *hooksv1.Point {
	known, _ := hooks.PointOf(name)
	meta := shellconfig.PointOf(name)
	point := &hooksv1.Point{Name: name, Answers: hooks.Answers(name), Title: meta.Title, About: meta.About, Group: meta.Group,
		Tool: known.Tool, Blocking: known.Blocking, Shell: !known.NoShell}
	if known.NoShell {
		if example, ok := hooks.Example(name); ok {
			if text, err := json.MarshalIndent(example, "", "  "); err == nil {
				point.Example = string(text)
			}
		}
	} else if text, err := shellhooks.Input(context.Background(), cfg, name); err == nil {
		point.Example = text
	}
	for _, site := range v.hooks.Fired(name) {
		point.Sites = append(point.Sites, &hooksv1.Site{By: site.By, When: site.When})
	}
	return point
}

// lastRun converts a shellhooks.Ran summary into its proto representation, or nil if never executed.
func lastRun(ran shellhooks.Ran, ok bool) *hooksv1.LastRun {
	if !ok {
		return nil
	}
	out := &hooksv1.LastRun{At: timestamppb.New(ran.At), Took: durationpb.New(ran.Took), Outcome: ran.Outcome, Failure: ran.Failure,
		Failures: int32(ran.Failures), Lates: int32(ran.Lates), Runs: int32(ran.Runs)}
	if !ran.FailedAt.IsZero() {
		out.FailedAt = timestamppb.New(ran.FailedAt)
	}
	return out
}

// instant parses an RFC3339Nano timestamp string into a proto Timestamp, returning nil on error.
func instant(text string) *timestamppb.Timestamp {
	at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(text))
	if err != nil {
		return nil
	}
	return timestamppb.New(at)
}

// fields maps EditRequest fields to raw config keys and values.
func fields(request *hooksv1.EditRequest) map[string]any {
	out := map[string]any{}
	for _, field := range request.GetFields() {
		switch field {
		case shellconfig.Command:
			out[field] = request.GetTo()
		case shellconfig.Matcher:
			out[field] = request.GetMatcher()
		case shellconfig.Timeout:
			if request.GetTimeout() > 0 {
				out[field] = int(request.GetTimeout())
			} else {
				out[field] = nil
			}
		case shellconfig.Block:
			if request.GetFailClosed() {
				out[field] = true
			} else {
				out[field] = nil
			}
		default:
			out[field] = nil
		}
	}
	return out
}

// changed returns the updated hooks listing after a mutation, translating refusal errors.
func (v *Verbs) changed(cfg *config.Config, removed int, said, key string, err error) (*hooksv1.ChangeResponse, error) {
	if err != nil {
		return nil, refused(err)
	}
	listing, err := v.List(cfg)
	if err != nil {
		return nil, err
	}
	return &hooksv1.ChangeResponse{Hooks: listing, Removed: int32(removed), Said: said, Key: key}, nil
}

// stored resolves the raw configured hook command matching command on event.
func (v *Verbs) stored(cfg *config.Config, event, command string) string {
	return v.shell.Stored(cfg, event, strings.TrimSpace(command))
}

// still says how automatic approval keeps running what was revoked, and how to turn it off.
func still(cfg *config.Config) string {
	said := " Automatic approval is on, so it still runs."
	_, setting, _ := cfg.Setting(shellconfig.AutoAccept)
	if source, variable := cfg.Source(setting); source == config.FromEnvironment {
		return said + " Unset " + variable + " in the environment to turn it off."
	}
	return said + " Turn it off with " + shellhooks.Slash("auto-accept", "off") + "."
}

// Add adds a shell hook to an event and optionally approves it.
func (v *Verbs) Add(cfg *config.Config, request *hooksv1.AddRequest) (*hooksv1.ChangeResponse, error) {
	said, err := v.shell.AddHook(cfg, shellhooks.Hook{Event: request.GetEvent(), Command: strings.TrimSpace(request.GetCommand()),
		Matcher: request.GetMatcher(), Timeout: int(request.GetTimeout()), Block: request.GetFailClosed()}, request.GetAllow())
	return v.changed(cfg, 0, said, "", err)
}

// Edit updates fields on a shell hook, then moves it to request.event_to when that names another event.
func (v *Verbs) Edit(cfg *config.Config, request *hooksv1.EditRequest) (*hooksv1.ChangeResponse, error) {
	event, command := request.GetEvent(), v.stored(cfg, request.GetEvent(), request.GetCommand())
	to := strings.TrimSpace(request.GetEventTo())
	if len(request.GetFields()) == 0 && to == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name at least one change: the command, the tools, the timeout, blocking, "+
			"or another event.")
	}
	var said []string
	if len(request.GetFields()) > 0 {
		edited, err := v.shell.EditHook(cfg, event, command, fields(request))
		if err != nil {
			return nil, refused(err)
		}
		said = append(said, edited)
		if slices.Contains(request.GetFields(), shellconfig.Command) {
			command = strings.TrimSpace(request.GetTo())
		}
	}
	if to != "" && to != event {
		moved, err := v.shell.MoveHook(cfg, event, command, to)
		if err != nil {
			return nil, refused(err)
		}
		said = append(said, moved)
	}
	return v.changed(cfg, 0, strings.Join(said, " "), "", nil)
}

// Remove removes a shell hook from settings along with its approval.
func (v *Verbs) Remove(cfg *config.Config, request *hooksv1.RemoveRequest) (*hooksv1.ChangeResponse, error) {
	event, command := request.GetEvent(), v.stored(cfg, request.GetEvent(), request.GetCommand())
	title := shellconfig.PointOf(event).Title
	removed, err := v.shell.Remove(cfg, event, command)
	if err == nil && removed == 0 {
		err = &shellhooks.Refusal{Message: "Hook " + command + " was not found on " + title + "."}
	}
	return v.changed(cfg, removed, "Removed "+command+" from "+title+".", "", err)
}

// Allow approves a shell hook command to run.
func (v *Verbs) Allow(cfg *config.Config, request *hooksv1.AllowRequest) (*hooksv1.ChangeResponse, error) {
	command := v.stored(cfg, request.GetEvent(), request.GetCommand())
	saved, err := v.shell.Approve(cfg, request.GetEvent(), command)
	said := "Approved " + command + "."
	if !saved {
		said = "Approved " + command + " for this server until it restarts. The allowlist at " + shellhooks.Allowlist(cfg) +
			" could not be written."
	}
	out, err := v.changed(cfg, 0, said, "", err)
	if out != nil {
		out.Unsaved = !saved
	}
	return out, err
}

// Revoke takes back the approval of a hook command on one event, or on every event when the event is empty.
func (v *Verbs) Revoke(cfg *config.Config, request *hooksv1.RevokeRequest) (*hooksv1.ChangeResponse, error) {
	event := strings.TrimSpace(request.GetEvent())
	command := v.stored(cfg, event, request.GetCommand())
	removed, err := v.shell.Revoke(cfg, event, command)
	on := ""
	if event != "" {
		on = " on " + shellconfig.PointOf(event).Title
	}
	said := "Revoked approval for " + command + on + ". The hook stays in settings."
	if removed == 0 {
		said = command + " was not approved" + on + ", so nothing changed."
	}
	runs := cfg.GetBool(shellconfig.AutoAccept) && slices.ContainsFunc(v.shell.Configured(cfg), func(spec shellhooks.Spec) bool {
		return spec.Written == command && (event == "" || spec.Event == event)
	})
	if runs {
		said += still(cfg)
	}
	out, err := v.changed(cfg, removed, said, "", err)
	if out != nil {
		out.Runs = runs
	}
	return out, err
}

// sample returns the tool of the sample call of event, or "" when it names none.
func sample(event string) string {
	name, _ := shellhooks.Sample(event, "")["tool_name"].(string)
	return name
}

// toolFor returns the tool a test of spec calls: tool when the matcher covers it, else for no tool the tool of the sample event when
// the matcher covers it, else the first tool of the profile the matcher covers, ordered by group then title. It is empty for events
// that are not tool calls.
func (v *Verbs) toolFor(cfg *config.Config, spec shellhooks.Spec, tool string) (string, error) {
	if point, _ := hooks.PointOf(spec.Event); !point.Tool {
		return "", nil
	}
	words := v.words(cfg, true, spec.Matcher.Written)
	if tool != "" {
		if ok, _ := spec.Matcher.Matches(tool); !ok {
			return "", &shellhooks.Refusal{Message: spec.Written + " does not run for " + tool + ". It runs for " + words + "."}
		}
		return tool, nil
	}
	if first := sample(spec.Event); first != "" {
		if ok, _ := spec.Matcher.Matches(first); ok {
			return first, nil
		}
	}
	for _, t := range v.callable(cfg) {
		if ok, _ := spec.Matcher.Matches(t.name); ok {
			return t.name, nil
		}
	}
	return "", &shellhooks.Refusal{Message: "No tool available to this profile matches " + words + ". Give a tool to test with."}
}

// run converts a shellhooks.Run result into its proto representation.
func run(r *shellhooks.Run) *hooksv1.Run {
	if r == nil {
		return nil
	}
	out := &hooksv1.Run{Error: r.Error, TimedOut: r.TimedOut, Truncated: r.Truncated, Took: durationpb.New(r.Took), Stdout: r.Stdout,
		Stderr: r.Stderr, Directive: shellhooks.Wire(r.Directive)}
	if r.Code != nil {
		out.Exited, out.ExitCode = true, int32(*r.Code)
	}
	return out
}

// Test runs the hooks of an event once against a sample payload, or the one hook request.command names, each as a call of a tool its
// matcher covers.
func (v *Verbs) Test(ctx context.Context, cfg *config.Config, request *hooksv1.TestRequest) (*hooksv1.TestResponse, error) {
	event := strings.TrimSpace(request.GetEvent())
	if !shellhooks.Shell(event) {
		return nil, connect.NewError(connect.CodeInvalidArgument, Said(shellhooks.Unknown(event)))
	}
	var given map[string]any
	if payload := strings.TrimSpace(request.GetPayload()); payload != "" {
		if err := json.Unmarshal([]byte(payload), &given); err != nil || given == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, `Sample event payload must be a JSON object, such as {"args": {}}.`)
		}
	}
	tool := strings.TrimSpace(request.GetTool())
	if point, _ := hooks.PointOf(event); point.Tool && tool == "" {
		tool, _ = given["tool_name"].(string)
	}
	if command := strings.TrimSpace(request.GetCommand()); command != "" {
		written := v.stored(cfg, event, command)
		spec, ok := v.shell.Find(cfg, event, written)
		if !ok {
			return nil, refused(&shellhooks.Refusal{Message: "Hook " + written + " was not found on " + shellconfig.PointOf(event).Title + "."})
		}
		used, err := v.toolFor(cfg, spec, tool)
		if err != nil {
			return nil, refused(err)
		}
		r, err := v.shell.TestOne(ctx, cfg, event, written, used, given)
		if err != nil {
			return nil, refused(err)
		}
		return &hooksv1.TestResponse{Runs: []*hooksv1.Tested{{Command: written, Run: run(r), Tool: used}}, Tool: used}, nil
	}
	out := &hooksv1.TestResponse{Tool: tool}
	for _, spec := range v.shell.Configured(cfg) {
		if spec.Event != event {
			continue
		}
		tested := &hooksv1.Tested{Command: spec.Written}
		used, err := v.toolFor(cfg, spec, tool)
		if err != nil {
			tested.Skipped = err.Error()
			out.Runs = append(out.Runs, tested)
			continue
		}
		r, err := v.shell.TestOne(ctx, cfg, event, spec.Written, used, given)
		if err != nil {
			return nil, refused(err)
		}
		tested.Run, tested.Tool = run(r), used
		out.Runs = append(out.Runs, tested)
	}
	return out, nil
}

// Check validates hook scripts, approvals, modification state, and sample execution of every hook or of one.
func (v *Verbs) Check(ctx context.Context, cfg *config.Config, request *hooksv1.CheckRequest) (*hooksv1.CheckResponse, error) {
	var specs []shellhooks.Spec
	if request.GetEvent() == "" && request.GetCommand() == "" {
		specs = v.shell.Configured(cfg)
	} else {
		written := v.stored(cfg, request.GetEvent(), request.GetCommand())
		spec, ok := v.shell.Find(cfg, request.GetEvent(), written)
		if !ok {
			return nil, refused(&shellhooks.Refusal{Message: "Hook " + strings.TrimSpace(request.GetCommand()) + " was not found on " +
				shellconfig.PointOf(request.GetEvent()).Title + "."})
		}
		specs = []shellhooks.Spec{spec}
	}
	out := &hooksv1.CheckResponse{}
	for _, spec := range specs {
		check, err := v.shell.Check(ctx, cfg, spec)
		if err != nil {
			return nil, err
		}
		out.Checks = append(out.Checks, &hooksv1.Checked{Event: spec.Event, Command: spec.Written, Timeout: int32(spec.Timeout),
			Runnable: check.Runnable, Allowed: check.Allowed, ApprovedAt: instant(check.ApprovedAt), Compared: check.Compared,
			Changed: check.Compared && check.Drift == 1, ChangedWas: instant(check.DriftWas), ChangedNow: instant(check.DriftNow),
			Run: run(check.Run), Output: check.Output, Problems: int32(check.Problems), Listed: check.Listed})
	}
	return out, nil
}

// Accept approves every shell hook and hook folder of the profile not approved yet.
func (v *Verbs) Accept(ctx context.Context, cfg *config.Config) (*hooksv1.AcceptResponse, error) {
	count, unsaved, err := v.shell.Accepted(ctx, cfg)
	if err != nil {
		return nil, refused(err)
	}
	said := fmt.Sprintf("Approved the %d hooks and hook folders that were waiting for approval.", count)
	switch count {
	case 0:
		said = "No hooks or hook folders were waiting for approval."
	case 1:
		said = "Approved the one hook or hook folder that was waiting for approval."
	}
	if unsaved {
		said += " Some of these approvals hold for this server until it restarts, because the allowlist at " + shellhooks.Allowlist(cfg) +
			" could not be written."
	}
	return &hooksv1.AcceptResponse{Allowed: int32(count), Unsaved: unsaved, Said: said}, nil
}

// Match validates a tool matcher for an event and reports which tools of the profile it names and covers.
func (v *Verbs) Match(cfg *config.Config, request *hooksv1.MatchRequest) (*hooksv1.MatchResponse, error) {
	event := strings.TrimSpace(request.GetEvent())
	written := strings.TrimSpace(request.GetMatcher())
	calls := true
	if event != "" {
		point, known := hooks.PointOf(event)
		if !known {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("Unknown hook event %q. Valid events: %s.", event,
				strings.Join(shellhooks.Points(), ", ")))
		}
		calls = point.Tool
	}
	out := &hooksv1.MatchResponse{Valid: true, Named: shellconfig.Parts(written), Words: v.words(cfg, true, written)}
	if err := shellhooks.CheckMatcher(cfg, event, written); err != nil {
		out.Valid, out.Problem = false, Said(err)
	}
	if !calls {
		out.Words = ""
	}
	expanded, _ := cfg.Expanded(written).(string)
	m, err := shellhooks.Compile(expanded)
	named := shellconfig.Parts(strings.TrimSpace(expanded))
	for _, t := range v.callable(cfg) {
		matched := false
		if err == nil {
			matched, _ = m.Matches(t.name)
		}
		listed := &hooksv1.MatchedTool{Name: t.name, Title: t.title, About: t.about, Group: t.group, Named: slices.Contains(named, t.name)}
		listed.Covered = !listed.Named && matched
		out.Tools = append(out.Tools, listed)
	}
	return out, nil
}

// AddWebhook adds an outbound webhook with all of its fields.
func (v *Verbs) AddWebhook(cfg *config.Config, request *hooksv1.AddWebhookRequest) (*hooksv1.ChangeResponse, error) {
	key, said, err := v.shell.AddWebhook(cfg, shellhooks.Webhook{URL: request.GetUrl(), Events: request.GetEvents(), Name: request.GetName(),
		Matcher: request.GetMatcher(), Timeout: int(request.GetTimeout()), Secret: request.GetSecret(), SecretEnv: request.GetSecretEnv()})
	return v.changed(cfg, 0, said, key, err)
}

// webhookFields maps EditWebhookRequest fields to raw config keys and values, an empty value resetting its field.
func webhookFields(request *hooksv1.EditWebhookRequest) (map[string]any, error) {
	out := map[string]any{}
	for _, field := range request.GetFields() {
		var value any
		switch field {
		case shellconfig.URL:
			value = request.GetUrl()
		case shellconfig.Posted:
			if events := request.GetEvents(); len(events) > 0 {
				value = slices.Clone(events)
			}
		case shellconfig.Name:
			value = request.GetName()
		case shellconfig.Matcher:
			value = request.GetMatcher()
		case shellconfig.Timeout:
			if timeout := request.GetTimeout(); timeout > 0 {
				value = int(timeout)
			}
		case shellconfig.Secret:
			value = request.GetSecret()
		case shellconfig.SecretEnv:
			value = request.GetSecretEnv()
		default:
			return nil, &shellhooks.Refusal{Message: "Unknown webhook setting " + field + ". Valid settings: " + strings.Join([]string{
				shellconfig.URL, shellconfig.Posted, shellconfig.Name, shellconfig.Matcher, shellconfig.Timeout, shellconfig.Secret,
				shellconfig.SecretEnv}, ", ") + "."}
		}
		out[field] = value
	}
	return out, nil
}

// EditWebhook updates fields on the webhook request.key names by key, name or address.
func (v *Verbs) EditWebhook(cfg *config.Config, request *hooksv1.EditWebhookRequest) (*hooksv1.ChangeResponse, error) {
	key, err := v.shell.WebhookKey(cfg, request.GetKey())
	if err != nil {
		return nil, refused(err)
	}
	if len(request.GetFields()) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name at least one webhook setting to change.")
	}
	changes, err := webhookFields(request)
	if err != nil {
		return nil, refused(err)
	}
	said, err := v.shell.EditWebhookFields(cfg, key, changes)
	return v.changed(cfg, 0, said, key, err)
}

// RemoveWebhook removes the webhook request.key names by key, name or address.
func (v *Verbs) RemoveWebhook(cfg *config.Config, request *hooksv1.RemoveWebhookRequest) (*hooksv1.ChangeResponse, error) {
	key, err := v.shell.WebhookKey(cfg, request.GetKey())
	if err != nil {
		return nil, refused(err)
	}
	said, err := v.shell.RemoveWebhook(cfg, key)
	return v.changed(cfg, 1, said, key, err)
}

// TestWebhook sends a sample of a subscribed event to a webhook, or reports that it is paused.
func (v *Verbs) TestWebhook(ctx context.Context, cfg *config.Config, request *hooksv1.TestWebhookRequest) (*hooksv1.TestWebhookResponse,
	error) {
	tried, err := v.shell.TestWebhook(ctx, cfg, request.GetKey(), request.GetEvent())
	if err != nil {
		return nil, refused(err)
	}
	return &hooksv1.TestWebhookResponse{Ok: tried.OK, Status: int32(tried.Status), Said: tried.Said, Paused: tried.Paused}, nil
}

// AllowFolder approves a hook folder for its current contents.
func (v *Verbs) AllowFolder(cfg *config.Config, request *hooksv1.FolderRequest) (*hooksv1.ChangeResponse, error) {
	name := strings.TrimSpace(request.GetName())
	saved, err := v.shell.AllowFolder(cfg, name)
	said := "Approved hook folder " + name + ". It needs approval again if HOOK.yaml or its command changes."
	if !saved {
		said = "Approved hook folder " + name + " for this server until it restarts. The allowlist at " + shellhooks.Allowlist(cfg) +
			" could not be written."
	}
	out, err := v.changed(cfg, 0, said, "", err)
	if out != nil {
		out.Unsaved = !saved
	}
	return out, err
}

// RevokeFolder takes back the approval of a hook folder and leaves its files on disk.
func (v *Verbs) RevokeFolder(cfg *config.Config, request *hooksv1.FolderRequest) (*hooksv1.ChangeResponse, error) {
	name := strings.TrimSpace(request.GetName())
	was, err := v.shell.RevokeFolder(cfg, name)
	said := "Revoked approval for hook folder " + name + ". Its files stay on disk."
	removed := 1
	if !was {
		said, removed = "Hook folder "+name+" was not approved, so nothing changed.", 0
	}
	f, found := v.shell.Folder(cfg, name)
	runs := err == nil && found && f.Runs()
	if runs {
		said += still(cfg)
	}
	out, err := v.changed(cfg, removed, said, "", err)
	if out != nil {
		out.Runs = runs
	}
	return out, err
}

// SwitchFolder turns a hook folder on or off for the profile while keeping its approval.
func (v *Verbs) SwitchFolder(cfg *config.Config, request *hooksv1.SwitchFolderRequest) (*hooksv1.ChangeResponse, error) {
	said, err := v.shell.SwitchFolder(cfg, strings.TrimSpace(request.GetName()), request.GetOn())
	return v.changed(cfg, 0, said, "", err)
}

// TestFolder runs a hook folder once against a sample of one of its events.
func (v *Verbs) TestFolder(ctx context.Context, cfg *config.Config, request *hooksv1.TestFolderRequest) (*hooksv1.TestResponse, error) {
	name := strings.TrimSpace(request.GetName())
	r, err := v.shell.TestFolder(ctx, cfg, name, strings.TrimSpace(request.GetEvent()))
	if err != nil {
		return nil, refused(err)
	}
	return &hooksv1.TestResponse{Runs: []*hooksv1.Tested{{Command: name, Run: run(r)}}}, nil
}
