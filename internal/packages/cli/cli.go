// The pm commands: install, check, update and remove the programs icebath keeps on the machine its server runs on, as Programs does
package cli

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	picked "github.com/nickheyer/icebath/v2/internal/profile"
	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1/packagesv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Exit status a command ends with, its lines already printed
type exit int

func (e exit) Error() string { return "" }

func (e exit) ExitCode() int { return int(e) }

// Verbs pm lists, in its usage
var verbs = []string{"list", "install", "remove", "check", "update", "pin", "clean", "env", "history"}

type commands struct{}

func Register(host *cli.CLI) {
	host.Register(commands{})
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := packagesv1connect.NewPackageServiceClient(conn)
	root := &cobra.Command{
		Use:     "pm",
		GroupID: cli.GroupApp,
		Short:   "Install and repair the programs icebath downloads",
		Long: "icebath downloads some programs its features need, such as Python, Node and Chromium, and keeps them in one place every profile " +
			"of this computer shares. These commands do what Programs does in the app.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return listed(cmd, cmd.CommandPath()+" has no command “"+args[0]+"”. Its commands are:")
			}
			return listed(cmd, cmd.CommandPath()+" needs one of these commands:")
		},
	}
	root.AddCommand(list(service), install(service), remove(service), check(service), update(service), pin(service), clean(service), env(service),
		history(service))
	return []*cobra.Command{root}
}

// Refusal of pm without a command it has, on standard error, status 2: the sentence, then each command in the order pm lists them with
// what it does
func listed(cmd *cobra.Command, message string) error {
	out := cmd.ErrOrStderr()
	fmt.Fprintln(out, message)
	width := 0
	for _, verb := range verbs {
		width = max(width, len(verb))
	}
	for _, verb := range verbs {
		if sub, _, err := cmd.Find([]string{verb}); err == nil && sub != cmd {
			fmt.Fprintf(out, "  %-*s  %s\n", width, verb, sub.Short)
		}
	}
	fmt.Fprintf(out, "Run %s <command> --help to read about one.\n", cmd.CommandPath())
	return exit(2)
}

// Output of one command: lines on a stream, statuses redrawn in place when it is a terminal
type screen struct {
	out   io.Writer
	live  bool
	width int
	shown bool
}

func newScreen(w io.Writer) *screen {
	s := &screen{out: w}
	if f, ok := w.(*os.File); ok && term.IsTerminal(f.Fd()) {
		s.live = true
		if width, _, err := term.GetSize(f.Fd()); err == nil {
			s.width = width
		} else {
			s.width = 80
		}
	}
	return s
}

func (s *screen) terminal() *packagesv1.Terminal {
	return &packagesv1.Terminal{Live: s.live, Width: int32(s.width)}
}

func (s *screen) clear() {
	if s.shown {
		fmt.Fprint(s.out, "\r\x1b[2K")
		s.shown = false
	}
}

// Marks of the tones a line is printed with
var marks = map[packagesv1.Tone]string{packagesv1.Tone_TONE_GOOD: "✓ ", packagesv1.Tone_TONE_WARN: "⚠ ", packagesv1.Tone_TONE_BAD: "✗ ",
	packagesv1.Tone_TONE_DIM: "  "}

func (s *screen) line(line *packagesv1.Line) {
	s.clear()
	fmt.Fprintln(s.out, marks[line.GetTone()]+line.GetText())
}

func (s *screen) status(text string) {
	if !s.live {
		return
	}
	if s.width > 1 {
		text = strs.Head(text, s.width-1)
	}
	fmt.Fprint(s.out, "\r\x1b[2K"+text)
	s.shown = text != ""
}

// Where the lines and statuses of a job go: the screen of a pm command, or the console of a feature's own command
type printer interface {
	line(line *packagesv1.Line)
	status(text string)
	clear()
}

