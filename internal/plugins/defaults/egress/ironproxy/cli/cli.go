// Package cli implements egress subcommands for managing iron-proxy.
package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/config"
	ironconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	ironpackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/packages"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	egressv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/egress/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/egress/v1/egressv1connect"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
)

type commands struct{}

func Register(registry *cli.Registry) {
	registry.Register(commands{})
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	e := egress{service: egressv1connect.NewEgressServiceClient(conn)}
	root := &cobra.Command{
		Use:     "egress",
		GroupID: cli.GroupSafety,
		Short:   "Keep your API keys out of Docker sandboxes",
		Long: "iron-proxy runs locally so Docker sandboxes receive only stand-in tokens instead of real API keys. Outbound requests go through " +
			"the proxy, which injects the real keys. Running `icebath egress setup` configures and starts the proxy, matching the Hide switch in /proxy.",
		Example: "  icebath egress setup\n  icebath egress status\n  icebath egress disable",
		Args:    cobra.NoArgs,
	}
	root.AddCommand(e.setup(),
		&cobra.Command{Use: "start", Short: "Start the key proxy", Long: "Start iron-proxy in the background using the configuration written by setup.",
			Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return e.start(cmd) }},
		&cobra.Command{Use: "stop", Short: "Stop the key proxy", Long: "Stop the running iron-proxy process.", Args: cobra.NoArgs, RunE: e.stop},
		&cobra.Command{Use: "restart", Short: "Restart the key proxy",
			Long: "Stop and restart iron-proxy. Use restart after re-running setup or changing API keys, because the proxy reads real keys only at startup.",
			Args: cobra.NoArgs, RunE: e.restart},
		&cobra.Command{Use: "reload", Short: "Apply edited proxy rules without a restart",
			Long: "Reload proxy.yaml rules without restarting or dropping connections. New or changed API keys still require a restart.",
			Args: cobra.NoArgs, RunE: e.reload},
		e.status(),
		&cobra.Command{Use: "disable", Short: "Disable and stop the key proxy",
			Long: "Disable Hide and stop the proxy, matching /proxy.", Args: cobra.NoArgs,
			RunE: e.disable},
		&cobra.Command{Use: "config", Short: "Print the proxy.yaml path", Long: "Print the path to the generated proxy.yaml file.",
			Args: cobra.NoArgs, RunE: e.config})
	return []*cobra.Command{root}
}

type egress struct {
	service egressv1connect.EgressServiceClient
}

// source formats the configured credential source while preserving variable references.
func source(value string) string {
	switch {
	case value == ironconfig.FromBitwarden:
		return "Bitwarden"
	case config.Referencing(value):
		return value
	}
	return "Environment"
}

// listens returns a colored status phrase for the proxy listener.
func listens(c *cli.Console, listening bool) string {
	if listening {
		return c.Paint("is listening", cli.Green)
	}
	return c.Paint("is not listening yet", cli.Yellow)
}

// table renders token mappings, masking tokens unless show is true.
func table(c *cli.Console, mappings []*egressv1.Mapping, show bool) {
	var rows [][]string
	for _, m := range mappings {
		token := m.GetToken()
		if !show {
			token = redact.Ends(token)
		}
		rows = append(rows, []string{c.Paint(m.GetEnv(), cli.Cyan), c.Paint(strings.Join(m.GetHosts(), ", "), cli.Dim), c.Paint(token, cli.Green)})
	}
	c.Table([]string{"Variable", "Sites", "Token"}, rows)
}

