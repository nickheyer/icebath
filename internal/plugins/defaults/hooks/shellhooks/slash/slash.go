package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	shellhooks "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/server"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	hooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// name is the /hooks slash command name.
const name = "hooks"

// usage is the /hooks usage line.
const usage = "[@profile] [status | list | events | event | add | edit | remove | allow | revoke | accept | test | check | auto-accept | " +
	"folders | folder | webhook | help]"

// guide is the /hooks help text.
const guide = "/hooks: shell hooks, hook folders and webhooks\n" +
	"\n" +
	"  status                                      Count hooks and what waits for approval\n" +
	"  list                                        List every hook, hook folder and webhook with its state\n" +
	"  events                                      List the events hooks can run on\n" +
	"  event <event>                               Show what an event sends and what a hook can answer\n" +
	"  add <event> <command> [--tools P] [--timeout S] [--block] [--allow]\n" +
	"                                              Add a hook, and approve it with --allow\n" +
	"  edit <event> <command> [--to C] [--tools P|none] [--timeout S|default] [--block on|off] [--event E]\n" +
	"                                              Change a hook, or move it to event E with its approval\n" +
	"  remove <event> <command>                    Remove a hook and its approval\n" +
	"  allow <event> <command>                     Approve a hook to run\n" +
	"  revoke <command> [--event E]                Take back the approval of a hook\n" +
	"  accept                                      Approve every hook and hook folder waiting for approval\n" +
	"  test <event> [command] [--tool T] [--payload JSON]\n" +
	"                                              Run the hooks of an event on a sample payload\n" +
	"  check [<event> <command>]                   Check that hooks are runnable, approved, unchanged and answer JSON\n" +
	"  auto-accept [on|off|toggle|status]          Turn automatic approval on or off\n" +
	"  folders [on|off|toggle|status]              Turn hook folders on or off\n" +
	"  folder <name> allow|revoke|on|off|test [--event E]\n" +
	"                                              Approve, revoke, turn on, turn off or test a hook folder\n" +
	"  webhook add <url> <event>... [--name N] [--tools P] [--timeout S] [--secret-variable V]\n" +
	"                                              Add a webhook\n" +
	"  webhook set <webhook> <field> <value>       Change address, events, name, tools, timeout, secret or secret-variable\n" +
	"  webhook remove <webhook>                    Remove a webhook\n" +
	"  webhook test <webhook> [--event E]          Send a sample event to a webhook\n" +
	"\n" +
	"A command with spaces goes in quotes. Tools is a pattern of tool names joined by |, such as terminal|write_file, and * or none " +
	"matches every tool. A webhook is named by its key, its name or its address."

type commands struct {
	verbs *server.Verbs
}

// Register adds /hooks (alias /hook) to registry.
func Register(registry *slash.Registry, verbs *server.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{
			Name:        name,
			Aliases:     []string{"hook"},
			Usage:       usage,
			Help:        "Add, approve, test and check shell hooks, hook folders and webhooks",
			Run:         c.hooks,
			Values:      c.values,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenView(name),
		},
	}
}

// verb is one /hooks subcommand.
type verb struct {
	name    string
	aliases []string
	usage   string
	takes   slash.Options
	run     func(c commands, v *call) (string, error)
}

// call is one parsed /hooks subcommand.
type call struct {
	ctx  context.Context
	cfg  *config.Config
	call *slash.Call
	slash.Given
}

// verbs lists every /hooks subcommand.
func verbs() []verb {
	return []verb{
		{name: "status", usage: "status", run: commands.status},
		{name: "list", aliases: []string{"ls"}, usage: "list", run: commands.list},
		{name: "events", usage: "events", run: commands.events},
		{name: "event", usage: "event <event>", run: commands.event},
		{name: "add", usage: "add <event> <command> [--tools P] [--timeout S] [--block] [--allow]",
			takes: slash.Options{Flags: "block allow", Values: "tools timeout"}, run: commands.add},
		{name: "edit", usage: "edit <event> <command> [--to C] [--tools P|none] [--timeout S|default] [--block on|off] [--event E]",
			takes: slash.Options{Values: "to tools timeout block event"}, run: commands.edit},
		{name: "remove", aliases: []string{"rm"}, usage: "remove <event> <command>", run: commands.remove},
		{name: "allow", aliases: []string{"approve"}, usage: "allow <event> <command>", run: commands.allow},
		{name: "revoke", usage: "revoke <command> [--event E]", takes: slash.Options{Values: "event"}, run: commands.revoke},
		{name: "accept", usage: "accept", run: commands.accept},
		{name: "test", usage: "test <event> [command] [--tool T] [--payload JSON]", takes: slash.Options{Values: "tool payload"},
			run: commands.test},
		{name: "check", usage: "check [<event> <command>]", run: commands.check},
		{name: "auto-accept", aliases: []string{"auto_accept"}, usage: "auto-accept [on|off|toggle|status]", run: commands.autoAccept},
		{name: "folders", usage: "folders [on|off|toggle|status]", run: commands.folders},
		{name: "folder", usage: "folder <name> allow|revoke|on|off|test [--event E]", takes: slash.Options{Values: "event"},
			run: commands.folder},
		{name: "webhook", aliases: []string{"webhooks"}, usage: "webhook add|set|remove|test ...",
			takes: slash.Options{Values: "name tools timeout secret-variable event"}, run: commands.webhook},
		{name: "add-webhook", usage: "add-webhook <url> <event>... [--name N] [--tools P] [--timeout S] [--secret-variable V]",
			takes: slash.Options{Values: "name tools timeout secret-variable"}, run: commands.addWebhook},
	}
}

