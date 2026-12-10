package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	approvalsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/approvals/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/approvals/v1/approvalsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Exit code returned directly to the shell without additional error output.
type exit int

func (e exit) Error() string { return "" }
func (e exit) ExitCode() int { return int(e) }

const usage = "Usage: icebath approvals <command>\n\nCommands:\n  list       Show what runs without asking\n" +
	"  allow      Allow a command or pattern without approval\n  remove     Require approval again for a command or pattern\n" +
	"  mode       Set the approval policy\n  suggest    Suggest allowlist entries from past approvals\n" +
	"  test       Show whether a command would run, ask first or be refused\n\nRun icebath approvals <command> -h for more.\n"

type commands struct{}

func Register(host *cli.CLI) {
	host.Register(commands{})
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := approvalsv1connect.NewApprovalsServiceClient(conn)
	root := &cobra.Command{
		Use:     "approvals",
		GroupID: cli.GroupSafety,
		Short:   "Manage commands allowed without approval",
		Long: "Manage when the agent asks for approval before risky commands. Use list to inspect allowed commands, allow and remove to edit " +
			"entries, mode to change the policy, suggest to propose frequent approvals, and test to check how a command evaluates without running it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			fmt.Fprint(cmd.OutOrStdout(), usage)
			return exit(1)
		},
	}
	root.AddCommand(list(service), allow(service), remove(service), mode(service), suggest(service), test(service))
	return []*cobra.Command{root}
}

func suggest(service approvalsv1connect.ApprovalsServiceClient) *cobra.Command {
	var apply, store string
	var asJSON bool
	var days, least, limit int
	cmd := &cobra.Command{
		Use:   "suggest",
		Short: "Suggest commands to allow from your past approvals",
		Long: "Scan past session history for frequently approved risky commands and propose allowlist patterns. Nothing is modified until you " +
			"rerun suggest with --apply and the chosen proposal numbers.",
		Example: "  icebath approvals suggest\n  icebath approvals suggest --apply 1,3",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			d := int32(days)
			response, err := service.Suggest(cmd.Context(), &approvalsv1.SuggestRequest{Days: &d, MinCount: int32(least), Limit: int32(limit), Store: store})
			if err != nil {
				if failure, ok := errors.AsType[*connect.Error](err); ok && failure.Code() == connect.CodeNotFound {
					fmt.Fprintf(out, "✗ The session store could not be found. %s\n", failure.Message())
					return exit(1)
				}
				return err
			}
			proposals := response.GetProposals()
			if apply != "" {
				indices, err := selection(apply, len(proposals))
				if err != nil {
					fmt.Fprintf(out, "✗ %s\n", err)
					return exit(1)
				}
				var patterns []string
				for _, i := range indices {
					patterns = append(patterns, proposals[i].GetPattern())
				}
				allowed, err := service.Allow(cmd.Context(), &approvalsv1.AllowRequest{Patterns: patterns})
				if err != nil {
					return err
				}
				if asJSON {
					fmt.Fprintf(out, "{\"applied\": %s, \"allowlist_size\": %d}\n", spacedList(patterns), allowed.GetSize())
					return nil
				}
				fmt.Fprintln(out, "✓ These now run without asking:")
				for _, pattern := range patterns {
					fmt.Fprintf(out, "  + %s\n", pattern)
				}
				fmt.Fprintf(out, "\n%s run without asking now.\n", strs.Count(int(allowed.GetSize()), "command or pattern"))
				return nil
			}
			if asJSON {
				return listJSON(out, store, int(response.GetDays()), proposals)
			}
			render(out, proposals, int(response.GetDays()))
			return nil
		},
	}
	cmd.Flags().StringVar(&apply, "apply", "", "Proposal numbers to allow without asking, such as 1,3")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the result as JSON")
	cmd.Flags().IntVar(&days, "days", 90, "Days of history to scan (0 scans all history)")
	cmd.Flags().IntVar(&least, "min-count", 2, "Minimum approvals required before suggesting a pattern")
	cmd.Flags().IntVar(&limit, "limit", 20, "Maximum number of proposals to display")
	cmd.Flags().StringVar(&store, "db", "", "Session store name to read instead of the profile default")
	return cmd
}

// Parse comma-separated 1-based proposal numbers into deduplicated 0-based indices.
func selection(spec string, total int) ([]int, error) {
	var indices []int
	for _, part := range strings.Split(spec, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return nil, fmt.Errorf("%q is not a number. Provide proposal numbers such as 1,3.", part)
		}
		if n < 1 || n > total {
			return nil, fmt.Errorf("There is no proposal %d. Give numbers from 1 to %s.", n, strs.Number(float64(total)))
		}
		if !slices.Contains(indices, n-1) {
			indices = append(indices, n-1)
		}
	}
	if len(indices) == 0 {
		return nil, errors.New("--apply needs proposal numbers, such as 1,3.")
	}
	return indices, nil
}

func window(days int) string {
	if days > 0 {
		return "the last " + strs.Count(days, "day")
	}
	return "all of your history"
}