func (e egress) setup() *cobra.Command {
	var port int
	var fromBitwarden, noBitwarden, rotate, restart, noRestart bool
	command := &cobra.Command{Use: "setup", Short: "Configure and enable the key proxy",
		Long: "Discover configured provider API keys, install iron-proxy, generate a CA certificate and stand-in tokens, write proxy.yaml, and " +
			"start the proxy. Re-run setup after adding a provider. Existing tokens are preserved unless --rotate-tokens is passed so running " +
			"sandboxes keep working.\n\nIf the proxy is running, it is stopped while rewriting settings and restarted unless --no-restart is " +
			"passed. With --from-bitwarden, setup fails if Bitwarden is unreachable instead of falling back to the environment. This matches enabling Hide in /proxy.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			ctx := cmd.Context()
			if restart && noRestart {
				return c.Fail("--restart and --no-restart cannot be used together.")
			}
			c.Panel("", c.Paint("Setting up the key proxy", cli.Bold), "", "Docker sandboxes reach providers through iron-proxy, a local proxy that",
				"injects your real API keys on outbound requests so an agent never",
				"sees them.", "",
				c.Paint("iron-proxy: "+ironpackages.Repository+" (Apache 2.0 license)", cli.Dim))
			if rotate && c.Interactive() {
				status, err := e.service.Status(ctx, &egressv1.StatusRequest{})
				if err != nil {
					return err
				}
				if len(status.GetMappings()) > 0 {
					c.Say(c.Paint("⚠", cli.Yellow) + " --rotate-tokens replaces all stand-in tokens, causing providers to reject running icebath sandboxes until restarted.")
					if answer, _ := c.Input("Replace stand-in tokens for all sandboxes? Type rotate to continue: "); strings.ToLower(strings.TrimSpace(answer)) != "rotate" {
						c.Say("No changes were made.", cli.Yellow)
						return cli.Exit(1)
					}
				}
			}
			ok, err := e.turn(ctx, c, &egressv1.TurnRequest{On: true, Again: true, TunnelPort: int32(port),
				FromBitwarden: fromBitwarden, NoBitwarden: noBitwarden, Rotate: rotate, Stopped: noRestart})
			if err != nil || !ok {
				return cmpErr(err)
			}
			for _, name := range []string{"start", "restart", "reload", "status", "stop", "disable"} {
				if sub, _, err := cmd.Parent().Find([]string{name}); err == nil && sub.Name() == name {
					c.Say("  " + c.Paint(cli.Pad("icebath egress "+name, 24), cli.Cyan) + sub.Short)
				}
			}
			return nil
		}}
	command.Flags().IntVar(&port, "tunnel-port", 0, fmt.Sprintf("Port where sandboxes reach the proxy (default %d)", ironconfig.DefaultTunnelPort))
	command.Flags().BoolVar(&fromBitwarden, "from-bitwarden", false, "Read provider keys from Bitwarden instead of the environment")
	command.Flags().BoolVar(&noBitwarden, "no-bitwarden", false, "Read provider keys from the environment again after --from-bitwarden")
	command.Flags().BoolVar(&rotate, "rotate-tokens", false, "Generate new tokens for every provider (requires restarting running sandboxes)")
	command.Flags().BoolVar(&restart, "restart", false, "Start the proxy after setup (default unless --no-restart is set)")
	command.Flags().BoolVar(&noRestart, "no-restart", false, "Leave the proxy stopped after setup")
	return command
}

// cmpErr returns err, or exit code 1 if err is nil.
func cmpErr(err error) error {
	if err != nil {
		return err
	}
	return cli.Exit(1)
}

// turn streams a proxy setup or disable request and reports whether it succeeded.
func (e egress) turn(ctx context.Context, c *cli.Console, request *egressv1.TurnRequest) (bool, error) {
	stream, err := e.service.Turn(ctx, request)
	if err != nil {
		return false, err
	}
	defer stream.Close()
	step := 0
	var done *egressv1.TurnDone
	err = cli.Each(stream.Receive, func(event *egressv1.TurnEvent) error {
		switch kind := event.GetKind().(type) {
		case *egressv1.TurnEvent_Line:
			line := kind.Line
			switch line.GetTone() {
			case egressv1.Tone_TONE_STEP:
				step++
				c.Step(step, line.GetText())
			case egressv1.Tone_TONE_GOOD:
				c.Say("  " + c.Tick() + " " + line.GetText())
			case egressv1.Tone_TONE_WARN:
				c.Say("  ⚠ "+line.GetText(), cli.Yellow)
			case egressv1.Tone_TONE_BAD:
				c.Say("  ✗ "+line.GetText(), cli.Red)
			case egressv1.Tone_TONE_DIM:
				c.Say("  "+line.GetText(), cli.Dim)
			default:
				c.Say("  " + line.GetText())
			}
		case *egressv1.TurnEvent_Minted:
			if uncovered := kind.Minted.GetUncovered(); len(uncovered) > 0 {
				c.Say("  " + c.Paint("⚠", cli.Yellow) + " The proxy does not cover these provider variables yet:")
				for _, name := range uncovered {
					c.Say("    - " + name)
				}
				c.Say("  These providers sign requests or generate short-lived tokens (such as SigV4 or service account files), so their "+
					"real keys remain inside the sandbox unprotected.", cli.Dim)
			}
			table(c, kind.Minted.GetMappings(), false)
		case *egressv1.TurnEvent_Done:
			done = kind.Done
		}
		return nil
	})
	switch {
	case err != nil:
		return false, err
	case done == nil:
		return false, errors.New("Key proxy closed the stream before reporting an outcome.")
	}
	c.Blank()
	if !done.GetOk() {
		c.Say("✗ "+done.GetNote(), cli.Red)
		return false, nil
	}
	c.Say(c.Paint("✓ ", cli.Green) + done.GetNote())
	return true, nil
}

