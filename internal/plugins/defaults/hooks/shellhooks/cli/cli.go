package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	shellhooks "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	hooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1/hooksv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct{}

func Register(registry *cli.Registry) {
	registry.Register(commands{})
}

const long = "Hooks are custom commands that run on agent events, such as before tool calls. icebath prompts once before running a new " +
	"hook and stores approvals in " + shellhooks.AllowlistFile + " in the profile folder. Hooks added with icebath hooks add require approval " +
	"before running.\n\n" +
	"Each hook receives the event JSON on standard input. Tool matchers filter tool names for pre- and post-tool events. The default timeout " +
	"is 60 seconds (max 5 minutes). Fail-closed hooks block the tool call on failure or timeout.\n\n" +
	"Hooks respond with a JSON object on standard output. Before a tool call, a hook can block with {\"action\": \"block\", \"message\": ...}, " +
	"modify arguments with {\"action\": \"modify\", \"args\": {...}}, or approve with {\"action\": \"approve\", \"message\": ..., " +
	"\"rule_key\": ...}. Exit code 2 also blocks the call. On verification events, return {\"action\": \"continue\", \"message\": ...}. Other " +
	"events accept {\"context\": ...}.\n\n" +
	"Webhooks send event payloads to HTTP URLs, signed with an HMAC secret if configured.\n\n" +
	"In non-interactive environments such as CI, pass --accept-hooks, set ICEBATH_ACCEPT_HOOKS=1, or set " + shellconfig.AutoAccept +
	": true to auto-approve hooks."

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := hooksv1connect.NewHooksServiceClient(conn)
	root := &cobra.Command{
		Use:     "hooks",
		GroupID: cli.GroupAbilities,
		Short:   "Add, test and check your hooks and webhooks",
		Long:    long,
		Args:    cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			if len(args) > 0 {
				fmt.Fprintf(out, "icebath hooks has no subcommand %q.\n", args[0])
			}
			usage(out, cmd)
			fmt.Fprintln(out, "\nRun icebath hooks --help for hook usage details.")
			return nil
		},
	}
	list := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List hooks, webhooks and their status",
		Long:    "List all configured hooks by event (with tool matchers, timeouts, and approval status) followed by webhooks.",
		Args:    cobra.NoArgs,
		RunE:    func(cmd *cobra.Command, _ []string) error { return listed(cmd, service) },
	}
	var tool, file string
	test := &cobra.Command{
		Use:     "test <event>",
		Short:   "Test hooks with a sample event",
		Long:    "Run every hook for an event once using a sample payload and print the results.",
		Example: "  icebath hooks test pre_tool_call --for-tool terminal\n  icebath hooks test pre_llm_call --payload-file event.json",
		Args:    cobra.ExactArgs(1),
		RunE:    func(cmd *cobra.Command, args []string) error { return tested(cmd, service, args[0], tool, file) },
	}
	test.Flags().StringVar(&tool, "for-tool", "", "Filter tool-event hooks matching this tool name")
	test.Flags().StringVar(&file, "payload-file", "", "JSON file whose fields override the sample event")
	revoke := &cobra.Command{
		Use:     "revoke <command>",
		Short:   "Revoke approval for a hook command",
		Long:    "Remove approval for a hook command so icebath prompts again before running it. Keeps the hook in settings.",
		Example: "  icebath hooks revoke ~/.config/icebath/hooks/lint.sh",
		Args:    cobra.ExactArgs(1),
		RunE:    func(cmd *cobra.Command, args []string) error { return revoked(cmd, service, args[0]) },
	}
	doctor := &cobra.Command{
		Use:   "doctor",
		Short: "Check every hook for problems",
		Long:  "Verify that each hook script is executable, approved, unchanged since approval, and returns valid JSON.",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return checked(cmd, service) },
	}
	root.AddCommand(list, add(service), edit(service), remove(service), allow(service), revoke, test, doctor, webhooks(service))
	return []*cobra.Command{root}
}