func render(out io.Writer, proposals []*approvalsv1.Proposal, days int) {
	if len(proposals) == 0 {
		fmt.Fprintf(out, "There are no commands to propose. Commands you approved at least --min-count times in %s show here. Some kinds "+
			"are never proposed, for safety.\nTo see more, lower --min-count or raise --days.\n", window(days))
		return
	}
	fmt.Fprintf(out, "Commands you approved often in %s, which could run without asking:\n\n", window(days))
	for i, p := range proposals {
		fmt.Fprintf(out, "  %d. %s, approved %s\n", i+1, p.GetPattern(), strs.Count(int(p.GetCount()), "time"))
		for _, class := range p.GetClasses() {
			fmt.Fprintf(out, "       Kind: %s\n", class)
		}
		for _, example := range p.GetExamples() {
			fmt.Fprintf(out, "       Example: %s\n", example)
		}
	}
	fmt.Fprint(out, "\nNothing has changed yet. Apply the entries you want by proposal number:\n  icebath approvals suggest --apply 1,3\n")
}

func listJSON(out io.Writer, store string, days int, proposals []*approvalsv1.Proposal) error {
	type row struct {
		N        int      `json:"n"`
		Pattern  string   `json:"pattern"`
		Kind     string   `json:"kind"`
		Count    int32    `json:"count"`
		Classes  []string `json:"classes"`
		Examples []string `json:"examples"`
	}
	rows := []row{}
	for i, p := range proposals {
		rows = append(rows, row{i + 1, p.GetPattern(), p.GetKind(), p.GetCount(), nonNil(p.GetClasses()), nonNil(p.GetExamples())})
	}
	return printJSON(out, struct {
		DB        string `json:"db"`
		Days      int    `json:"days"`
		Proposals []row  `json:"proposals"`
	}{store, days, rows})
}

func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

// JSON indented by two spaces with non-ASCII characters escaped.
func printJSON(out io.Writer, value any) error {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return err
	}
	_, err := io.WriteString(out, ascii(b.String()))
	return err
}

func ascii(text string) string {
	var b strings.Builder
	for _, r := range text {
		switch {
		case r < utf8.RuneSelf:
			b.WriteRune(r)
		case r > 0xffff:
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}

// JSON array formatted with a space after each comma.
func spacedList(items []string) string {
	parts := make([]string, len(items))
	for i, item := range items {
		encoded, _ := json.Marshal(item)
		parts[i] = ascii(string(encoded))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// Human-readable verdict summary.
func decision(verdict string) string {
	switch verdict {
	case "allow":
		return "Runs without asking"
	case "ask-approval":
		return "Asks you first"
	case "hardline-deny":
		return "Always refused"
	case "user-deny":
		return "Refused by Blocked"
	}
	return verdict
}

func test(service approvalsv1connect.ApprovalsServiceClient) *cobra.Command {
	var backend string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "test [--env-type TYPE] [--json] -- <command...>",
		Short: "Check whether a command is allowed, needs approval or is blocked",
		Long: "Shows what the approval rules decide for a command, without running it. Put the command after --. The exit status gives the " +
			"answer: 0 means it runs, 2 means the agent asks first and 3 means it is refused.",
		Example: "  icebath approvals test -- rm -rf build\n  icebath approvals test --json -- git push --force",
		RunE: func(cmd *cobra.Command, words []string) error {
			out := cmd.OutOrStdout()
			if len(words) > 0 && words[0] == "--" {
				words = words[1:]
			}
			if len(words) == 0 {
				fmt.Fprintln(out, "Put the command to test after --.\nUsage: icebath approvals test [--env-type TYPE] [--json] -- <command...>")
				return exit(1)
			}
			v, err := service.Test(cmd.Context(), &approvalsv1.TestRequest{Command: strings.Join(words, " "), Backend: backend})
			if err != nil {
				return err
			}
			if asJSON {
				var rule, detail *string
				if v.GetRule() != "" {
					rule = &v.Rule
				}
				if v.GetDetail() != "" {
					detail = &v.Detail
				}
				if err := printJSON(out, struct {
					Command  string   `json:"command"`
					EnvType  string   `json:"env_type"`
					Verdict  string   `json:"verdict"`
					ExitCode int32    `json:"exit_code"`
					Rule     *string  `json:"rule"`
					Detail   *string  `json:"detail"`
					Variants []string `json:"normalized_variants"`
				}{v.GetCommand(), v.GetBackend(), v.GetVerdict(), v.GetExitCode(), rule, detail, nonNil(v.GetVariants())}); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(out, "Command:  %s\nRuns in:  %s\nDecision: %s, exit status %d\n", v.GetCommand(), v.GetBackend(), decision(v.GetVerdict()), v.GetExitCode())
				if v.GetRule() != "" {
					fmt.Fprintf(out, "Rule:     %s\n", v.GetRule())
				}
				if v.GetDetail() != "" {
					fmt.Fprintf(out, "Why:      %s\n", v.GetDetail())
				}
				fmt.Fprintln(out, "Normalized command variants:")
				for _, variant := range v.GetVariants() {
					fmt.Fprintf(out, "  - %s\n", variant)
				}
			}
			if v.GetExitCode() != 0 {
				return exit(v.GetExitCode())
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&backend, "env-type", "", "Execution environment (such as docker) to evaluate instead of the profile default")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the result as JSON")
	return cmd
}