func (e egress) start(cmd *cobra.Command) error {
	c := cli.NewConsole(cmd)
	started, err := e.service.Start(cmd.Context(), &egressv1.StartRequest{})
	if err != nil {
		return c.Fail("✗ Failed to start key proxy: " + rpcerr.Reason(cmd.Context(), err))
	}
	for _, note := range started.GetNotes() {
		c.Say(note, cli.Yellow)
	}
	switch {
	case started.GetRefusal() != "" && started.GetHint() == "":
		c.Say("✗ "+started.GetRefusal(), cli.Red)
		return cli.Exit(1)
	case started.GetRefusal() != "":
		c.Say("✗ Failed to start key proxy: "+started.GetRefusal(), cli.Red)
		c.Say("  " + started.GetHint())
		return cli.Exit(1)
	}
	c.Say(fmt.Sprintf("%s Key proxy running (PID %d, port %d) and %s.", c.Tick(), started.GetPid(), started.GetPort(),
		listens(c, started.GetListening())))
	return nil
}

func (e egress) stop(cmd *cobra.Command, _ []string) error {
	c := cli.NewConsole(cmd)
	stopped, err := e.service.Stop(cmd.Context(), &egressv1.StopRequest{})
	if err != nil {
		return err
	}
	if stopped.GetStopped() {
		c.Say(c.Tick() + " Stopped key proxy.")
	} else {
		c.Say("Key proxy is not running.", cli.Dim)
	}
	return nil
}

// restart stops the running proxy and starts it again.
func (e egress) restart(cmd *cobra.Command, _ []string) error {
	c := cli.NewConsole(cmd)
	stopped, err := e.service.Stop(cmd.Context(), &egressv1.StopRequest{})
	if err != nil {
		return err
	}
	if stopped.GetStopped() {
		c.Say("Stopped key proxy.", cli.Dim)
	}
	return e.start(cmd)
}

func (e egress) reload(cmd *cobra.Command, _ []string) error {
	c := cli.NewConsole(cmd)
	if _, err := e.service.Reload(cmd.Context(), &egressv1.ReloadRequest{}); err != nil {
		return c.Fail("✗ Failed to reload rules: " + rpcerr.Reason(cmd.Context(), err))
	}
	c.Say(c.Tick() + " Reloaded key proxy rules without dropping connections.")
	c.Say("New or changed API keys still require `icebath egress restart`, because the proxy reads them only at startup.", cli.Dim)
	return nil
}

func (e egress) status() *cobra.Command {
	show := false
	command := &cobra.Command{Use: "status", Short: "Show proxy status and tokens",
		Long: "Show whether iron-proxy is installed and running, file paths, and stand-in token mappings. Tokens are masked unless --show-tokens is passed.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			status, err := e.service.Status(cmd.Context(), &egressv1.StatusRequest{})
			if err != nil {
				return err
			}
			or := func(value, missing string) string {
				if value == "" {
					return c.Paint(missing, cli.Dim)
				}
				return value
			}
			process := c.Paint("Not running", cli.Dim)
			if status.GetPid() != 0 {
				process = fmt.Sprintf("Running (PID %d)", status.GetPid())
			}
			c.Pairs("Key proxy", [][2]string{
				{"Hide", c.OnOff(status.GetEnabled())},
				{"Program", or(status.GetBinary(), "Not installed")},
				{"Version", or(strings.TrimPrefix(status.GetVersion(), "v"), "Unknown")},
				{"Settings", or(status.GetConfig(), "Not written")},
				{"Certificate", or(status.GetAuthority(), "Not generated")},
				{"Port", fmt.Sprint(status.GetPort())},
				{"Process", process},
				{"Listening", c.YesNo(status.GetListening())},
				{"Source", source(status.GetCredentialSource())},
				{"Required", c.OnOff(status.GetEnforce())},
			})
			if mappings := status.GetMappings(); len(mappings) > 0 {
				c.Blank()
				c.Say("Tokens", cli.Bold)
				table(c, mappings, show)
				if show {
					c.Say(c.Paint("⚠", cli.Yellow) + " Stand-in tokens are shown in full above and may be recorded in shell history. Clear it after running this command.")
				}
			}
			if uncovered := status.GetUncovered(); len(uncovered) > 0 {
				c.Blank()
				c.Say(c.Paint("Uncovered providers", cli.Yellow) + " (real keys remain visible inside the sandbox):")
				for _, name := range uncovered {
					c.Say("  - " + name)
				}
			}
			return nil
		}}
	command.Flags().BoolVar(&show, "show-tokens", false, "Print full tokens (may be recorded in shell history)")
	return command
}

func (e egress) disable(cmd *cobra.Command, _ []string) error {
	ok, err := e.turn(cmd.Context(), cli.NewConsole(cmd), &egressv1.TurnRequest{})
	if err != nil || !ok {
		return cmpErr(err)
	}
	return nil
}

func (e egress) config(cmd *cobra.Command, _ []string) error {
	c := cli.NewConsole(cmd)
	status, err := e.service.Status(cmd.Context(), &egressv1.StatusRequest{})
	if err != nil {
		return err
	}
	if status.GetConfig() == "" {
		c.Say("✗ No proxy.yaml found. Run `icebath egress setup` to create it.", cli.Red)
		return cli.Exit(1)
	}
	c.Say(status.GetConfig())
	return nil
}