// usage prints the command usage and subcommand list.
func usage(out io.Writer, cmd *cobra.Command) {
	fmt.Fprintf(out, "Usage: %s [command]\n", cmd.CommandPath())
	fmt.Fprintln(out, "\nCommands:")
	width := 0
	for _, sub := range cmd.Commands() {
		width = max(width, cli.Width(sub.Name()))
	}
	for _, sub := range cmd.Commands() {
		if sub.IsAvailableCommand() {
			fmt.Fprintf(out, "  %s  %s\n", cli.Pad(sub.Name(), width), sub.Short)
		}
	}
}

// failed prints Connect error messages and exits with code 1.
func failed(cmd *cobra.Command, err error) error {
	if failure, ok := errors.AsType[*connect.Error](err); ok {
		fmt.Fprintf(cmd.OutOrStdout(), "✗ %s\n", failure.Message())
		return cli.Exit(1)
	}
	return err
}

// eventList formats event names in display order.
func eventList(listing *hooksv1.ListResponse) string {
	names := slices.Clone(listing.GetEvents())
	slices.SortStableFunc(names, func(a, b string) int { return shellconfig.Place(a) - shellconfig.Place(b) })
	return strings.Join(names, ", ")
}

func add(service hooksv1connect.HooksServiceClient) *cobra.Command {
	var tools string
	var limit int
	var block bool
	command := &cobra.Command{
		Use:   "add <event> <command>",
		Short: "Add and approve a hook",
		Long: "Add a hook command for an event and prompt to approve it. Hooks only run after approval and execute with your user " +
			"permissions.",
		Example: "  icebath hooks add pre_tool_call ~/hooks/check.sh --tools terminal\n  icebath hooks add session_start \"notify-send 'Session started'\"",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			response, err := service.Add(cmd.Context(), &hooksv1.AddRequest{Event: args[0], Command: args[1],
				Matcher: tools, Timeout: int32(limit), FailClosed: block})
			if err != nil {
				return failed(cmd, err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "✓ %s\n", response.GetSaid())
			if response.GetHooks().GetAcceptAll() {
				return nil
			}
			return consent(cmd, service, args[0], strings.TrimSpace(args[1]))
		},
	}
	command.Flags().StringVar(&tools, "tools", "", "Tool name pattern to match, such as terminal|write_file")
	command.Flags().IntVar(&limit, "time-limit", 0, "Timeout in seconds (default 60)")
	command.Flags().BoolVar(&block, "block-when-fails", false, "Block the tool call if the hook fails or times out")
	return command
}

// consent prompts interactively to approve a hook, or prints instructions to approve it later.
func consent(cmd *cobra.Command, service hooksv1connect.HooksServiceClient, event, command string) error {
	c := cli.NewConsole(cmd)
	if !c.Interactive() {
		fmt.Fprintln(c.Out(), "Run /hooks to approve it before it can execute.")
		return nil
	}
	fmt.Fprintf(c.Out(), "\n%s runs with your user permissions whenever its event fires. Approve only trusted commands.\n", command)
	if !c.Confirm("Allow "+command+" to run on "+event+"?", false) {
		fmt.Fprintln(c.Out(), "Saved in settings; it will not run until approved.")
		return nil
	}
	response, err := service.Allow(cmd.Context(), &hooksv1.AllowRequest{Event: event, Command: command})
	if err != nil {
		return failed(cmd, err)
	}
	fmt.Fprintf(c.Out(), "✓ %s\n", response.GetSaid())
	return nil
}

func edit(service hooksv1connect.HooksServiceClient) *cobra.Command {
	var to, tools string
	var limit int
	var block bool
	command := &cobra.Command{
		Use:   "edit <event> <command>",
		Short: "Edit hook commands, tool filters, timeouts and blocking behavior",
		Long: "Update fields on an existing hook. An empty --tools pattern matches all tools, and --time-limit 0 resets to 60 seconds. " +
			"Approved hooks remain approved when edited.",
		Example: "  icebath hooks edit pre_tool_call ~/hooks/check.sh --tools 'terminal|write_file' --time-limit 30",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			request := &hooksv1.EditRequest{Event: args[0], Command: args[1], To: to, Matcher: tools,
				Timeout: int32(limit), FailClosed: block}
			for flag, field := range map[string]string{"command": shellconfig.Command, "tools": shellconfig.Matcher, "time-limit": shellconfig.Timeout,
				"block-when-fails": shellconfig.Block} {
				if cmd.Flags().Changed(flag) {
					request.Fields = append(request.Fields, field)
				}
			}
			if len(request.Fields) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "Specify at least one change: --command, --tools, --time-limit, or --block-when-fails.")
				return cli.Exit(1)
			}
			slices.Sort(request.Fields)
			response, err := service.Edit(cmd.Context(), request)
			if err != nil {
				return failed(cmd, err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "✓ %s\n", response.GetSaid())
			return nil
		},
	}
	command.Flags().StringVar(&to, "command", "", "Replacement command")
	command.Flags().StringVar(&tools, "tools", "", "Tool name pattern to match (empty matches all tools)")
	command.Flags().IntVar(&limit, "time-limit", 0, "Timeout in seconds (0 resets to 60)")
	command.Flags().BoolVar(&block, "block-when-fails", false, "Block the tool call if the hook fails or times out")
	return command
}