// Follows a streamed job to its end, its lines and statuses printed as they come: whether it did all it was asked, and the failure it did
// not say as a line
func follow(p printer, receive func() (*packagesv1.Event, error)) (bool, string, error) {
	for {
		event, err := receive()
		if errors.Is(err, io.EOF) {
			p.clear()
			return false, "", errors.New("The server ended the job without saying how it went.")
		}
		if err != nil {
			p.clear()
			return false, "", err
		}
		switch kind := event.GetKind().(type) {
		case *packagesv1.Event_Line:
			p.line(kind.Line)
		case *packagesv1.Event_Status:
			p.status(kind.Status)
		case *packagesv1.Event_Done:
			p.clear()
			return kind.Done.GetOk(), kind.Done.GetError(), nil
		}
	}
}

// Runs a streamed job with its output on standard output, ending with status 1 when it did not do all it was asked; a failure it did not say
// goes to standard error
func streamed[S interface {
	Receive() (*packagesv1.Event, error)
	Close() error
}](cmd *cobra.Command, start func(t *packagesv1.Terminal) (S, error)) error {
	s := newScreen(cmd.OutOrStdout())
	stream, err := start(s.terminal())
	if err != nil {
		return err
	}
	defer stream.Close()
	ok, message, err := follow(s, stream.Receive)
	if err != nil {
		return err
	}
	if message != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), "✗ "+message)
	}
	if !ok {
		return exit(1)
	}
	return nil
}

// Lines of a job said on a console in their tones, its statuses left out
type console struct{ c *cli.Console }

func (o console) line(line *packagesv1.Line) {
	switch text := line.GetText(); line.GetTone() {
	case packagesv1.Tone_TONE_GOOD:
		o.c.Success(text)
	case packagesv1.Tone_TONE_WARN:
		o.c.Warning(text)
	case packagesv1.Tone_TONE_BAD:
		o.c.Failure(text)
	default:
		o.c.Info(text)
	}
}

func (console) status(string) {}

func (console) clear() {}

// Installs programs for a profile as Programs does, for a feature's own command, each line of the install said on its console in its tone
// as it comes; the error says why when they did not all install
func Install(c *cli.Console, service packagesv1connect.PackageServiceClient, profile string, names ...string) error {
	stream, err := service.Install(c.Context(), &packagesv1.InstallRequest{Profile: profile, Names: names})
	if err != nil {
		return err
	}
	defer stream.Close()
	ok, message, err := follow(console{c: c}, stream.Receive)
	switch {
	case err != nil:
		return err
	case message != "":
		return errors.New(message)
	case !ok:
		return errors.New(strs.And(names) + " did not install. The lines above say why.")
	}
	return nil
}

// Words a state of a program is printed as
var states = map[packagesv1.State]string{packagesv1.State_STATE_ABSENT: "not installed", packagesv1.State_STATE_OUTDATED: "outdated",
	packagesv1.State_STATE_BROKEN: "broken", packagesv1.State_STATE_UNSUPPORTED: "unavailable"}

func list(service packagesv1connect.PackageServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the programs and how each stands",
		Long:  "Lists every program icebath can install on this computer, under the feature that needs it, with how each stands.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			listed, err := service.List(cmd.Context(), &packagesv1.ListRequest{Profile: picked.Picked(cmd.Context())})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			feature := ""
			for _, p := range listed.GetPrograms() {
				if p.GetFeature() != feature {
					feature = p.GetFeature()
					fmt.Fprintln(out, feature)
				}
				state := states[p.GetState()]
				if state == "" {
					state = cmp.Or(p.GetVersion(), "installed")
				}
				fmt.Fprintf(out, "  %-24s %-14s %s\n", p.GetName(), state, p.GetAbout())
			}
			return nil
		},
	}
}