func (c commands) hooks(ctx context.Context, sent *slash.Call) (string, error) {
	return slash.Answered(c.run(ctx, sent))
}

// run parses and executes the words sent with /hooks.
func (c commands) run(ctx context.Context, sent *slash.Call) (string, error) {
	named, rest := profile.Split(sent.Argument)
	cfg := sent.Config
	if named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg = reached
	}
	words, err := strs.Chat(rest)
	if err != nil {
		return "", err
	}
	if len(words) == 0 {
		sent.Open(slash.OpenView(name).WithArgument(strings.TrimSpace(sent.Argument)))
		return c.status(&call{ctx: ctx, cfg: cfg, call: sent})
	}
	if slash.Helping(words[0].Text) {
		return guide, nil
	}
	typed := strings.ToLower(words[0].Text)
	all := verbs()
	at := slices.IndexFunc(all, func(found verb) bool { return found.name == typed || slices.Contains(found.aliases, typed) })
	if at < 0 {
		return "", slash.Wrong(name, usage, "/hooks has no verb "+strs.Typed(words[0].Text)+". Run /hooks help for every verb.")
	}
	found := all[at]
	if slash.Asked(words[1:], 0) {
		return "/hooks " + found.usage, nil
	}
	given, err := slash.Parse(name, found.name, found.usage, found.takes, rest, words[1:])
	if err != nil {
		return "", err
	}
	return found.run(c, &call{ctx: ctx, cfg: cfg, call: sent, Given: given})
}

// trust refuses what lets a command run or agent events leave this computer unless the person at an icebath client asks for it and
// nothing keeps the caller from lowering a protection.
func trust(v *call, what string) error {
	if !surface.IsLocal(v.call.Platform) {
		return errors.New("Only an icebath client can " + what + ".")
	}
	if why := tools.GuardOf(v.ctx); why != "" {
		return errors.New("Cannot " + what + " here. " + strs.Full(why))
	}
	return nil
}

// said turns a verb error into the sentence a person reads.
func said(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(server.Said(err))
}

// changed returns the summary of a change, or the error that stopped it.
func changed(response *hooksv1.ChangeResponse, err error) (string, error) {
	if err != nil {
		return "", said(err)
	}
	return response.GetSaid(), nil
}

// pair reads the <event> <command> words of v, or says what is missing.
func pair(v *call) (string, string, error) {
	if len(v.Words) < 2 {
		return "", "", v.Wrong("Name the event and the command of the hook.")
	}
	return v.Words[0], v.Rest(1), nil
}

// seconds reads a timeout given as whole seconds or as a duration such as 1m30s.
func seconds(typed string) (int32, error) {
	typed = strings.TrimSpace(typed)
	if n, err := strconv.Atoi(typed); err == nil && n >= 0 {
		return int32(n), nil
	}
	if d, err := time.ParseDuration(typed); err == nil && d >= 0 {
		return int32(d / time.Second), nil
	}
	return 0, errors.New("Timeout must be a whole number of seconds, such as 30.")
}

// resets reports whether typed asks to reset a field to its default.
func resets(typed string) bool {
	switch strings.ToLower(strings.TrimSpace(typed)) {
	case "", "none", "default", "reset":
		return true
	}
	return false
}

func (c commands) status(v *call) (string, error) {
	listing, err := c.verbs.List(v.cfg)
	if err != nil {
		return "", fmt.Errorf("Could not inspect hooks: %s", strs.Full(server.Said(err)))
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Hooks for profile %s: %s, %s, %s. Automatic approval is %s, hook folders are %s.", v.cfg.Profile(),
		strs.Count(len(listing.GetHooks()), "shell hook"), strs.Count(len(listing.GetFolders()), "hook folder"),
		strs.Count(len(listing.GetWebhooks()), "webhook"), onOff(listing.GetAcceptAll()), onOff(listing.GetFoldersOn()))
	if n := int(listing.GetPending()); n > 0 {
		waiting := fmt.Sprintf("%d hooks and hook folders are", n)
		if n == 1 {
			waiting = "One hook or hook folder is"
		}
		fmt.Fprintf(&out, " %s waiting for approval. Approve one with /hooks allow <event> <command> or /hooks folder <name> allow, "+
			"or all of them with /hooks accept.", waiting)
	}
	for _, hook := range listing.GetHooks() {
		fmt.Fprintf(&out, "\n- [%s] %s: %s", hook.GetState(), hook.GetEvent(), hook.GetCommand())
	}
	for _, folder := range listing.GetFolders() {
		fmt.Fprintf(&out, "\n- [folder: %s] %s", folder.GetState(), folder.GetTitle())
	}
	for _, webhook := range listing.GetWebhooks() {
		fmt.Fprintf(&out, "\n- [webhook: %s] %s", webhook.GetState(), webhook.GetLabel())
	}
	return out.String(), nil
}

