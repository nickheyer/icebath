// Package cli implements the tools CLI commands for listing and toggling agent tools.
package cli

import (
	"cmp"
	"errors"
	"fmt"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// exit returns a process exit code after output has already been printed.
type exit int

func (e exit) Error() string { return "" }

func (e exit) ExitCode() int { return int(e) }

// safe strips ANSI escapes, unsafe control characters, bidi overrides, and hidden Unicode TAG runes from server text.
func safe(text string) string {
	return term.CleanText(text)
}

type commands struct{}

func Register(host *cli.CLI) {
	host.Register(commands{})
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := toolsv1connect.NewToolServiceClient(conn)
	root := &cobra.Command{
		Use:     "tools",
		GroupID: cli.GroupAbilities,
		Short:   "Turn the agent's tools on or off",
		Long: "The agent can only use tools that are on. With no subcommand, tools shows each tool group's status. list shows " +
			"every tool, and enable and disable turn tools on or off by tool name or group name.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "✗ Unknown tools subcommand %q. Run icebath tools --help for usage.\n", args[0])
				return exit(2)
			}
			response, err := service.List(cmd.Context(), &toolsv1.ListRequest{})
			if err != nil {
				return err
			}
			var rows [][]string
			for _, group := range response.GetGroups() {
				state := group.GetState()
				note := group.GetNote()
				if group.GetManagement() == toolsv1.GroupManagement_GROUP_MANAGEMENT_EXTERNAL {
					state = cmp.Or(group.GetManagedState(), group.GetState())
					if guidance := group.GetLink().GetGuidance(); guidance != "" {
						if note != "" {
							note += " " + guidance
						} else {
							note = guidance
						}
					}
				}
				rows = append(rows, []string{safe(group.GetTitle()), safe(state), safe(note)})
			}
			cli.NewConsole(cmd).Table([]string{"Group", "State", "Can't run"}, rows)
			return nil
		},
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List tools and their enabled status",
		Long:  "Lists all agent tools by group, showing their enabled state and any missing requirements.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			response, err := service.List(cmd.Context(), &toolsv1.ListRequest{})
			if err != nil {
				return err
			}
			groups := map[string]bool{}
			for _, group := range response.GetGroups() {
				groups[group.GetTitle()] = true
			}
			var rows [][]string
			for _, tool := range response.GetTools() {
				if !groups[tool.GetGroup()] {
					continue
				}
				state := "On"
				if tool.GetDisabled() {
					state = "Off"
				}
				rows = append(rows, []string{safe(tool.GetGroup()), safe(tool.GetTitle()), safe(tool.GetName()), state, safe(tool.GetLacks())})
			}
			cli.NewConsole(cmd).Table([]string{"Group", "Tool", "Name", "State", "Missing"}, rows)
			return nil
		},
	}
	turn := func(on bool) *cobra.Command {
		use, short, long := "disable <tool or group>...", "Turn tools off", "Turns off the given tools or groups."
		if on {
			use, short, long = "enable <tool or group>...", "Turn tools on", "Turns on the given tools or groups."
		}
		return &cobra.Command{Use: use, Short: short, Long: long, Example: "  icebath tools disable web_search Browser", Args: cobra.MinimumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				response, err := service.Turn(cmd.Context(), &toolsv1.TurnRequest{Words: args, On: on})
				if failure, ok := errors.AsType[*connect.Error](err); ok && failure.Code() != connect.CodeUnavailable {
					fmt.Fprintln(cmd.ErrOrStderr(), "✗ "+safe(failure.Message()))
					return exit(1)
				}
				if err != nil {
					return err
				}
				c := cli.NewConsole(cmd)
				if len(response.GetTurned()) == 0 {
					c.Failure(safe(response.GetSaid()))
					return exit(1)
				}
				c.Success(safe(response.GetSaid()))
				return nil
			}}
	}
	root.AddCommand(list, turn(true), turn(false))
	return []*cobra.Command{root}
}