func install(service packagesv1connect.PackageServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:     "install [names...]",
		Short:   "Install programs, or the usual ones when you name none",
		Long:    "Installs the programs you name. With no names, install sets up every program icebath needs and the ones it installs by default.",
		Example: "  icebath pm install\n  icebath pm install chromium",
		RunE: func(cmd *cobra.Command, args []string) error {
			return streamed(cmd, func(t *packagesv1.Terminal) (packagesv1connect.PackageServiceInstallClientStream, error) {
				return service.Install(cmd.Context(), &packagesv1.InstallRequest{Profile: picked.Picked(cmd.Context()), Terminal: t, Names: args})
			})
		},
	}
}

func remove(service packagesv1connect.PackageServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "remove <names...>",
		Short: "Remove programs from the profile",
		Long: "Removes the programs you name from the profile. Its installs skip a program icebath installs by default once you remove it, until you " +
			"install it by name. What no other profile uses is deleted from this computer.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return streamed(cmd, func(t *packagesv1.Terminal) (packagesv1connect.PackageServiceRemoveClientStream, error) {
				return service.Remove(cmd.Context(), &packagesv1.RemoveRequest{Profile: picked.Picked(cmd.Context()), Terminal: t, Names: args})
			})
		},
	}
}

func check(service packagesv1connect.PackageServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "check [names...]",
		Short: "Check programs and repair what no longer works",
		Long: "Checks the programs you name, or every installed one, and installs again what lost its files, fails its checks or changed since " +
			"it installed.",
		Example: "  icebath pm check\n  icebath pm check chromium",
		RunE: func(cmd *cobra.Command, args []string) error {
			return streamed(cmd, func(t *packagesv1.Terminal) (packagesv1connect.PackageServiceCheckClientStream, error) {
				return service.Check(cmd.Context(), &packagesv1.CheckRequest{Profile: picked.Picked(cmd.Context()), Terminal: t, Names: args})
			})
		},
	}
}

func update(service packagesv1connect.PackageServiceClient) *cobra.Command {
	var look bool
	cmd := &cobra.Command{
		Use:   "update [names...]",
		Short: "Move programs to their newest versions",
		Long: "Moves the programs you name to the newest versions upstream offers and installs them. A program made of Python packages moves " +
			"to the newest packages it allows. With no names, update moves every program, installs again those built with older Python packages " +
			"than icebath pins, and updates the Python and Node packages the features of the profile installed. --check says what would change " +
			"and changes nothing.",
		Example: "  icebath pm update --check\n  icebath pm update chromium",
		RunE: func(cmd *cobra.Command, args []string) error {
			if look {
				return updates(cmd, service, args)
			}
			return streamed(cmd, func(t *packagesv1.Terminal) (packagesv1connect.PackageServiceUpdateClientStream, error) {
				return service.Update(cmd.Context(), &packagesv1.UpdateRequest{Profile: picked.Picked(cmd.Context()), Terminal: t, Names: args})
			})
		},
	}
	cmd.Flags().BoolVar(&look, "check", false, "Say what would change, changing nothing")
	return cmd
}

// Prints what an update would change
func updates(cmd *cobra.Command, service packagesv1connect.PackageServiceClient, names []string) error {
	plan, err := service.Updates(cmd.Context(), &packagesv1.UpdatesRequest{Profile: picked.Picked(cmd.Context()), Names: names})
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	nothing := true
	for _, p := range plan.GetPrograms() {
		nothing = false
		switch {
		case p.GetFailure() != "":
			fmt.Fprintf(out, "✗ %s: %s\n", p.GetName(), strs.Full(p.GetFailure()))
		case p.GetRebuilt():
			fmt.Fprintf(out, "  %s %s takes newer downloads\n", p.GetName(), p.GetNewest())
		default:
			fmt.Fprintf(out, "  %s %s → %s\n", p.GetName(), cmp.Or(p.GetPinned(), "none"), p.GetNewest())
		}
	}
	for _, group := range []struct {
		head  string
		names []string
	}{{"Reinstalls", plan.GetSets()}, {"Python", plan.GetEnvironments()}, {"Node", plan.GetNode()}} {
		if len(group.names) > 0 {
			nothing = false
			fmt.Fprintf(out, "  %s: %s\n", group.head, strings.Join(group.names, ", "))
		}
	}
	if nothing {
		fmt.Fprintln(out, "✓ Everything is up to date.")
	}
	return nil
}