func remove(service hooksv1connect.HooksServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:     "remove <event> <command>",
		Aliases: []string{"rm"},
		Short:   "Remove a hook",
		Long:    "Remove a hook and its approval from settings. The script file remains on disk.",
		Example: "  icebath hooks remove pre_tool_call ~/hooks/check.sh",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			response, err := service.Remove(cmd.Context(), &hooksv1.RemoveRequest{Event: args[0], Command: args[1]})
			if err != nil {
				return failed(cmd, err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "✓ %s\n", response.GetSaid())
			return nil
		},
	}
}

func allow(service hooksv1connect.HooksServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:     "allow <event> <command>",
		Short:   "Allow a hook to run",
		Long:    "Prompt interactively to approve a hook to run with your user permissions.",
		Example: "  icebath hooks allow pre_tool_call ~/hooks/check.sh",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			if !c.Interactive() {
				fmt.Fprintln(c.Out(), "✗ Approving a hook requires an interactive terminal (or use /hooks).")
				return cli.Exit(1)
			}
			return consent(cmd, service, args[0], strings.TrimSpace(args[1]))
		},
	}
}

// findWebhook looks up a webhook by key, name, or URL.
func findWebhook(cmd *cobra.Command, service hooksv1connect.HooksServiceClient, text string) (*hooksv1.Webhook, error) {
	listing, err := service.List(cmd.Context(), &hooksv1.ListRequest{})
	if err != nil {
		return nil, err
	}
	for _, webhook := range listing.GetWebhooks() {
		if webhook.GetKey() == text || webhook.GetName() == text || webhook.GetUrl() == text {
			return webhook, nil
		}
	}
	fmt.Fprintf(cmd.OutOrStdout(), "✗ No webhook matches %s. Run /hooks to list webhooks.\n", text)
	return nil, cli.Exit(1)
}

// webhookFields maps CLI field names to webhook config keys, built on first use.
var webhookFields = sync.OnceValue(func() map[string]string {
	return map[string]string{"address": shellconfig.URL, "events": shellconfig.Posted, "name": shellconfig.Name, "tools": shellconfig.Matcher,
		"time-limit": shellconfig.Timeout, "secret": shellconfig.Secret, "secret-variable": shellconfig.SecretEnv}
})