// titles maps each event of listing to its title.
func titles(listing *hooksv1.ListResponse) map[string]string {
	out := map[string]string{}
	for _, point := range listing.GetDescribed() {
		out[point.GetName()] = point.GetTitle()
	}
	return out
}

// facts formats what a hook or webhook runs for, its timeout and its state.
func facts(words string, timeout int32, standing string) string {
	var parts []string
	if words != "" {
		parts = append(parts, "Runs for "+words+".")
	}
	parts = append(parts, "Timeout: "+strs.Span(time.Duration(timeout)*time.Second)+".")
	if standing != "" {
		parts = append(parts, standing)
	}
	return strings.Join(parts, " ")
}

// standing describes the approval of hook and what to do about it.
func standing(hook *hooksv1.Hook) string {
	said := hook.GetState() + "."
	switch hook.GetApproval() {
	case hooksv1.Approval_APPROVAL_AUTOMATIC:
		said = "Approved by automatic approval."
	case hooksv1.Approval_APPROVAL_ALLOWED:
		if at := strs.When(hook.GetApprovedAt().AsTime()); hook.GetApprovedAt() != nil && at != "" {
			said = "Approved " + at + "."
		} else {
			said = "Approved."
		}
	case hooksv1.Approval_APPROVAL_CHANGED:
		said = "The script changed after approval and still runs. Review the change, then approve it again with " +
			shellhooks.Slash("allow", hook.GetEvent(), hook.GetCommand()) + "."
	case hooksv1.Approval_APPROVAL_NOT_ALLOWED:
		said = "Not approved, so it does not run. Approve it with " + shellhooks.Slash("allow", hook.GetEvent(), hook.GetCommand()) + "."
	}
	if hook.GetFailClosed() {
		said += " Blocks the tool call when it fails."
	}
	return said
}

// failing describes the failures of the last runs in last, or "" when the last run went well.
func failing(last *hooksv1.LastRun) string {
	if last == nil || last.GetFailure() == "" || last.GetFailures() == 0 {
		return ""
	}
	return "The last " + strs.Count(int(last.GetFailures()), "run") + " failed: " + strs.Full(last.GetFailure())
}

