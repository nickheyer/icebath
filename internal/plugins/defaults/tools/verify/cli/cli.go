package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/recipes"
	verifytools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/tools"
	verifyv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/verify/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/verify/v1/verifyv1connect"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
)

type commands struct{}

func Register(registry *cli.Registry) {
	registry.Register(commands{})
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := verifyv1connect.NewVerifyServiceClient(conn)
	request := &verifyv1.RunRequest{}
	var port int
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "verify [path]",
		GroupID: cli.GroupAbilities,
		Short:   "Detect and run project build and startup commands",
		Long: "Detects or loads (.icebath/environment.json) how a project is built, tested, and started, then runs bootstrap, build, and test " +
			"phases, starts the app until ready, and stops it. Use verify to check project health before or after changes.",
		Example: "  icebath verify\n  icebath verify ./api --phase build --phase test\n  icebath verify --detect-only --save",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := "."
			if len(args) > 0 {
				path = args[0]
			}
			for _, phase := range request.Phases {
				if !verifytools.IsStep(phase) {
					return &verifytools.NotStepError{Name: phase}
				}
			}
			folder, err := filepath.Abs(path)
			if err != nil {
				return err
			}
			request.Folder, request.Port = folder, int32(port)
			// Record verification evidence for the active session when invoked from within a session shell.
			request.Profile = client.WindowOf(cmd.Context()).Profile()
			if id, of := os.Getenv("ICEBATH_SESSION_ID"), os.Getenv("ICEBATH_SESSION_PROFILE"); id != "" && (request.Profile == "" || request.Profile == of) {
				request.SessionId, request.Profile = id, cmp.Or(request.Profile, of)
			}
			return run(cmd, service, request, asJSON)
		},
	}
	flags := cmd.Flags()
	flags.BoolVar(&request.DetectOnly, "detect-only", false, "Only print the recipe, without running anything")
	flags.BoolVar(&request.Save, "save", false, "Save the recipe as .icebath/environment.json in the project")
	flags.BoolVar(&request.SkipStart, "skip-start", false, "Run build and test phases without starting the app")
	flags.StringArrayVar(&request.Phases, "phase", nil, "Step to run: bootstrap, build, test or start, repeatable")
	flags.IntVar(&port, "port", 0, "Override the detected readiness check port")
	flags.Float64Var(&request.Timeout, "timeout", recipes.PhaseTimeout, "Time limit in seconds for each step")
	flags.Float64Var(&request.ReadyTimeout, "ready-timeout", recipes.ReadyTimeout, "Timeout in seconds for app readiness")
	flags.BoolVar(&asJSON, "json", false, "Print the result as JSON")
	return []*cobra.Command{cmd}
}

// run streams verification progress to stderr and prints the final report to stdout.
func run(cmd *cobra.Command, service verifyv1connect.VerifyServiceClient, request *verifyv1.RunRequest, asJSON bool) error {
	ctx := cmd.Context()
	out, errs := cmd.OutOrStdout(), cmd.ErrOrStderr()
	stream, err := service.Run(ctx, request)
	if err != nil {
		return failed(ctx, errs, out, request, err, asJSON)
	}
	defer stream.Close()
	var report *verifyv1.Report
	err = cli.Each(stream.Receive, func(event *verifyv1.RunEvent) error {
		switch kind := event.GetKind().(type) {
		case *verifyv1.RunEvent_Status:
			if !asJSON {
				fmt.Fprintln(errs, kind.Status+"...")
			}
		case *verifyv1.RunEvent_Report:
			report = kind.Report
		}
		return nil
	})
	switch {
	case err != nil:
		return failed(ctx, errs, out, request, err, asJSON)
	case report == nil:
		return errors.New("The server closed the stream without returning a verification report.")
	case asJSON:
		emit(out, document(report, request.GetDetectOnly()))
	case request.GetDetectOnly():
		recipe(out, report)
	default:
		text(out, report)
	}
	if !report.GetOk() {
		return cli.Exit(1)
	}
	return nil
}

// failed prints the error reason (or JSON error for --json) and exits with code 2 on invalid arguments or 1 otherwise.
func failed(ctx context.Context, errs, out io.Writer, request *verifyv1.RunRequest, err error, asJSON bool) error {
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument:
		fmt.Fprintln(errs, "✗ "+rpcerr.Reason(ctx, err))
		return cli.Exit(2)
	case connect.CodeFailedPrecondition:
		if asJSON {
			emit(out, map[string]any{"ok": false, "error": "no-recipe", "root": request.GetFolder()})
		} else {
			fmt.Fprintln(errs, "✗ "+rpcerr.Reason(ctx, err))
		}
		return cli.Exit(1)
	}
	fmt.Fprintln(errs, "✗ "+rpcerr.Reason(ctx, err))
	return cli.Exit(1)
}

// emit writes value as a single-line JSON object without HTML escaping.
func emit(w io.Writer, value any) {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	encoder.Encode(value)
}