func webhooks(service hooksv1connect.HooksServiceClient) *cobra.Command {
	root := &cobra.Command{
		Use:   "webhooks",
		Short: "Add, change, test and remove webhooks",
		Long:  "Webhooks post events to HTTP URLs. Reference a webhook by name or URL.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			usage(cmd.OutOrStdout(), cmd)
			return nil
		},
	}
	var events []string
	added := &cobra.Command{
		Use:     "add <address>",
		Short:   "Add a webhook",
		Long:    "Add a webhook posting the events given by --event to the target URL.",
		Example: "  icebath hooks webhooks add https://example.com/hooks --event post_tool_call --event session_end",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			response, err := service.AddWebhook(cmd.Context(), &hooksv1.AddWebhookRequest{Url: args[0], Events: events})
			if err != nil {
				return failed(cmd, err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "✓ %s\n", response.GetSaid())
			return nil
		},
	}
	added.Flags().StringArrayVar(&events, "event", nil, "Event name to post, such as post_tool_call")
	set := &cobra.Command{
		Use:   "set <webhook> <field> <value>",
		Short: "Edit webhook settings",
		Long: "Update a webhook field: address, events (comma-separated), name, tools (pattern), time-limit (seconds), " +
			"secret, or secret-variable. Pass an empty value to reset.",
		Example: "  icebath hooks webhooks set https://example.com/hooks events post_tool_call,session_end\n" +
			"  icebath hooks webhooks set Build secret-variable WEBHOOK_SECRET",
		Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			field, ok := webhookFields()[args[1]]
			if !ok {
				fmt.Fprintf(cmd.OutOrStdout(), "✗ Unknown field %s. Valid fields: address, events, name, tools, time-limit, secret, secret-variable.\n", args[1])
				return cli.Exit(1)
			}
			webhook, err := findWebhook(cmd, service, args[0])
			if err != nil {
				return err
			}
			value, err := yamlValue(field, args[2])
			if err != nil {
				return err
			}
			response, err := service.EditWebhook(cmd.Context(), &hooksv1.EditWebhookRequest{Key: webhook.GetKey(),
				Field: field, Value: value})
			if err != nil {
				return failed(cmd, err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "✓ %s\n", response.GetSaid())
			return nil
		},
	}
	removed := &cobra.Command{
		Use:     "remove <webhook>",
		Aliases: []string{"rm"},
		Short:   "Remove a webhook",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			webhook, err := findWebhook(cmd, service, args[0])
			if err != nil {
				return err
			}
			response, err := service.RemoveWebhook(cmd.Context(), &hooksv1.RemoveWebhookRequest{Key: webhook.GetKey()})
			if err != nil {
				return failed(cmd, err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "✓ %s\n", response.GetSaid())
			return nil
		},
	}
	test := &cobra.Command{
		Use:   "test <webhook>",
		Short: "Post a sample event to a webhook",
		Long:  "Send a signed sample of the webhook's first event to its URL and print the response.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			webhook, err := findWebhook(cmd, service, args[0])
			if err != nil {
				return err
			}
			response, err := service.TestWebhook(cmd.Context(), &hooksv1.TestWebhookRequest{Key: webhook.GetKey()})
			if err != nil {
				return failed(cmd, err)
			}
			if !response.GetOk() {
				fmt.Fprintf(cmd.OutOrStdout(), "✗ %s\n", response.GetSaid())
				return cli.Exit(1)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "✓ %s\n", response.GetSaid())
			return nil
		},
	}
	root.AddCommand(added, set, removed, test)
	return root
}

// yamlValue converts a CLI flag string into a YAML-encoded value.
func yamlValue(field, typed string) (string, error) {
	typed = strings.TrimSpace(typed)
	switch {
	case typed == "":
		return "null", nil
	case field == shellconfig.Posted:
		var events []string
		for _, event := range strings.Split(typed, ",") {
			if event = strings.TrimSpace(event); event != "" {
				events = append(events, event)
			}
		}
		data, err := json.Marshal(events)
		return string(data), err
	case field == shellconfig.Timeout:
		if _, err := strconv.Atoi(typed); err != nil {
			return "", errors.New("Timeout must be a whole number of seconds, such as 10.")
		}
		return typed, nil
	}
	return strconv.Quote(typed), nil
}

// facts formats matcher, timeout, and status text for CLI output.
func facts(matcher string, timeout int32, standing string) string {
	parts := []string{}
	if matcher != "" {
		parts = append(parts, "Runs for "+shellhooks.ToolWords(matcher)+".")
	}
	parts = append(parts, "Timeout: "+strs.Span(time.Duration(timeout)*time.Second)+".")
	if standing != "" {
		parts = append(parts, standing)
	}
	return strings.Join(parts, " ")
}

// drifted formats a warning when a hook script changed after approval.
func drifted(was, now time.Time) string {
	said := "The script changed after approval."
	if then, since := strs.When(was), strs.When(now); then != "" && since != "" {
		said += " Previous mtime: " + then + "; current: " + since + "."
	}
	return said
}

