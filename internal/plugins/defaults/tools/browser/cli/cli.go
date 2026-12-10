// Package cli implements the icebath browser subcommands.
package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	browserv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

type commands struct {
	// Supported browser keys for --browser.
	browsers []string
}

func Register(registry *cli.Registry, browsers []string) {
	registry.Register(commands{browsers: browsers})
}

func (c commands) Commands(conn *connect.Client) []*cobra.Command {
	service := browserv1connect.NewBrowserServiceClient(conn)
	var profile string
	root := &cobra.Command{
		Use:     "browser",
		GroupID: cli.GroupAbilities,
		Short:   "Manage access to your browser",
		Long: "Connect lets the agent browse using your local browser with remote debugging enabled across sessions until you disconnect. " +
			"When using your personal browser profile, icebath copies your saved sessions; close-profile shuts down the locking browser first.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	root.PersistentFlags().StringVar(&profile, "profile", "", "Target icebath profile instead of the active profile")
	var browser string
	closeProfile := &cobra.Command{
		Use:   "close-profile",
		Short: "Close the browser using your personal profile",
		Long: "Closes your browser and all open windows so icebath can copy your browser profile. Unsaved tabs will be lost without " +
			"confirmation; the agent runs this only after asking. Valid --browser values: " + strings.Join(c.browsers, ", ") + ".",
		Example: "  icebath browser close-profile --browser brave",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			reply, err := service.CloseProfile(cmd.Context(), &browserv1.CloseProfileRequest{Profile: named(cmd, profile), Browser: browser})
			if err != nil {
				return err
			}
			if !reply.GetClosed() {
				fmt.Fprintln(cmd.ErrOrStderr(), "✗ "+safe(reply.GetMessage()))
				return cli.Exit(1)
			}
			fmt.Fprintln(cmd.OutOrStdout(), "✓ "+safe(reply.GetMessage()))
			return nil
		},
	}
	closeProfile.Flags().StringVar(&browser, "browser", "", "Browser to close (for example, chrome or brave) instead of your default browser")
	connectCommand := &cobra.Command{
		Use:   "connect [address]",
		Short: "Connect the agent to your local browser",
		Long: "Connects the agent to a Chrome, Edge, or Brave browser with remote debugging enabled and persists its address across sessions. " +
			"With no address, finds or launches a local browser.",
		Example: "  icebath browser connect\n  icebath browser connect http://127.0.0.1:9222",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			address := ""
			if len(args) > 0 {
				address = args[0]
			}
			return connectTo(cmd, service, profile, address)
		},
	}
	disconnect := &cobra.Command{
		Use:   "disconnect",
		Short: "Disconnect the agent from your local browser",
		Long:  "Disconnects from your browser and clears its saved address so the agent launches its own browser again.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			reply, err := service.Disconnect(cmd.Context(), &browserv1.DisconnectRequest{Profile: named(cmd, profile)})
			if err != nil {
				return err
			}
			// When an env var pins the browser address, it remains active so do not show a checkmark.
			if reply.GetHeld() {
				fmt.Fprintln(cmd.OutOrStdout(), safe(reply.GetNote()))
				return nil
			}
			fmt.Fprintln(cmd.OutOrStdout(), "✓ "+safe(reply.GetNote()))
			return nil
		},
	}
	status := &cobra.Command{
		Use:   "status",
		Short: "Show whether the agent uses your local browser",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			reply, err := service.Status(cmd.Context(), &browserv1.StatusRequest{Profile: named(cmd, profile)})
			if err != nil {
				return err
			}
			switch {
			case reply.GetConnected() && reply.GetVariable() != "":
				fmt.Fprintln(cmd.OutOrStdout(), "Connected to your browser at "+reply.GetUrl()+" (set via "+reply.GetVariable()+").")
			case reply.GetConnected():
				fmt.Fprintln(cmd.OutOrStdout(), "Connected to your browser at "+reply.GetUrl()+".")
			default:
				fmt.Fprintln(cmd.OutOrStdout(), "Not connected. The agent launches its own browser.")
			}
			return nil
		},
	}
	root.AddCommand(closeProfile, connectCommand, disconnect, status)
	return []*cobra.Command{root}
}

// connectTo streams browser connection progress and prints the final outcome.
func connectTo(cmd *cobra.Command, service browserv1connect.BrowserServiceClient, profile, address string) error {
	stream, err := service.Connect(cmd.Context(), &browserv1.ConnectRequest{Profile: named(cmd, profile), Url: address})
	if err != nil {
		return err
	}
	defer stream.Close()
	out := cmd.OutOrStdout()
	for {
		event, err := stream.Receive()
		switch {
		case errors.Is(err, io.EOF):
			return errors.New("Connection ended without reporting a result.")
		case err != nil:
			return err
		}
		switch kind := event.GetEvent().(type) {
		case *browserv1.ConnectEvent_Progress:
			if kind.Progress.GetLevel() == "error" {
				fmt.Fprintln(cmd.ErrOrStderr(), "  ⚠ "+safe(kind.Progress.GetMessage()))
				continue
			}
			fmt.Fprintln(out, "  "+safe(kind.Progress.GetMessage()))
		case *browserv1.ConnectEvent_Connected:
			if !kind.Connected.GetConnected() {
				fmt.Fprintln(cmd.ErrOrStderr(), "✗ "+safe(kind.Connected.GetNote()))
				return cli.Exit(1)
			}
			fmt.Fprintln(out, "✓ "+safe(kind.Connected.GetNote()))
			return nil
		}
	}
}

// safe strips terminal escape sequences, control characters, and Unicode TAG characters from server text.
func safe(text string) string {
	return term.StripTags(term.SanitizeDisplay(text))
}

// named returns the --profile flag value (empty defaults to the server's active profile).
func named(_ *cobra.Command, flag string) string {
	return flag
}
