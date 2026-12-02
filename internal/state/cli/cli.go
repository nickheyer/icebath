package cli

import (
	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/state"
)

type commands struct {
	state *state.State
}

func Register(host *cli.CLI, st *state.State) {
	host.Register(commands{state: st})
}

func (c commands) Commands(*connect.Client) []*cobra.Command {
	return []*cobra.Command{
		{
			Use:     "connect <url>",
			GroupID: cli.GroupApp,
			Short:   "Run this profile on the icebath server at this address",
			Long: "Makes icebath on this profile run on a server that you start with icebath server, such as one on another computer, instead of " +
				"its own. Put the server's password in the address, as the example shows. The address and password of a server are in " +
				"/server on that computer. Windows open now keep their server until they start again.",
			Example: "  icebath connect http://icebath:PASSWORD@192.168.1.20:7433",
			Args:    cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := c.state.SetBackend("", args[0]); err != nil {
					return err
				}
				cli.NewConsole(cmd).Success("icebath on " + c.state.Profile() + " runs on the server at " + state.Address(args[0]) +
					" from its next start. icebath disconnect goes back to its own.")
				return nil
			},
		},
		{
			Use:     "disconnect",
			GroupID: cli.GroupApp,
			Short:   "Run this profile on the server built into icebath again",
			Long:    "Stops using the server that connect set for this profile, so icebath runs its own server again from its next start.",
			Args:    cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if err := c.state.SetBackend("", ""); err != nil {
					return err
				}
				cli.NewConsole(cmd).Success("icebath on " + c.state.Profile() + " runs on its own server again from its next start.")
				return nil
			},
		},
	}
}