// listed prints configured hooks, hook folders, and webhooks.
func listed(cmd *cobra.Command, service hooksv1connect.HooksServiceClient) error {
	response, err := service.List(cmd.Context(), &hooksv1.ListRequest{})
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	hooks, webhooks := response.GetHooks(), response.GetWebhooks()
	if ignored := response.GetIgnored(); len(ignored) > 0 {
		fmt.Fprintf(out, "⚠ Ignoring hooks under unknown event(s) %s. Valid events: %s.\n\n", strings.Join(ignored, ", "),
			eventList(response))
	}
	if len(hooks) == 0 {
		fmt.Fprintln(out, "No hooks configured.")
		fmt.Fprintln(out, "Available events: "+eventList(response)+".")
	} else {
		byEvent := map[string][]*hooksv1.Hook{}
		var events []string
		for _, hook := range hooks {
			if _, seen := byEvent[hook.GetEvent()]; !seen {
				events = append(events, hook.GetEvent())
			}
			byEvent[hook.GetEvent()] = append(byEvent[hook.GetEvent()], hook)
		}
		slices.SortStableFunc(events, func(a, b string) int { return shellconfig.Place(a) - shellconfig.Place(b) })
		fmt.Fprintf(out, "%s:\n\n", strs.Count(len(hooks), "hook"))
		for _, event := range events {
			fmt.Fprintf(out, "  %s (%s)\n", shellconfig.PointOf(event).Title, event)
			for _, hook := range byEvent[event] {
				standing := hook.GetState() + "."
				switch {
				case hook.GetUnasked():
					standing = "Approved automatically via Automatic approval."
				case hook.GetAllowed() && hook.GetApprovedAt() != nil && !hook.GetChanged():
					standing = "Approved " + strs.On(hook.GetApprovedAt().AsTime()) + "."
				case !hook.GetAllowed():
					standing = "Not approved; run /hooks to approve."
				}
				if hook.GetFailClosed() {
					standing += " Blocks tool call on failure."
				}
				fmt.Fprintf(out, "    %s\n      %s\n", hook.GetCommand(), facts(hook.GetMatcher(), hook.GetTimeout(), standing))
				if hook.GetChanged() {
					fmt.Fprintf(out, "      ⚠ %s It still runs. Review the change, then re-approve in /hooks.\n",
						drifted(hook.GetChangedWas().AsTime(), hook.GetChangedNow().AsTime()))
				}
				if last := hook.GetLast(); last != nil && last.GetFailure() != "" && last.GetFailures() > 0 {
					fmt.Fprintf(out, "      ⚠ Last %s failed: %s\n", strs.Count(int(last.GetFailures()), "run"), strs.Full(last.GetFailure()))
				}
				if hook.GetUnfired() {
					fmt.Fprintln(out, "      ⚠ Nothing in this build fires this event, so this hook will not run.")
				}
			}
			fmt.Fprintln(out)
		}
	}
	if folders := response.GetFolders(); len(folders) > 0 {
		fmt.Fprintf(out, "\n%s:\n\n", strs.Count(len(folders), "hook folder"))
		for _, folder := range folders {
			fmt.Fprintf(out, "  %s\n      %s\n", folder.GetTitle(), folder.GetPath())
			if problem := folder.GetProblem(); problem != "" {
				fmt.Fprintf(out, "      ⚠ %s\n", strs.Full(problem))
				continue
			}
			fmt.Fprintf(out, "      Events: %s. Command: %s. %s.\n", strings.Join(folder.GetEvents(), ", "), folder.GetCommand(), folder.GetState())
			if last := folder.GetLast(); last != nil && last.GetFailure() != "" && last.GetFailures() > 0 {
				fmt.Fprintf(out, "      ⚠ Last %s failed: %s\n", strs.Count(int(last.GetFailures()), "run"), strs.Full(last.GetFailure()))
			}
			if unfired := folder.GetUnfired(); len(unfired) > 0 {
				fmt.Fprintf(out, "      ⚠ Will not run on %s (not fired by this build).\n", strs.And(unfired))
			}
		}
	}
	if len(webhooks) == 0 {
		fmt.Fprintln(out, "\nNo webhooks configured.")
		return nil
	}
	fmt.Fprintf(out, "\n%s:\n\n", strs.Count(len(webhooks), "webhook"))
	for _, target := range webhooks {
		fmt.Fprintf(out, "  %s\n", target.GetLabel())
		if target.GetName() != "" {
			fmt.Fprintf(out, "      Address: %s\n", target.GetUrl())
		}
		state := target.GetState() + "."
		if why := target.GetUnsigned(); why != "" {
			state = "Not signed because " + why + "."
		}
		fmt.Fprintf(out, "      Events: %s. %s\n", strings.Join(target.GetEvents(), ", "), facts(target.GetMatcher(), target.GetTimeout(), state))
		if unfired := target.GetUnfired(); len(unfired) > 0 {
			fmt.Fprintf(out, "      ⚠ Will not post %s (not fired by this build).\n", strs.And(unfired))
		}
	}
	return nil
}

