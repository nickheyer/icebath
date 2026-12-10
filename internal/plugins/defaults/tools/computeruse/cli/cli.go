// Package cli registers the computer-use and screen CLI subcommands.
package cli

import (
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/botdesktop/v1/botdesktopv1connect"
	computerusev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1/computerusev1connect"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

type commands struct{}

func Register(registry *cli.Registry) {
	registry.Register(commands{})
}

// stream reads events from a computer-use RPC stream.
type stream interface {
	Receive() (*computerusev1.Event, error)
	Close() error
}

// follow renders streamed lines, stdout, and stderr, exiting with the server's exit code.
func follow(cmd *cobra.Command, s stream, err error) error {
	if err != nil {
		return err
	}
	defer s.Close()
	c := cli.NewConsole(cmd)
	code := -1
	err = cli.Each(s.Receive, func(event *computerusev1.Event) error {
		switch kind := event.GetKind().(type) {
		case *computerusev1.Event_Line:
			say(c, kind.Line)
		case *computerusev1.Event_Out:
			fmt.Fprint(cmd.OutOrStdout(), kind.Out)
		case *computerusev1.Event_Err:
			fmt.Fprint(cmd.ErrOrStderr(), term.StripTags(kind.Err))
		case *computerusev1.Event_ExitCode:
			code = int(kind.ExitCode)
		}
		return nil
	})
	switch {
	case err != nil:
		return err
	case code < 0:
		return errors.New("The command ended without reporting an exit status.")
	case code != 0:
		return cli.Exit(code)
	}
	return nil
}

// say prints a sanitized status line with its tone badge, preserving leading indentation.
func say(c *cli.Console, line *computerusev1.Line) {
	text := term.StripTags(term.SanitizeDisplay(line.GetText()))
	body := strings.TrimLeft(text, " ")
	indent := text[:len(text)-len(body)]
	switch line.GetTone() {
	case computerusev1.Tone_TONE_STEP:
		c.Say(text, cli.Bold)
	case computerusev1.Tone_TONE_GOOD:
		c.Say(indent + c.Paint("✓", cli.Green) + " " + body)
	case computerusev1.Tone_TONE_WARN:
		c.Say(indent+"⚠ "+body, cli.Yellow)
	case computerusev1.Tone_TONE_BAD:
		c.Say(indent+"✗ "+body, cli.Red)
	case computerusev1.Tone_TONE_DIM:
		c.Say(text, cli.Dim)
	default:
		c.Say(text)
	}
}

func help(cmd *cobra.Command, _ []string) error { return cmd.Help() }

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := computerusev1connect.NewComputerUseServiceClient(conn)
	var profile string
	root := &cobra.Command{
		Use:     "computer-use",
		GroupID: cli.GroupAbilities,
		Short:   "Set up the computer use driver",
		Long: "Computer use lets the agent view the screen and control the mouse and keyboard via cua-driver (installed from Programs). " +
			"Use these commands to check cua-driver, manage macOS permissions, and control the agent desktop.",
		Args: cobra.NoArgs,
		RunE: help,
	}
	// Default to the active window profile when --profile is omitted.
	root.PersistentFlags().StringVar(&profile, "profile", "", "icebath profile to read settings from instead of the active profile")
	status := &cobra.Command{
		Use:   "status",
		Short: "Check the active cua-driver",
		Long:  "Checks the active cua-driver binary and verifies that it works as needed.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := service.Status(cmd.Context(), &computerusev1.StatusRequest{Profile: profile})
			return follow(cmd, s, err)
		},
	}
	var include, skip []string
	var doctorJSON bool
	doctor := &cobra.Command{
		Use:   "doctor",
		Short: "Check cua-driver health",
		Long:  "Runs cua-driver health checks and displays each result. Use --include and --skip to filter checks by name.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := service.Doctor(cmd.Context(), &computerusev1.DoctorRequest{Profile: profile, Include: include, Skip: skip, Json: doctorJSON})
			return follow(cmd, s, err)
		},
	}
	doctor.Flags().StringArrayVar(&include, "include", nil, "Health check to run (repeatable; excludes other checks)")
	doctor.Flags().StringArrayVar(&skip, "skip", nil, "Health check to skip (repeatable)")
	doctor.Flags().BoolVar(&doctorJSON, "json", false, "Print the report as JSON")
	permissions := &cobra.Command{
		Use:   "permissions",
		Short: "Manage macOS computer use permissions",
		Long:  "On macOS, computer use needs the Accessibility and Screen Recording permissions. Check them with status and ask for them with grant.",
		Args:  cobra.NoArgs,
		RunE:  help,
	}
	var permissionsJSON bool
	permissionsStatus := &cobra.Command{
		Use:   "status",
		Short: "Show whether the macOS permissions are granted",
		Long:  "Shows whether cua-driver has the Accessibility and Screen Recording permissions, without changing anything.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := service.Permissions(cmd.Context(), &computerusev1.PermissionsRequest{Profile: profile, Json: permissionsJSON})
			return follow(cmd, s, err)
		},
	}
	permissionsStatus.Flags().BoolVar(&permissionsJSON, "json", false, "Print the result as JSON")
	grant := &cobra.Command{
		Use:   "grant",
		Short: "Ask macOS for the permissions",
		Long:  "Opens the macOS dialogs that grant Accessibility and Screen Recording to CuaDriver.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := service.Grant(cmd.Context(), &computerusev1.GrantRequest{Profile: profile})
			return follow(cmd, s, err)
		},
	}
	permissions.AddCommand(permissionsStatus, grant)
	root.AddCommand(status, doctor, permissions, screen(botdesktopv1connect.NewDesktopServiceClient(conn), &profile))
	return []*cobra.Command{root}
}