// document builds the JSON output structure matching the verify_project tool schema.
func document(report *verifyv1.Report, detectOnly bool) any {
	r := report.GetRecipe()
	source := "detected"
	if r.GetManifest() {
		source = "manifest"
	}
	if detectOnly {
		// Match the manifest file schema.
		shown := &recipes.Recipe{Name: r.GetName(), Kind: r.GetKind(), Bootstrap: r.GetBootstrap(), Build: r.GetBuild(), Test: r.GetTest(),
			Start: r.GetStart(), Port: int(r.GetPort()), ReadinessPath: r.GetReadinessPath(), Evidence: r.GetEvidence()}
		return struct {
			Root   string          `json:"root"`
			Source string          `json:"source"`
			Saved  string          `json:"saved,omitempty"`
			Recipe *recipes.Recipe `json:"recipe"`
		}{report.GetRoot(), source, r.GetSaved(), shown}
	}
	// Reuse recipes types so CLI JSON output matches verify_project.
	phases := []*recipes.PhaseResult{}
	for _, p := range report.GetPhases() {
		phase := &recipes.PhaseResult{Phase: p.GetPhase(), Command: p.GetCommand(), Duration: p.GetSeconds(), Tail: p.GetTail(), TimedOut: p.GetTimedOut()}
		if p.ExitCode != nil {
			code := int(p.GetExitCode())
			phase.ExitCode = &code
		}
		phases = append(phases, phase)
	}
	var ready *recipes.Readiness
	if rd := report.GetReadiness(); rd != nil {
		ready = &recipes.Readiness{URL: rd.GetUrl(), Ready: rd.GetReady(), Duration: rd.GetSeconds(), Error: rd.GetError(), Tail: rd.GetTail()}
		if rd.Status != nil {
			status := int(rd.GetStatus())
			ready.Status = &status
		}
	}
	return struct {
		Root      string                 `json:"root"`
		Recipe    string                 `json:"recipe"`
		OK        bool                   `json:"ok"`
		Phases    []*recipes.PhaseResult `json:"phases"`
		Readiness *recipes.Readiness     `json:"readiness"`
		Source    string                 `json:"source"`
		Saved     string                 `json:"saved,omitempty"`
	}{report.GetRoot(), r.GetName(), report.GetOk(), phases, ready, source, r.GetSaved()}
}

// recipe prints the detected or saved project recipe in human-readable form.
func recipe(w io.Writer, report *verifyv1.Report) {
	r := report.GetRecipe()
	fmt.Fprintf(w, "%s.\n", verifytools.Described(r.GetName(), report.GetRoot(), r.GetManifest()))
	if saved := r.GetSaved(); saved != "" {
		fmt.Fprintf(w, "✓ Saved recipe to %s.\n", saved)
	}
	steps := [][2]string{}
	for _, step := range []struct {
		name     string
		commands []string
	}{{"bootstrap", r.GetBootstrap()}, {"build", r.GetBuild()}, {"test", r.GetTest()}} {
		for _, command := range step.commands {
			steps = append(steps, [2]string{verifytools.Word(step.name), command})
		}
	}
	if start := r.GetStart(); start != "" {
		steps = append(steps, [2]string{verifytools.Word("start"), start})
	}
	fmt.Fprintln(w)
	if len(steps) == 0 {
		fmt.Fprintln(w, "  No commands configured.")
	}
	for _, step := range steps {
		fmt.Fprintf(w, "  %-6s %s\n", step[0], step[1])
	}
	if port := r.GetPort(); port != 0 {
		fmt.Fprintf(w, "\nReadiness check: port %d, path %s.\n", port, cmp.Or(r.GetReadinessPath(), "/"))
	}
	if evidence := r.GetEvidence(); len(evidence) > 0 {
		fmt.Fprintln(w, "\nFound:")
		for _, line := range evidence {
			fmt.Fprintln(w, "  "+line)
		}
	}
}

// text prints the human-readable verification report and any failed output tails.
func text(w io.Writer, report *verifyv1.Report) {
	r := report.GetRecipe()
	fmt.Fprintf(w, "%s.\n", verifytools.Described(r.GetName(), report.GetRoot(), r.GetManifest()))
	if saved := r.GetSaved(); saved != "" {
		fmt.Fprintf(w, "✓ Saved recipe to %s.\n", saved)
	}
	fmt.Fprintln(w)
	var rows [][4]string
	for _, p := range report.GetPhases() {
		rows = append(rows, [4]string{verifytools.Word(p.GetPhase()), verifytools.Outcome(p.GetOk(), p.GetTimedOut()), verifytools.Took(p.GetSeconds()),
			p.GetCommand()})
	}
	ready := report.GetReadiness()
	if ready != nil {
		rows = append(rows, [4]string{verifytools.Word("start"), verifytools.Outcome(ready.GetReady(), false), verifytools.Took(ready.GetSeconds()),
			r.GetStart()})
	}
	if len(rows) == 0 {
		fmt.Fprintln(w, "  No step ran.")
	}
	widths := [3]int{}
	for _, row := range rows {
		for i := range widths {
			widths[i] = max(widths[i], utf8.RuneCountInString(row[i]))
		}
	}
	pad := func(text string, width int) string {
		return text + strings.Repeat(" ", width-utf8.RuneCountInString(text))
	}
	for _, row := range rows {
		fmt.Fprintf(w, "  %s  %s  %s  %s\n", pad(row[0], widths[0]), pad(row[1], widths[1]), pad(row[2], widths[2]), row[3])
	}
	if ready != nil {
		fmt.Fprintln(w, "\n"+verifytools.Answered(ready.GetUrl(), ready.GetReady(), ready.GetStatus(), ready.GetError()))
	}
	if report.GetOk() {
		fmt.Fprintln(w, "\n✓ Every step passed.")
	} else {
		fmt.Fprintln(w, "\n✗ Not every step passed.")
	}
	for _, p := range report.GetPhases() {
		if !p.GetOk() {
			fmt.Fprintf(w, "\nLast lines of %s, %s:\n%s\n", strings.ToLower(verifytools.Word(p.GetPhase())), p.GetCommand(),
				strings.TrimRightFunc(p.GetTail(), unicode.IsSpace))
		}
	}
	if ready != nil && !ready.GetReady() && ready.GetTail() != "" {
		fmt.Fprintf(w, "\nLast lines of the app:\n%s\n", strings.TrimRightFunc(ready.GetTail(), unicode.IsSpace))
	}
}