func pin(service packagesv1connect.PackageServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "pin <name> [version]",
		Short: "Pin a program to a version",
		Long: "Pins a program to the version you give and installs it when it is installed. With no version, the program goes back to the one " +
			"this build of icebath pins, and a Python set to the packages it pins.",
		Example: "  icebath pm pin chromium 131.0.6778.85\n  icebath pm pin chromium",
		Args:    cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			request := &packagesv1.PinRequest{Profile: picked.Picked(cmd.Context()), Name: args[0]}
			if len(args) > 1 {
				request.Version = args[1]
			}
			return streamed(cmd, func(t *packagesv1.Terminal) (packagesv1connect.PackageServicePinClientStream, error) {
				request.Terminal = t
				return service.Pin(cmd.Context(), request)
			})
		},
	}
}

func clean(service packagesv1connect.PackageServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "clean",
		Short: "Delete downloads that nothing uses",
		Long:  "Deletes the downloaded files and old Python environments that no installed program uses, to free disk space.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return streamed(cmd, func(t *packagesv1.Terminal) (packagesv1connect.PackageServiceCleanClientStream, error) {
				return service.Clean(cmd.Context(), &packagesv1.CleanRequest{Profile: picked.Picked(cmd.Context()), Terminal: t})
			})
		},
	}
}

func env(service packagesv1connect.PackageServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "env [names...]",
		Short: "Print the environment variables of installed programs",
		Long:  "Prints, as JSON, the environment variables that let you run the installed programs you name, or all of them, outside icebath.",
		RunE: func(cmd *cobra.Command, args []string) error {
			response, err := service.Env(cmd.Context(), &packagesv1.EnvRequest{Names: args})
			if err != nil {
				return err
			}
			data, err := json.MarshalIndent(response.GetEnv(), "", "  ")
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(data))
			return nil
		},
	}
}

func history(service packagesv1connect.PackageServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "history",
		Short: "Print what the past installs, checks and updates of the profile did",
		Long:  "Prints what each past run of the profile did, newest first: each step, any warning or refusal, and how it ended.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			response, err := service.History(cmd.Context(), &packagesv1.HistoryRequest{Profile: picked.Picked(cmd.Context())})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(response.GetRuns()) == 0 {
				fmt.Fprintln(out, "Nothing has been installed, checked or updated yet.")
				return nil
			}
			for _, run := range response.GetRuns() {
				ended := "failed"
				switch {
				case run.GetFinished() == nil:
					ended = "did not finish"
				case run.GetOk():
					ended = "worked"
				}
				about := "every program"
				if names := run.GetNames(); len(names) > 0 {
					about = strs.And(names)
				}
				fmt.Fprintf(out, "%s %s of %s: %s\n", run.GetStarted().AsTime().Local().Format("2006-01-02 15:04"),
					strings.TrimPrefix(strings.ToLower(run.GetKind().String()), "kind_"), about, ended)
				for _, step := range run.GetSteps() {
					mark := "✓ "
					if !step.GetOk() {
						mark = "✗ "
					}
					fmt.Fprintf(out, "  %s%s: %s\n", mark, step.GetName(), step.GetDetail())
					if step.GetLog() != "" {
						fmt.Fprintf(out, "      %s\n", step.GetLog())
					}
				}
				for _, warning := range run.GetWarnings() {
					fmt.Fprintf(out, "  ⚠ %s\n", warning)
				}
				if run.GetRefusal() != "" {
					fmt.Fprintf(out, "  ✗ %s\n", run.GetRefusal())
				}
			}
			return nil
		},
	}
}