// tested runs hooks for an event against a sample payload and prints results.
func tested(cmd *cobra.Command, service hooksv1connect.HooksServiceClient, event, tool, file string) error {
	out := cmd.OutOrStdout()
	listing, err := service.List(cmd.Context(), &hooksv1.ListRequest{})
	if err != nil {
		return err
	}
	if !slices.Contains(listing.GetPoints(), event) {
		fmt.Fprintf(out, "✗ Unknown event %q.\n", event)
		fmt.Fprintf(out, "Valid events: %s.\n", strings.Join(listing.GetPoints(), ", "))
		return nil
	}
	payload := ""
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			fmt.Fprintf(out, "✗ Failed to read sample payload file: %s.\n", err)
			return nil
		}
		data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
		if !utf8.Valid(data) {
			fmt.Fprintf(out, "✗ Sample payload file %s is not valid UTF-8 text.\n", file)
			return nil
		}
		var custom any
		if err := json.Unmarshal(data, &custom); err != nil {
			fmt.Fprintf(out, "✗ Sample payload file %s is not valid JSON: %s.\n", file, err)
			return nil
		}
		if object, ok := custom.(map[string]any); ok {
			encoded, err := json.Marshal(object)
			if err != nil {
				return err
			}
			payload = string(encoded)
		} else {
			fmt.Fprintf(out, "⚠ %s does not contain a JSON object; using the default sample event.\n", file)
		}
	}
	response, err := service.Test(cmd.Context(), &hooksv1.TestRequest{Event: event, Tool: tool, Payload: payload})
	if err != nil {
		return err
	}
	runs := response.GetRuns()
	if len(runs) == 0 {
		if tool != "" {
			fmt.Fprintf(out, "No hooks run on %s for tool %s.\n", event, tool)
		} else {
			fmt.Fprintf(out, "No hooks run on %s.\n", event)
		}
		return nil
	}
	fmt.Fprintf(out, "Running %s on a sample %s event:\n\n", strs.Count(len(runs), "hook"), event)
	for _, tested := range runs {
		fmt.Fprintf(out, "  %s\n", tested.GetCommand())
		printRun(out, tested.GetRun())
		fmt.Fprintln(out)
	}
	return nil
}

// ended formats the exit code and duration of a hook run.
func ended(run *hooksv1.Run) string {
	if !run.GetExited() {
		return "Stopped after " + strs.Span(run.GetTook().AsDuration()) + " with no exit code."
	}
	return fmt.Sprintf("Exited with code %d after %s.", run.GetExitCode(), strs.Span(run.GetTook().AsDuration()))
}

// printRun prints a hook run's outcome, output streams, and parsed directive.
func printRun(out io.Writer, run *hooksv1.Run) {
	switch {
	case run.GetError() != "":
		fmt.Fprintf(out, "      ✗ %s\n", strs.Sentence(run.GetError()))
	case run.GetTimedOut():
		fmt.Fprintf(out, "      ✗ Timed out after %s.\n", strs.Span(run.GetTook().AsDuration()))
	default:
		fmt.Fprintf(out, "      %s\n", ended(run))
		if run.GetTruncated() {
			fmt.Fprintln(out, "      Output was cut at 1 MB.")
		}
		for _, stream := range []struct{ name, text string }{{"Output", run.GetStdout()}, {"Errors", run.GetStderr()}} {
			if text := strings.TrimSpace(stream.text); text != "" {
				fmt.Fprintf(out, "      %s: %s\n", stream.name, text)
			}
		}
	}
	if run.GetDirective() != "" {
		fmt.Fprintf(out, "      icebath parsed directive: %s\n", run.GetDirective())
	} else {
		fmt.Fprintln(out, "      icebath ignored its output (no directive).")
	}
}

