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
			Short:   "Use the server at this address for this profile",
			Long: "Terminals on this profile use the server at this address, such as one on another computer. Put the server's password in " +
				"the address, as in the example. /server on that computer shows its address and password.",
			Example: "  icebath connect http://icebath:PASSWORD@192.168.1.20:7433",
			Args:    cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := c.state.SetBackend("", args[0]); err != nil {
					return err
				}
				cli.NewConsole(cmd).Success("Terminals on " + c.state.Profile() + " now use the server at " + state.Address(args[0]) + ".")
				return nil
			},
		},
		{
			Use:     "disconnect",
			GroupID: cli.GroupApp,
			Short:   "Stop using a server for this profile",
			Long:    "Terminals on this profile use their own server again.",
			Args:    cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if err := c.state.SetBackend("", ""); err != nil {
					return err
				}
				cli.NewConsole(cmd).Success("Terminals on " + c.state.Profile() + " now use their own server.")
				return nil
			},
		},
	}
}
