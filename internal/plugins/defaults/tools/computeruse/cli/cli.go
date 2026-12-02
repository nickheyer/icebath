// The computer-use commands: check and doctor the cua-driver of the machine the server runs on, and its macOS grants
package cli

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	picked "github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/botdesktop/v1/botdesktopv1connect"
	computerusev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1/computerusev1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

type commands struct{}

func Register(registry *cli.Registry) {
	registry.Register(commands{})
}

// Events of a command's stream
type stream interface {
	Receive() (*computerusev1.Event, error)
	Close() error
}

// Prints what the command streams as it comes, each line marked and colored by its tone, ending with its exit status
func follow(cmd *cobra.Command, s stream, err error) error {
	if err != nil {
		return err
	}
	defer s.Close()
	c := cli.NewConsole(cmd)
	code := -1
	outcome := tui.Stream(s.Receive, func(event *computerusev1.Event, _ *tui.Outcome) {
		switch kind := event.GetKind().(type) {
		case *computerusev1.Event_Line:
			say(c, kind.Line)
		case *computerusev1.Event_Out:
			fmt.Fprint(cmd.OutOrStdout(), kind.Out)
		case *computerusev1.Event_Err:
			fmt.Fprint(cmd.ErrOrStderr(), kind.Err)
		case *computerusev1.Event_ExitCode:
			code = int(kind.ExitCode)
		}
	})
	switch {
	case outcome.Err != nil:
		return outcome.Err
	case code < 0:
		return errors.New("The command ended without saying whether it worked.")
	case code != 0:
		return cli.Exit(code)
	}
	return nil
}

// Prints a line in its tone, a mark before what went well, went wrong or warns, kept after the line's own indent
func say(c *cli.Console, line *computerusev1.Line) {
	text := line.GetText()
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
		Short:   "Set up the program that lets the agent use a computer",
		Long: "Computer use lets the agent see a screen and use the mouse and keyboard. Computer use runs through cua-driver, a program on the computer " +
			"where icebath runs, which Programs installs. Use these commands to check cua-driver, grant it the permissions macOS asks for and run " +
			"the agent desktop.",
		Args: cobra.NoArgs,
		RunE: help,
	}
	root.PersistentFlags().StringVar(&profile, "profile", "", "icebath profile whose settings to read, instead of the one in use")
	status := &cobra.Command{
		Use:   "status",
		Short: "Check the cua-driver that icebath uses",
		Long:  "Checks the cua-driver that icebath picked and whether it works the way icebath needs.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := service.Status(cmd.Context(), &computerusev1.StatusRequest{Profile: named(cmd, profile)})
			return follow(cmd, s, err)
		},
	}
	var include, skip []string
	var doctorJSON bool
	doctor := &cobra.Command{
		Use:   "doctor",
		Short: "Run the health checks of cua-driver",
		Long:  "Runs the health report of cua-driver and shows the result of each check. --include and --skip pick checks by name.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := service.Doctor(cmd.Context(), &computerusev1.DoctorRequest{Profile: named(cmd, profile), Include: include, Skip: skip, Json: doctorJSON})
			return follow(cmd, s, err)
		},
	}
	doctor.Flags().StringArrayVar(&include, "include", nil, "Health check to run, leaving out the others, repeatable")
	doctor.Flags().StringArrayVar(&skip, "skip", nil, "Health check to leave out, repeatable")
	doctor.Flags().BoolVar(&doctorJSON, "json", false, "Print the report as JSON")
	permissions := &cobra.Command{
		Use:   "permissions",
		Short: "Check or grant the macOS permissions computer use needs",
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
			s, err := service.Permissions(cmd.Context(), &computerusev1.PermissionsRequest{Profile: named(cmd, profile), Json: permissionsJSON})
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
			s, err := service.Grant(cmd.Context(), &computerusev1.GrantRequest{Profile: named(cmd, profile)})
			return follow(cmd, s, err)
		},
	}
	permissions.AddCommand(permissionsStatus, grant)
	root.AddCommand(status, doctor, permissions, screen(botdesktopv1connect.NewDesktopServiceClient(conn), &profile))
	return []*cobra.Command{root}
}

// Profile a command acts for: the one its --profile names, else the one -p picked for icebath, else the one in use
func named(cmd *cobra.Command, flag string) string {
	return cmp.Or(flag, picked.Picked(cmd.Context()))
}