func (c commands) list(v *call) (string, error) {
	listing, err := c.verbs.List(v.cfg)
	if err != nil {
		return "", said(err)
	}
	named := titles(listing)
	var out strings.Builder
	if ignored := listing.GetIgnored(); len(ignored) > 0 {
		fmt.Fprintf(&out, "Hooks under %s never run, as no shell hook runs on those events. Valid events: %s.\n\n", strs.And(ignored),
			strings.Join(listing.GetEvents(), ", "))
	}
	if hooks := listing.GetHooks(); len(hooks) == 0 {
		out.WriteString("No shell hooks. Add one with /hooks add <event> <command>, and list the events with /hooks events.\n")
	} else {
		fmt.Fprintf(&out, "%s:\n", strs.Capital(strs.Count(len(hooks), "shell hook")))
		event := ""
		for _, hook := range hooks {
			if hook.GetEvent() != event {
				event = hook.GetEvent()
				fmt.Fprintf(&out, "\n  %s (%s)\n", named[event], event)
			}
			fmt.Fprintf(&out, "    %s\n      %s\n", hook.GetCommand(), facts(hook.GetMatcherWords(), hook.GetTimeout(), standing(hook)))
			if !hook.GetRunnable() {
				out.WriteString("      The script is missing or cannot run. Fix its path, or make it executable with chmod +x.\n")
			}
			if text := failing(hook.GetLast()); text != "" {
				fmt.Fprintf(&out, "      %s\n", text)
			}
			if hook.GetUnfired() {
				out.WriteString("      Nothing in this build fires this event, so this hook does not run. Move it with " +
					shellhooks.Slash("edit", event, hook.GetCommand(), "--event", "<event>") + ".\n")
			}
		}
	}
	if folders := listing.GetFolders(); len(folders) > 0 {
		fmt.Fprintf(&out, "\n%s:\n", strs.Capital(strs.Count(len(folders), "hook folder")))
		for _, folder := range folders {
			fmt.Fprintf(&out, "\n  %s (%s)\n      %s\n", folder.GetTitle(), folder.GetName(), folder.GetPath())
			if problem := folder.GetProblem(); problem != "" {
				fmt.Fprintf(&out, "      %s\n", strs.Full(problem))
				continue
			}
			fmt.Fprintf(&out, "      Events: %s. Command: %s. %s.\n", strings.Join(folder.GetEvents(), ", "), folder.GetCommand(),
				folder.GetState())
			if folder.GetPending() {
				fmt.Fprintf(&out, "      Approve it with %s.\n", shellhooks.Slash("folder", folder.GetName(), "allow"))
			}
			if !folder.GetPresent() {
				out.WriteString("      Its command is missing or cannot run.\n")
			}
			if text := failing(folder.GetLast()); text != "" {
				fmt.Fprintf(&out, "      %s\n", text)
			}
			if unfired := folder.GetUnfired(); len(unfired) > 0 {
				fmt.Fprintf(&out, "      It does not run on %s, as nothing in this build fires them.\n", strs.And(unfired))
			}
		}
	}
	webhooks := listing.GetWebhooks()
	if len(webhooks) == 0 {
		out.WriteString("\nNo webhooks. Add one with /hooks webhook add <url> <event>.")
		return out.String(), nil
	}
	fmt.Fprintf(&out, "\n%s:\n", strs.Capital(strs.Count(len(webhooks), "webhook")))
	for _, target := range webhooks {
		fmt.Fprintf(&out, "\n  %s (%s)\n", target.GetLabel(), target.GetKey())
		if target.GetName() != "" {
			fmt.Fprintf(&out, "      Address: %s\n", target.GetUrl())
		}
		state := target.GetState() + "."
		if target.GetPaused() {
			state = "Paused, so no event is posted, because " + target.GetPausedBy() + ". Set it in the profile .env."
		}
		fmt.Fprintf(&out, "      Events: %s. %s\n", strings.Join(target.GetEvents(), ", "), facts(target.GetMatcherWords(),
			target.GetTimeout(), state))
		if unfired := target.GetUnfired(); len(unfired) > 0 {
			fmt.Fprintf(&out, "      It does not post %s, as nothing in this build fires them.\n", strs.And(unfired))
		}
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

func (c commands) events(v *call) (string, error) {
	listing, err := c.verbs.List(v.cfg)
	if err != nil {
		return "", said(err)
	}
	var out strings.Builder
	group := "-"
	for _, point := range listing.GetDescribed() {
		if !point.GetShell() {
			continue
		}
		if point.GetGroup() != group {
			group = point.GetGroup()
			fmt.Fprintf(&out, "\n%s\n", cmp.Or(group, "Other events"))
		}
		var marks []string
		if point.GetTool() {
			marks = append(marks, "takes tools")
		}
		if point.GetBlocking() {
			marks = append(marks, "can block")
		}
		if len(point.GetSites()) == 0 {
			marks = append(marks, "not fired by this build")
		}
		line := "  " + point.GetName() + ": " + point.GetTitle()
		if about := point.GetAbout(); about != "" {
			line += ". " + strs.Sentence(about)
		} else {
			line += "."
		}
		if len(marks) > 0 {
			line += " It " + strs.And(marks) + "."
		}
		out.WriteString(line + "\n")
	}
	return "Events a shell hook can run on:\n" + strings.TrimRight(out.String(), "\n"), nil
}

func (c commands) event(v *call) (string, error) {
	typed, err := v.One("Name one event, such as pre_tool_call.")
	if err != nil {
		return "", err
	}
	listing, err := c.verbs.List(v.cfg)
	if err != nil {
		return "", said(err)
	}
	at := slices.IndexFunc(listing.GetDescribed(), func(point *hooksv1.Point) bool { return point.GetName() == typed })
	if at < 0 {
		return "", errors.New(server.Said(shellhooks.Unknown(typed)))
	}
	point := listing.GetDescribed()[at]
	var out strings.Builder
	fmt.Fprintf(&out, "%s (%s)", point.GetTitle(), point.GetName())
	if about := point.GetAbout(); about != "" {
		fmt.Fprintf(&out, ": %s", strs.Sentence(about))
	}
	if group := point.GetGroup(); group != "" {
		fmt.Fprintf(&out, "\nGroup: %s.", group)
	}
	switch {
	case !point.GetShell():
		out.WriteString("\nOnly a plugin can answer this event. Shell hooks and hook folders do not run on it, and webhooks can post it.")
	case point.GetTool() && point.GetBlocking():
		out.WriteString("\nIt fires for each tool call. A hook can name the tools it runs for and can block the call.")
	case point.GetTool():
		out.WriteString("\nIt fires for each tool call. A hook can name the tools it runs for.")
	}
	if sites := point.GetSites(); len(sites) > 0 {
		out.WriteString("\nFired by:")
		for _, site := range sites {
			fmt.Fprintf(&out, "\n  %s: %s", site.GetBy(), strs.Sentence(site.GetWhen()))
		}
	} else {
		out.WriteString("\nNothing in this build fires it.")
	}
	if answers := point.GetAnswers(); len(answers) > 0 {
		out.WriteString("\nA hook can answer:")
		for _, answer := range answers {
			fmt.Fprintf(&out, "\n  %s", answer)
		}
	}
	if example := point.GetExample(); example != "" {
		fmt.Fprintf(&out, "\nA hook reads this on standard input:\n%s", example)
	}
	return out.String(), nil
}

func (c commands) add(v *call) (string, error) {
	if err := trust(v, "add a hook"); err != nil {
		return "", err
	}
	event, command, err := pair(v)
	if err != nil {
		return "", err
	}
	request := &hooksv1.AddRequest{Event: event, Command: command, Matcher: v.Value("tools"), FailClosed: v.Has("block"),
		Allow: v.Has("allow")}
	if v.Has("timeout") {
		if request.Timeout, err = seconds(v.Value("timeout")); err != nil {
			return "", err
		}
	}
	return changed(c.verbs.Add(v.cfg, request))
}

func (c commands) edit(v *call) (string, error) {
	if err := trust(v, "change a hook"); err != nil {
		return "", err
	}
	event, command, err := pair(v)
	if err != nil {
		return "", err
	}
	request := &hooksv1.EditRequest{Event: event, Command: command, EventTo: v.Value("event")}
	if v.Has("to") {
		request.Fields, request.To = append(request.Fields, shellconfig.Command), v.Value("to")
	}
	if v.Has("tools") {
		request.Fields = append(request.Fields, shellconfig.Matcher)
		if typed := v.Value("tools"); !resets(typed) {
			request.Matcher = typed
		}
	}
	if v.Has("timeout") {
		request.Fields = append(request.Fields, shellconfig.Timeout)
		if typed := v.Value("timeout"); !resets(typed) {
			if request.Timeout, err = seconds(typed); err != nil {
				return "", err
			}
		}
	}
	if v.Has("block") {
		on, ok := strs.Toggle(v.Value("block"), false)
		if !ok || v.Value("block") == "" {
			return "", v.Wrong("--block takes on or off.")
		}
		request.Fields, request.FailClosed = append(request.Fields, shellconfig.Block), on
	}
	if len(request.Fields) == 0 && request.EventTo == "" {
		return "", v.Wrong("Name at least one change: --to, --tools, --timeout, --block or --event.")
	}
	return changed(c.verbs.Edit(v.cfg, request))
}

func (c commands) remove(v *call) (string, error) {
	event, command, err := pair(v)
	if err != nil {
		return "", err
	}
	return changed(c.verbs.Remove(v.cfg, &hooksv1.RemoveRequest{Event: event, Command: command}))
}

func (c commands) allow(v *call) (string, error) {
	if err := trust(v, "approve a hook"); err != nil {
		return "", err
	}
	event, command, err := pair(v)
	if err != nil {
		return "", err
	}
	return changed(c.verbs.Allow(v.cfg, &hooksv1.AllowRequest{Event: event, Command: command}))
}

func (c commands) revoke(v *call) (string, error) {
	if len(v.Words) == 0 {
		return "", v.Wrong("Name the command of the hook.")
	}
	return changed(c.verbs.Revoke(v.cfg, &hooksv1.RevokeRequest{Event: v.Value("event"), Command: v.Rest(0)}))
}

func (c commands) accept(v *call) (string, error) {
	if err := trust(v, "approve every hook"); err != nil {
		return "", err
	}
	if len(v.Words) > 0 {
		return "", v.Wrong("/hooks accept takes nothing after it.")
	}
	accepted, err := c.verbs.Accept(v.ctx, v.cfg)
	if err != nil {
		return "", said(err)
	}
	return accepted.GetSaid(), nil
}

// ended formats the exit code and duration of a hook run.
func ended(run *hooksv1.Run) string {
	took := strs.Span(run.GetTook().AsDuration())
	switch {
	case run.GetError() != "":
		return "Failed to run. " + strs.Full(strs.Line(run.GetError()))
	case run.GetTimedOut():
		return "Timed out after " + took + "."
	case !run.GetExited():
		return "Stopped after " + took + " with no exit code."
	case run.GetExitCode() != 0:
		return fmt.Sprintf("Exited with code %d after %s.", run.GetExitCode(), took)
	}
	return "Succeeded in " + took + "."
}

// ran formats the outcome, the output streams and the parsed directive of a hook run, each line indented by indent.
func ran(out *strings.Builder, run *hooksv1.Run, indent string) {
	fmt.Fprintf(out, "%s%s\n", indent, ended(run))
	if run.GetTruncated() {
		fmt.Fprintf(out, "%sOutput was cut at 1 MB.\n", indent)
	}
	for _, stream := range []struct{ name, text string }{{"Output", run.GetStdout()}, {"Errors", run.GetStderr()}} {
		if text := strings.TrimSpace(stream.text); text != "" {
			fmt.Fprintf(out, "%s%s: %s\n", indent, stream.name, text)
		}
	}
	if directive := run.GetDirective(); directive != "" {
		fmt.Fprintf(out, "%sicebath read the directive %s.\n", indent, directive)
	} else {
		fmt.Fprintf(out, "%sicebath ignores its output, so it has no effect.\n", indent)
	}
}

func (c commands) test(v *call) (string, error) {
	if err := trust(v, "run a hook"); err != nil {
		return "", err
	}
	if len(v.Words) == 0 {
		return "", v.Wrong("Name the event to test, such as pre_tool_call.")
	}
	request := &hooksv1.TestRequest{Event: v.Words[0], Command: v.Rest(1), Tool: v.Value("tool"), Payload: v.Value("payload")}
	tested, err := c.verbs.Test(v.ctx, v.cfg, request)
	if err != nil {
		return "", said(err)
	}
	runs := tested.GetRuns()
	if len(runs) == 0 {
		return "No hooks run on " + request.GetEvent() + ". Add one with /hooks add " + request.GetEvent() + " <command>.", nil
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Ran %s on a sample %s event:\n", strs.Count(len(runs), "hook"), request.GetEvent())
	for _, each := range runs {
		fmt.Fprintf(&out, "\n  %s", each.GetCommand())
		if tool := each.GetTool(); tool != "" {
			fmt.Fprintf(&out, ", as a call of %s", tool)
		}
		out.WriteString("\n")
		if skipped := each.GetSkipped(); skipped != "" {
			fmt.Fprintf(&out, "    Skipped. %s\n", skipped)
			continue
		}
		ran(&out, each.GetRun(), "    ")
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

func (c commands) check(v *call) (string, error) {
	request := &hooksv1.CheckRequest{}
	switch {
	case len(v.Words) == 1:
		return "", v.Wrong("Name the event and the command of the hook, or nothing to check every hook.")
	case len(v.Words) > 1:
		request.Event, request.Command = v.Words[0], v.Rest(1)
	}
	checked, err := c.verbs.Check(v.ctx, v.cfg, request)
	if err != nil {
		return "", said(err)
	}
	checks := checked.GetChecks()
	if len(checks) == 0 {
		return "No hooks to check.", nil
	}
	var out strings.Builder
	problems := 0
	for _, check := range checks {
		fmt.Fprintf(&out, "\n  %s on %s\n", check.GetCommand(), check.GetEvent())
		problems += int(check.GetProblems())
		if check.GetRunnable() {
			out.WriteString("    The script exists and can run.\n")
		} else {
			out.WriteString("    The script is missing or cannot run. Check its path, or make it executable with chmod +x.\n")
		}
		switch {
		case check.GetAllowed() && !check.GetListed():
			out.WriteString("    Approved by automatic approval or until the server restarts.\n")
		case check.GetAllowed():
			if at := strs.When(check.GetApprovedAt().AsTime()); check.GetApprovedAt() != nil && at != "" {
				fmt.Fprintf(&out, "    Approved %s.\n", at)
			} else {
				out.WriteString("    Approved.\n")
			}
		default:
			fmt.Fprintf(&out, "    Not approved, so it does not run. Approve it with %s.\n", shellhooks.Slash("allow", check.GetEvent(),
				check.GetCommand()))
		}
		switch {
		case check.GetCompared() && check.GetChanged():
			fmt.Fprintf(&out, "    The script changed after approval. Review the change, then approve it again with %s.\n",
				shellhooks.Slash("allow", check.GetEvent(), check.GetCommand()))
		case check.GetCompared():
			out.WriteString("    The script is unchanged since approval.\n")
		}
		run := check.GetRun()
		switch {
		case !check.GetAllowed():
			out.WriteString("    Its output was not checked, as it is not approved.\n")
		case run == nil:
		case run.GetTimedOut():
			fmt.Fprintf(&out, "    Timed out after %s, with a limit of %s.\n", strs.Span(run.GetTook().AsDuration()),
				strs.Span(time.Duration(check.GetTimeout())*time.Second))
		case run.GetError() != "":
			fmt.Fprintf(&out, "    Failed to run. %s\n", strs.Full(strs.Line(run.GetError())))
		case check.GetOutput() == "empty":
			fmt.Fprintf(&out, "    It printed nothing, so it only observes. %s\n", ended(run))
		case check.GetOutput() == "json":
			fmt.Fprintf(&out, "    It printed valid JSON. %s\n", ended(run))
		default:
			fmt.Fprintf(&out, "    Its output is not valid JSON. %s Output: %s\n", ended(run), strings.TrimSpace(run.GetStdout()))
		}
	}
	head := "Checked " + strs.Count(len(checks), "hook") + ". All passed."
	if problems > 0 {
		head = "Checked " + strs.Count(len(checks), "hook") + " and found " + strs.Count(problems, "problem") +
			". Fix them before relying on these hooks."
	}
	return head + "\n" + strings.TrimRight(out.String(), "\n"), nil
}

func (c commands) autoAccept(v *call) (string, error) {
	return toggle(v, shellconfig.AutoAccept, "automatic hook approval", "Automatic hook approval is ")
}

func (c commands) folders(v *call) (string, error) {
	return toggle(v, shellconfig.Folders, "hook folders", "Hook folders are ")
}

// toggle shows, turns on or turns off the boolean setting key, refusing to turn it on for a caller trust refuses.
func toggle(v *call, key, what, says string) (string, error) {
	arg := strings.TrimSpace(strings.Join(v.Words, " "))
	now := v.cfg.GetBool(key)
	if strings.EqualFold(arg, "status") || strings.EqualFold(arg, "show") {
		return says + onOff(now) + ".", nil
	}
	next, ok := strs.Toggle(arg, now)
	if !ok {
		return "", v.Wrong("Say on, off, toggle or status.")
	}
	if next {
		if !surface.IsLocal(v.call.Platform) {
			return "", errors.New("Only an icebath client can turn " + what + " on.")
		}
		if why := tools.GuardOf(v.ctx); why != "" {
			return "", errors.New("Cannot enable " + what + " here. " + strs.Full(why))
		}
	}
	if err := v.cfg.Change(key, next); err != nil {
		return "", fmt.Errorf("Could not update %s: %s", what, strs.Full(err.Error()))
	}
	return says + onOff(next) + ".", nil
}

func (c commands) folder(v *call) (string, error) {
	if len(v.Words) != 2 {
		return "", v.Wrong("Name the hook folder and what to do: allow, revoke, on, off or test.")
	}
	folder, action := v.Words[0], strings.ToLower(v.Words[1])
	switch action {
	case "allow", "approve":
		if err := trust(v, "approve a hook folder"); err != nil {
			return "", err
		}
		return changed(c.verbs.AllowFolder(v.cfg, &hooksv1.FolderRequest{Name: folder}))
	case "revoke":
		return changed(c.verbs.RevokeFolder(v.cfg, &hooksv1.FolderRequest{Name: folder}))
	case "on", "off":
		if action == "on" {
			if err := trust(v, "turn a hook folder on"); err != nil {
				return "", err
			}
		}
		return changed(c.verbs.SwitchFolder(v.cfg, &hooksv1.SwitchFolderRequest{Name: folder, On: action == "on"}))
	case "test":
		if err := trust(v, "run a hook folder"); err != nil {
			return "", err
		}
		tested, err := c.verbs.TestFolder(v.ctx, v.cfg, &hooksv1.TestFolderRequest{Name: folder, Event: v.Value("event")})
		if err != nil {
			return "", said(err)
		}
		var out strings.Builder
		fmt.Fprintf(&out, "Ran hook folder %s on a sample event:\n", folder)
		for _, each := range tested.GetRuns() {
			ran(&out, each.GetRun(), "  ")
		}
		return strings.TrimRight(out.String(), "\n"), nil
	}
	return "", v.Wrong("/hooks folder takes allow, revoke, on, off or test, not " + strs.Typed(v.Words[1]) + ".")
}

func (c commands) webhook(v *call) (string, error) {
	if len(v.Words) == 0 {
		return "", v.Wrong("Say add, set, remove or test.")
	}
	switch strings.ToLower(v.Words[0]) {
	case "add":
		return c.webhookAdd(v, 1)
	case "set":
		return c.webhookSet(v, 1)
	case "remove", "rm":
		if len(v.Words) != 2 {
			return "", v.Wrong("Name one webhook by its key, name or address.")
		}
		return changed(c.verbs.RemoveWebhook(v.cfg, &hooksv1.RemoveWebhookRequest{Key: v.Words[1]}))
	case "test":
		if err := trust(v, "post to a webhook"); err != nil {
			return "", err
		}
		if len(v.Words) != 2 {
			return "", v.Wrong("Name one webhook by its key, name or address.")
		}
		tried, err := c.verbs.TestWebhook(v.ctx, v.cfg, &hooksv1.TestWebhookRequest{Key: v.Words[1], Event: v.Value("event")})
		if err != nil {
			return "", said(err)
		}
		return tried.GetSaid(), nil
	}
	return "", v.Wrong("/hooks webhook takes add, set, remove or test, not " + strs.Typed(v.Words[0]) + ".")
}

func (c commands) addWebhook(v *call) (string, error) {
	return c.webhookAdd(v, 0)
}

// webhookAdd adds the webhook whose address is the word of v at at, followed by its events.
func (c commands) webhookAdd(v *call, at int) (string, error) {
	if err := trust(v, "add a webhook"); err != nil {
		return "", err
	}
	if len(v.Words) < at+2 {
		return "", v.Wrong("Name the address and at least one event, such as /hooks webhook add https://example.com/hooks post_tool_call.")
	}
	request := &hooksv1.AddWebhookRequest{Url: v.Words[at], Events: events(v.Words[at+1:]), Name: v.Value("name"),
		Matcher: v.Value("tools"), SecretEnv: v.Value("secret-variable")}
	if v.Has("timeout") {
		var err error
		if request.Timeout, err = seconds(v.Value("timeout")); err != nil {
			return "", err
		}
	}
	return changed(c.verbs.AddWebhook(v.cfg, request))
}

// events splits words at spaces and commas into event names.
func events(words []string) []string {
	var out []string
	for _, word := range words {
		for event := range strings.SplitSeq(word, ",") {
			if event = strings.TrimSpace(event); event != "" {
				out = append(out, event)
			}
		}
	}
	return out
}

// webhookSettings maps the words /hooks webhook set takes to webhook fields.
var webhookSettings = map[string]string{"address": shellconfig.URL, "url": shellconfig.URL, "events": shellconfig.Posted,
	"name": shellconfig.Name, "tools": shellconfig.Matcher, "timeout": shellconfig.Timeout, "secret": shellconfig.Secret,
	"secret-variable": shellconfig.SecretEnv}

// webhookSet changes one setting of the webhook named by the word of v at at, to the words after the setting.
func (c commands) webhookSet(v *call, at int) (string, error) {
	if err := trust(v, "change a webhook"); err != nil {
		return "", err
	}
	if len(v.Words) < at+2 {
		return "", v.Wrong("Name the webhook, the setting and its value, such as /hooks webhook set team events post_tool_call.")
	}
	field, ok := webhookSettings[strings.ToLower(v.Words[at+1])]
	if !ok {
		return "", v.Wrong("A webhook has no setting " + strs.Typed(v.Words[at+1]) + ". Settings: address, events, name, tools, timeout, " +
			"secret and secret-variable.")
	}
	typed := v.Rest(at + 2)
	request := &hooksv1.EditWebhookRequest{Key: v.Words[at], Fields: []string{field}}
	if !resets(typed) {
		switch field {
		case shellconfig.URL:
			request.Url = typed
		case shellconfig.Posted:
			request.Events = events(v.Words[at+2:])
		case shellconfig.Name:
			request.Name = typed
		case shellconfig.Matcher:
			request.Matcher = typed
		case shellconfig.Timeout:
			var err error
			if request.Timeout, err = seconds(typed); err != nil {
				return "", err
			}
		case shellconfig.Secret:
			request.Secret = typed
		case shellconfig.SecretEnv:
			request.SecretEnv = typed
		}
	}
	return changed(c.verbs.EditWebhook(v.cfg, request))
}

// values completes the words of /hooks: verbs, then the values a verb takes.
func (c commands) values(_ context.Context, ask slash.Ask) []slash.Value {
	if len(ask.Words) == 0 {
		var out []slash.Value
		for _, about := range [][2]string{
			{"status", "Count hooks and what waits for approval"},
			{"list", "List hooks, hook folders and webhooks"},
			{"events", "List the events hooks can run on"},
			{"event", "Show what an event sends"},
			{"add", "Add a hook to an event"},
			{"edit", "Change a hook or move it to another event"},
			{"remove", "Remove a hook"},
			{"allow", "Approve a hook"},
			{"revoke", "Take back the approval of a hook"},
			{"accept", "Approve everything waiting for approval"},
			{"test", "Run the hooks of an event on a sample"},
			{"check", "Check hooks run and answer JSON"},
			{"auto-accept", "Turn automatic hook approval on or off"},
			{"folders", "Turn HOOK.yaml hook folders on or off"},
			{"folder", "Approve, turn on or off, or test a hook folder"},
			{"webhook", "Add, change, remove or test a webhook"},
			{"help", "Show every verb"},
		} {
			out = append(out, slash.Value{Text: about[0], About: about[1]})
		}
		return out
	}
	verb := strings.ToLower(ask.Words[0])
	switch {
	case len(ask.Words) == 1 && (verb == "auto-accept" || verb == "auto_accept" || verb == "folders"):
		return []slash.Value{
			{Text: "on", About: "Turn the setting on"},
			{Text: "off", About: "Turn the setting off"},
			{Text: "toggle", About: "Switch the setting"},
			{Text: "status", About: "Show the setting"},
		}
	case len(ask.Words) == 1 && slices.Contains([]string{"event", "add", "edit", "remove", "allow", "test", "check"}, verb):
		var out []slash.Value
		for _, event := range shellhooks.Events() {
			out = append(out, slash.Value{Text: event, About: shellconfig.PointOf(event).Title})
		}
		return out
	case len(ask.Words) == 2 && slices.Contains([]string{"edit", "remove", "allow", "test", "check"}, verb) && c.verbs != nil &&
		ask.Config != nil:
		listing, err := c.verbs.List(ask.Config)
		if err != nil {
			return nil
		}
		var out []slash.Value
		for _, hook := range listing.GetHooks() {
			if hook.GetEvent() == ask.Words[1] {
				out = append(out, slash.Value{Text: strs.Quote(hook.GetCommand()), About: hook.GetState()})
			}
		}
		return out
	case len(ask.Words) == 1 && verb == "folder" && c.verbs != nil && ask.Config != nil:
		listing, err := c.verbs.List(ask.Config)
		if err != nil {
			return nil
		}
		var out []slash.Value
		for _, folder := range listing.GetFolders() {
			out = append(out, slash.Value{Text: folder.GetName(), About: folder.GetState()})
		}
		return out
	case len(ask.Words) == 2 && verb == "folder":
		return []slash.Value{
			{Text: "allow", About: "Approve the hook folder"},
			{Text: "revoke", About: "Take back its approval"},
			{Text: "on", About: "Turn it on"},
			{Text: "off", About: "Turn it off"},
			{Text: "test", About: "Run it on a sample event"},
		}
	case len(ask.Words) == 1 && (verb == "webhook" || verb == "webhooks"):
		return []slash.Value{
			{Text: "add", About: "Add a webhook"},
			{Text: "set", About: "Change a setting of a webhook"},
			{Text: "remove", About: "Remove a webhook"},
			{Text: "test", About: "Send a sample event to a webhook"},
		}
	case len(ask.Words) == 2 && (verb == "webhook" || verb == "webhooks") && strings.ToLower(ask.Words[1]) != "add" && c.verbs != nil &&
		ask.Config != nil:
		listing, err := c.verbs.List(ask.Config)
		if err != nil {
			return nil
		}
		var out []slash.Value
		for _, webhook := range listing.GetWebhooks() {
			out = append(out, slash.Value{Text: webhook.GetKey(), About: webhook.GetLabel()})
		}
		return out
	case len(ask.Words) == 3 && (verb == "webhook" || verb == "webhooks") && strings.ToLower(ask.Words[1]) == "set":
		var out []slash.Value
		for _, setting := range []string{"address", "events", "name", "tools", "timeout", "secret", "secret-variable"} {
			out = append(out, slash.Value{Text: setting, About: shellconfig.WebhookTitle(webhookSettings[setting])})
		}
		return out
	}
	return nil
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