// revoked removes approval for a hook command.
func revoked(cmd *cobra.Command, service hooksv1connect.HooksServiceClient, command string) error {
	response, err := service.Revoke(cmd.Context(), &hooksv1.RevokeRequest{Command: command})
	if err != nil {
		return failed(cmd, err)
	}
	out := cmd.OutOrStdout()
	if response.GetRemoved() == 0 {
		fmt.Fprintln(out, response.GetSaid())
		return nil
	}
	fmt.Fprintf(out, "✓ %s\n", response.GetSaid())
	fmt.Fprintln(out, "Running icebath processes stop executing it on the next event. Note that Automatic approval, --accept-hooks, or "+
		"ICEBATH_ACCEPT_HOOKS=1 still permits it.")
	return nil
}

// checked runs hook diagnostics and summarizes problems.
func checked(cmd *cobra.Command, service hooksv1connect.HooksServiceClient) error {
	response, err := service.Check(cmd.Context(), &hooksv1.CheckRequest{})
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	checks := response.GetChecks()
	if len(checks) == 0 {
		fmt.Fprintln(out, "No hooks to check.")
		return nil
	}
	fmt.Fprintf(out, "Checking %s...\n\n", strs.Count(len(checks), "hook"))
	problems := 0
	for _, check := range checks {
		fmt.Fprintf(out, "  %s, on %s\n", check.GetCommand(), check.GetEvent())
		doctorOne(out, check)
		problems += int(check.GetProblems())
		fmt.Fprintln(out)
	}
	if problems > 0 {
		fmt.Fprintf(out, "✗ Found %s. Fix them before relying on these hooks.\n", strs.Count(problems, "problem"))
	} else {
		fmt.Fprintln(out, "✓ All hooks passed.")
	}
	return nil
}

// doctorOne prints diagnostic details for a single hook.
func doctorOne(out io.Writer, check *hooksv1.Checked) {
	if check.GetRunnable() {
		fmt.Fprintln(out, "      ✓ Script exists and is executable.")
	} else {
		fmt.Fprintln(out, "      ✗ Script is missing or not executable. Check the path or run chmod +x.")
	}
	switch {
	case check.GetAllowed() && !check.GetListed():
		fmt.Fprintln(out, "      ✓ Approved automatically via Automatic approval or launch flags.")
	case check.GetAllowed():
		fmt.Fprintf(out, "      ✓ %s.\n", strs.Line("Approved "+strs.On(check.GetApprovedAt().AsTime())))
	default:
		fmt.Fprintln(out, "      ✗ Not approved; it will not run. Approve it in /hooks.")
	}
	switch {
	case check.GetCompared() && check.GetChanged():
		fmt.Fprintf(out, "      ⚠ %s Review the change, then re-approve in /hooks.\n", drifted(check.GetChangedWas().AsTime(),
			check.GetChangedNow().AsTime()))
	case check.GetCompared():
		fmt.Fprintln(out, "      ✓ Script unchanged since approval.")
	}
	if !check.GetAllowed() {
		fmt.Fprintln(out, "      Output not checked because the hook is not approved.")
		return
	}
	run := check.GetRun()
	if run == nil {
		return
	}
	switch {
	case run.GetTimedOut():
		fmt.Fprintf(out, "      ✗ Timed out after %s (limit %s).\n", strs.Span(run.GetTook().AsDuration()),
			strs.Span(time.Duration(check.GetTimeout())*time.Second))
	case run.GetError() != "":
		fmt.Fprintf(out, "      ✗ Failed to run. %s\n", strs.Sentence(run.GetError()))
	case check.GetOutput() == "empty":
		fmt.Fprintf(out, "      ✓ Produced no output (observe-only). %s\n", ended(run))
	case check.GetOutput() == "json":
		fmt.Fprintf(out, "      ✓ Returned valid JSON. %s\n", ended(run))
	default:
		fmt.Fprintf(out, "      ✗ Output is not valid JSON. %s Output: %s\n", ended(run), strings.TrimSpace(run.GetStdout()))
	}
}
