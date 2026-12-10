// Package cli provides the icebath camofox subcommands for configuring and checking a Camofox server.
package cli

import (
	"cmp"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	camofoxconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/config"
	camofoxv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/camofox/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/camofox/v1/camofoxv1connect"
)

// serverHelp lists instructions for running a Camofox server.
var serverHelp = []string{
	"  How to run a Camofox server: https://github.com/jo-inc/camofox-browser",
	"  On this computer: npm install && npm start",
	"  With Docker: docker run -p 9377:9377 -e CAMOFOX_PORT=9377 jo-inc/camofox-browser",
}

type commands struct{}

func Register(registry *cli.Registry) {
	registry.Register(commands{})
}

// show prints the Camofox server status and exits with code 1 if unset or unreachable.
func show(cmd *cobra.Command, st *camofoxv1.StatusResponse) error {
	c := cli.NewConsole(cmd)
	if st.GetUrl() == "" {
		c.Failure("No Camofox server is configured. Set its address with icebath camofox setup.")
		for _, line := range serverHelp {
			c.Say(line)
		}
		return cli.Exit(1)
	}
	rows := [][2]string{{"Address", st.GetUrl()}, {"User", st.GetIdentity()}}
	if vnc := st.GetVnc(); vnc != "" && st.GetReachable() {
		rows = append(rows, [2]string{"Watch", vnc})
	}
	c.Pairs("Camofox", rows)
	if !st.GetReachable() {
		c.Failure("Server is unreachable. Start it, and check Address on the Camofox page in /browser.")
		for _, line := range serverHelp {
			c.Say(line)
		}
		return cli.Exit(1)
	}
	c.Success("Server is reachable.")
	return nil
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := camofoxv1connect.NewCamofoxServiceClient(conn)
	var profile string
	root := &cobra.Command{
		Use:     "camofox",
		GroupID: cli.GroupAbilities,
		Short:   "Set up and check the Camofox browser server",
		Long: "Camofox is a self-hosted browser server for agent browsing. Use setup to configure its address and " +
			"status to check connectivity. Without a subcommand, camofox shows server status.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := service.Status(cmd.Context(), &camofoxv1.StatusRequest{Profile: named(cmd, profile)})
			if err != nil {
				return err
			}
			return show(cmd, st)
		},
	}
	root.PersistentFlags().StringVar(&profile, "profile", "", "icebath profile to target instead of the active one")
	var address string
	setup := &cobra.Command{
		Use:   "setup",
		Short: "Save your Camofox server address",
		Long: "Saves your Camofox server address and optional API key in this profile. icebath does not install or " +
			"start Camofox. The agent can use Camofox browser tools starting on its next reply.",
		Example: "  icebath camofox setup --url http://localhost:9377",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			console := cli.NewConsole(cmd)
			console.Say("Camofox is a self-hosted server. icebath does not install or start it.")
			chosen := address
			if !cmd.Flags().Changed("url") {
				current, err := service.Status(cmd.Context(), &camofoxv1.StatusRequest{Profile: named(cmd, profile)})
				if err != nil {
					return err
				}
				chosen = console.Prompt("Camofox server address", cmp.Or(current.GetUrl(), camofoxconfig.DefaultURL), false)
			}
			key := console.Prompt("Camofox server API key (press enter to skip)", "", true)
			reply, err := service.Setup(cmd.Context(), &camofoxv1.SetupRequest{Profile: named(cmd, profile), Url: chosen, ApiKey: key})
			if err != nil {
				return err
			}
			console.Success("Saved Address on the Camofox page in /browser. The agent can use Camofox tools starting on its next reply.")
			return show(cmd, reply.GetStatus())
		},
	}
	setup.Flags().StringVar(&address, "url", "", "Camofox server address instead of prompting")
	status := &cobra.Command{
		Use:   "status",
		Short: "Show Camofox server status",
		Long:  "Shows your Camofox server address and reachability.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := service.Status(cmd.Context(), &camofoxv1.StatusRequest{Profile: named(cmd, profile)})
			if err != nil {
				return err
			}
			return show(cmd, st)
		},
	}
	root.AddCommand(setup, status)
	return []*cobra.Command{root}
}

// named returns the target profile from --profile, or "" to use the server's active profile.
func named(_ *cobra.Command, flag string) string {
	return flag
}
