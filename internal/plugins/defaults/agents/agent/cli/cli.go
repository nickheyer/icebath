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
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/launch"
	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	agentusage "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/usage"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Session source names for one-shot and CLI query runs.
const (
	oneshotSource = "oneshot"
	querySource   = "cli"
)

// CLI exit codes: 130 interrupted, 2 failed or step-limited one-shot, 1 failed or empty query, 3 waiting for input.
const (
	exitInterrupted = 130
	exitFailed      = 2
	exitEmpty       = 1
	exitDetached    = 3
)

// waitingAnswer is printed when a headless run pauses on an interactive prompt.
const waitingAnswer = "The agent is waiting for an answer that this run cannot provide. Open the session in icebath to reply and continue."

// streamOutputCap caps tool output length in stream-json events.
const streamOutputCap = 5000

// exit carries a process exit code after output has been written.
type exit struct{ code int }

// Error returns "" because the exit message was already printed.
func (e exit) Error() string { return "" }
func (e exit) ExitCode() int { return e.code }

type commands struct {
	// launch provides global launch flags (such as -w) and lifecycle wrappers.
	launch *launch.Registry
	// asked tracks touched sessions so their end hooks run at shutdown.
	asked *agentlaunch.Asked
}

func Register(registry *cli.Registry, launches *launch.Registry, asked *agentlaunch.Asked) {
	registry.Register(commands{launch: launches, asked: asked})
}

func (c commands) Commands(conn *connect.Client) []*cobra.Command {
	return []*cobra.Command{c.chat(conn)}
}

// options stores CLI flags for a chat run.
type options struct {
	query, queryFile, oneshot, usageFile, format, image string
	model, provider, reasoning, resume, continued, in   string
	source                                              string
	quiet, verbose, yolo, create, listTools, listSets   bool
	// Per-run overrides beyond profile settings.
	skills                                           []string
	maxTurns                                         int
	runBudget                                        float64
	safeMode, ignoreConfig, ignoreRules, passSession bool
}

func (c commands) chat(conn *connect.Client) *cobra.Command {
	var o options
	launchFlags := map[string]*bool{}
	launchValues := map[string]*[]string{}
	cmd := &cobra.Command{
		Use:     "chat",
		GroupID: cli.GroupSessions,
		Short:   "Send the agent one message and print the reply",
		Long: "Sends one message to the agent and streams the reply. This is a single-question run: it starts a new session, or " +
			"resumes one with -c or -r, and ends when the reply is done. The message comes from -q, -z, --query-file or standard input. " +
			"-z prints only the final reply and runs every command without asking.\n\n" +
			"--safe-mode leaves out your settings file, rule files such as AGENTS.md, memory and MCP servers, so you can tell whether a " +
			"problem comes from your setup. Without --max-turns, the agent takes as many steps as your settings allow. --run-budget gives " +
			"each reply a time limit in seconds, and the agent is asked once to wrap up when 80% of it has passed.",
		Example: "  icebath chat -q \"What does this project do?\"\n  icebath chat -c --query-file notes.md\n  git diff | icebath chat --quiet\n" +
			"  icebath -z \"Write a commit message for the staged changes\"",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			given := launch.Given{}
			for name, values := range launch.From(cmd.Context()) {
				given[name] = values
			}
			for name, on := range launchFlags {
				if *on {
					given = given.With(name)
				}
			}
			for name, values := range launchValues {
				if len(*values) > 0 {
					given = given.With(name, *values...)
				}
			}
			// Propagate launch flags passed before the subcommand.
			o.safeMode = o.safeMode || given.Has("--safe-mode") || config.Yes(os.Getenv("ICEBATH_SAFE_MODE"))
			o.ignoreConfig = o.ignoreConfig || given.Has("--ignore-user-config") || config.Yes(os.Getenv("ICEBATH_IGNORE_USER_CONFIG"))
			o.ignoreRules = o.ignoreRules || given.Has("--ignore-rules")
			o.passSession = o.passSession || given.Has("--pass-session-id")
			o.skills = append(given.Values("-s"), o.skills...)
			// Pass --safe-mode and --ignore-user-config into launch wrappers so hooks and config consent are skipped too.
			if o.safeMode && !given.Has("--safe-mode") {
				given = given.With("--safe-mode")
			}
			if o.ignoreConfig && !given.Has("--ignore-user-config") {
				given = given.With("--ignore-user-config")
			}
			return c.around(cmd, conn, o, given)
		},
	}
	flags := cmd.Flags()
	flags.StringVarP(&o.query, "query", "q", "", "Message to send")
	flags.StringVar(&o.queryFile, "query-file", "", "File to read the message from, - for standard input")
	flags.StringVarP(&o.oneshot, "oneshot", "z", "", "Message to send, printing only the final reply and never asking first")
	flags.StringVar(&o.usageFile, "usage-file", "", "File to write a JSON report of the tokens used to, even when the run fails")
	flags.StringVar(&o.format, "format", "text", "Output format: text, or stream-json for one JSON event per line")
	flags.BoolVarP(&o.quiet, "quiet", "Q", false, "Print only the reply, without the message, tool lines or streaming")
	flags.BoolVarP(&o.verbose, "verbose", "v", false, "Also print tool results and the agent's notices")
	flags.StringVar(&o.image, "image", "", "Image file to attach to the message")
	flags.StringVarP(&o.model, "model", "m", "", "Model to use for this run")
	flags.StringVar(&o.provider, "provider", "", "Provider to use for this run, by its name in the profile")
	flags.StringVar(&o.reasoning, "reasoning", "", "Reasoning effort for this run, such as low or high")
	flags.StringVarP(&o.resume, "resume", "r", "", "Session to resume by id, start of an id or title, or latest for the newest")
	flags.StringVarP(&o.continued, "continue", "c", "", "Resume the newest session in this folder, or the session titled NAME")
	flags.Lookup("continue").NoOptDefVal = " "
	flags.BoolVar(&o.create, "create-if-missing", false, "With -c NAME, start a session with that title when none has it")
	flags.StringVar(&o.in, "in", "", "Folder to work in, which also decides the sessions that -c and -r find")
	flags.StringVar(&o.source, "source", "", "Source label for the session (tool hides it from lists)")
	flags.BoolVar(&o.yolo, "yolo", false, "Run every command without asking")
	flags.BoolVar(&o.listTools, "list-tools", false, "Print the tools available to a session, then exit")
	flags.BoolVar(&o.listSets, "list-toolsets", false, "Print the groups of tools a session would have, then exit")
	flags.StringArrayVarP(&o.skills, "skills", "s", nil, "Skills to load at the start, repeatable or separated by commas")
	flags.IntVar(&o.maxTurns, "max-turns", 0, "Step limit for one reply, 0 for no limit")
	flags.Float64Var(&o.runBudget, "run-budget", 0, "Time limit in seconds for each reply, with a warning to the agent at 80%")
	flags.BoolVar(&o.passSession, "pass-session-id", false, "Put the session id in the agent's system prompt")
	flags.BoolVar(&o.ignoreConfig, "ignore-user-config", false, "Use the default settings instead of the settings file, keys file still read")
	flags.BoolVar(&o.ignoreRules, "ignore-rules", false, "Leave out rule files such as AGENTS.md, memory and preloaded skills")
	flags.BoolVar(&o.safeMode, "safe-mode", false, "Leave out every customization, to find out whether your setup causes a problem")
	for _, flag := range c.launch.Flags() {
		long, short := "", ""
		for _, name := range flag.Names {
			switch {
			case strings.HasPrefix(name, "--"):
				long = cmp.Or(long, strings.TrimPrefix(name, "--"))
			case strings.HasPrefix(name, "-"):
				short = cmp.Or(short, strings.TrimPrefix(name, "-"))
			}
		}
		switch {
		case long == "" || flags.Lookup(long) != nil:
		case flag.Value != "":
			launchValues[flag.Names[0]] = flags.StringArrayP(long, short, nil, flag.Help)
		default:
			launchFlags[flag.Names[0]] = flags.BoolP(long, short, false, flag.Help)
		}
	}
	return cmd
}

// around runs the session inside launch wrappers (such as -w worktrees), redirecting stdout to stderr for structured or one-shot runs.
func (c commands) around(cmd *cobra.Command, conn *connect.Client, o options, given launch.Given) error {
	ctx := cmd.Context()
	if given.Has("-w") && o.in != "" {
		// Create the worktree from the --in repository without changing this process's working directory.
		dir, err := folder(ctx, o.in)
		if err != nil {
			return err
		}
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			if err == nil {
				err = fmt.Errorf("%s is not a folder", dir)
			}
			return fmt.Errorf("cannot open --in folder %s: %s", o.in, agentprompt.Cause(err, "open"))
		}
		ctx = launch.WithFolder(ctx, dir)
		o.in = ""
	}
	cmd.SetOut(cmd.OutOrStdout())
	if o.format == "stream-json" || o.oneshot != "" {
		stdout := os.Stdout
		os.Stdout = os.Stderr
		defer func() { os.Stdout = stdout }()
	}
	return c.launch.Around(ctx, conn, given, func(ctx context.Context) error {
		return run(ctx, conn, cmd, o, given, c.asked)
	})
}

func run(ctx context.Context, conn *connect.Client, cmd *cobra.Command, o options, given launch.Given, asked *agentlaunch.Asked) error {
	if o.listTools || o.listSets {
		return list(ctx, conn, cmd.OutOrStdout(), o.listSets)
	}
	if o.format != "text" && o.format != "stream-json" {
		return exit{code: exitFailed}.with(cmd, "✗ --format must be text or stream-json.")
	}
	if (o.safeMode || o.ignoreConfig) && o.model == "" && o.resume == "" && o.continued == "" {
		return exit{code: exitEmpty}.with(cmd, "✗ --safe-mode and --ignore-user-config skip your settings file (as do ICEBATH_SAFE_MODE and "+
			"ICEBATH_IGNORE_USER_CONFIG), so no model is configured. Set a model with --model, such as:\n"+
			"  icebath chat --safe-mode --provider <provider id> --model <model id> -q \"hello\"")
	}
	if o.safeMode {
		// Disable customizations (including in-process MCP servers) in safe mode.
		os.Setenv("ICEBATH_SAFE_MODE", "1")
		os.Setenv("ICEBATH_IGNORE_USER_CONFIG", "1")
		os.Setenv("ICEBATH_IGNORE_RULES", "1")
	} else if o.ignoreConfig {
		os.Setenv("ICEBATH_IGNORE_USER_CONFIG", "1")
	}
	query, err := o.text(cmd)
	if err != nil {
		return err
	}
	if o.format == "stream-json" {
		o.quiet = true
	}
	dir, err := folder(ctx, o.in)
	if err != nil {
		return err
	}
	service := sessionsv1connect.NewSessionServiceClient(conn)
	agents := agentv1connect.NewAgentServiceClient(conn)
	session, err := o.session(ctx, service, dir)
	if err != nil {
		return err
	}
	asked.Hold(session.GetId(), session.GetProfile())
	r := &runner{o: o, agents: agents, sessions: service, id: session.GetId(), out: cmd.OutOrStdout(), errs: cmd.ErrOrStderr(), started: time.Now(),
		launch: o.launch(cmd, given), asked: asked}
	// Configure reply formatting from the profile's CLI settings.
	r.print = printing(ctx, conn, session.GetProfile(), r.out, r.errs)
	r.profile.Store(new(session.GetProfile()))
	r.current.Store(new(session.GetId()))
	return r.run(ctx, conn, query)
}

// launch builds per-run overrides from the active CLI flags.
func (o *options) launch(cmd *cobra.Command, given launch.Given) *agentv1.Launch {
	l := &agentv1.Launch{Skills: o.skills}
	if cmd.Flags().Changed("max-turns") {
		l.MaxTurns = new(int32(o.maxTurns))
	}
	if o.runBudget != 0 {
		l.RunBudget = new(o.runBudget)
	}
	flags := []struct {
		on  bool
		set **bool
	}{{o.passSession, &l.PassSessionId}, {o.ignoreRules, &l.IgnoreRules}, {o.ignoreConfig, &l.IgnoreUserConfig}, {o.safeMode, &l.SafeMode},
		{given.Has("--checkpoints"), &l.Checkpoints}}
	for _, flag := range flags {
		if flag.on {
			*flag.set = new(true)
		}
	}
	return l
}

// text reads the prompt from -z, -q, --query-file, or piped stdin, rejecting conflicting or empty inputs.
func (o *options) text(cmd *cobra.Command) (string, error) {
	query := cmp.Or(o.oneshot, o.query)
	if o.oneshot != "" && o.query != "" {
		return "", exit{code: exitFailed}.with(cmd, "✗ Pass the message with -z or -q, not both.")
	}
	if o.queryFile != "" {
		if query != "" {
			return "", exit{code: exitFailed}.with(cmd, "✗ Pass the message with -q, -z, or --query-file, not more than one.")
		}
		var raw []byte
		var err error
		if o.queryFile == "-" {
			raw, err = io.ReadAll(os.Stdin)
		} else {
			raw, err = os.ReadFile(o.queryFile)
		}
		if err != nil {
			return "", exit{code: exitFailed}.with(cmd, fmt.Sprintf("✗ Cannot read --query-file %s: %s", o.queryFile, agentprompt.Cause(err, "read")))
		}
		query = strings.TrimPrefix(strings.ToValidUTF8(string(raw), "\uFFFD"), "\ufeff")
		if strings.TrimSpace(query) == "" {
			return "", exit{code: exitFailed}.with(cmd, fmt.Sprintf("✗ --query-file %s is empty.", o.queryFile))
		}
	}
	if query == "" {
		if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice == 0 {
			raw, err := io.ReadAll(os.Stdin)
			if err != nil {
				return "", err
			}
			query = string(raw)
		}
	}
	if strings.TrimSpace(query) == "" && o.image == "" {
		return "", exit{code: exitFailed}.with(cmd, "✗ Provide a message with -q, -z, --query-file, or piped stdin.")
	}
	if o.image != "" {
		path, err := filepath.Abs(o.image)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(path); err != nil {
			return "", exit{code: exitFailed}.with(cmd, fmt.Sprintf("✗ Cannot read --image %s: %s", o.image, agentprompt.Cause(err, "read")))
		}
		query = strings.TrimSpace(query + "\n\n" + "Look at the image " + path)
	}
	return query, nil
}

// with prints a sanitized message to stderr and returns e.
func (e exit) with(cmd *cobra.Command, message string) error {
	fmt.Fprintln(cmd.ErrOrStderr(), drawable(message))
	return e
}

// folder resolves the working directory from --in, launch overrides (such as -w), or the current working directory.
func folder(ctx context.Context, in string) (string, error) {
	if in == "" {
		if dir := launch.Folder(ctx); dir != "" {
			return dir, nil
		}
		return os.Getwd()
	}
	dir, err := filepath.Abs(in)
	if err != nil {
		return "", err
	}
	if !fsx.IsDir(dir) {
		return "", fmt.Errorf("%s is not a folder. Pass an existing folder to --in.", in)
	}
	return dir, nil
}

// surface returns the session source label (--source, oneshot, or cli).
func (o *options) surface() string {
	switch {
	case o.source != "":
		return o.source
	case o.oneshot != "":
		return oneshotSource
	}
	return querySource
}

// session resolves a resumed session or creates a new one in dir.
func (o *options) session(ctx context.Context, service sessionsv1connect.SessionServiceClient, dir string) (*sessionsv1.Session, error) {
	source := o.surface()
	ref := o.resume
	title := strings.TrimSpace(o.continued)
	switch {
	case ref == "latest" || o.continued != "" && title == "":
		listed, err := service.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Limit: 1, Workspace: dir}})
		if err != nil {
			return nil, err
		}
		if len(listed.GetSessions()) == 0 {
			return nil, errors.New("No session found in this folder to continue. Omit -c and -r to start a new session.")
		}
		ref = listed.GetSessions()[0].GetId()
	case title != "":
		ref = title
	}
	if ref != "" {
		found, err := service.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: ref, Tip: true})
		if err == nil {
			return found.GetSession(), nil
		}
		if !o.create || title == "" {
			return nil, err
		}
	}
	made, err := service.Create(ctx, &sessionsv1.CreateRequest{Directory: dir, Source: source, Title: title})
	if err != nil {
		return nil, sessions.Tell(lang.Of(ctx), err, nil)
	}
	return made.GetSession(), nil
}

// list prints available tools and their toolsets.
func list(ctx context.Context, conn *connect.Client, out io.Writer, sets bool) error {
	listed, err := toolsv1connect.NewToolServiceClient(conn).List(ctx, &toolsv1.ListRequest{})
	if err != nil {
		return err
	}
	byset := map[string][]string{}
	for _, tool := range listed.GetTools() {
		if tool.GetAvailable() && !tool.GetDisabled() {
			byset[tool.GetToolset()] = append(byset[tool.GetToolset()], tool.GetName())
		}
	}
	names := make([]string, 0, len(byset))
	for name := range byset {
		names = append(names, name)
	}
	sort.Strings(names)
	// Sanitize MCP-provided tool and toolset names onto single lines.
	for _, set := range names {
		if sets {
			fmt.Fprintf(out, "%s\t%s\n", plain(set), strs.Count(len(byset[set]), "tool"))
			continue
		}
		sort.Strings(byset[set])
		for _, tool := range byset[set] {
			fmt.Fprintf(out, "%s\t%s\n", plain(tool), plain(set))
		}
	}
	return nil
}

// runner executes a single CLI chat query and formats its output until the turn ends.
type runner struct {
	o        options
	agents   agentv1connect.AgentServiceClient
	sessions sessionsv1connect.SessionServiceClient
	id       string
	out      io.Writer
	errs     io.Writer
	started  time.Time
	// Pre-run message count, latest reply text, failure message, and stop flag.
	before  int
	reply   string
	failure string
	stopped bool
	// Words of a stop icebath made by stopping itself, which say what to do next.
	halted string
	tools  map[string]time.Time
	model  string
	// Exit status and failure card for the latest completed turn (or pending before the turn ends).
	exit    string
	card    *agentv1.Failure
	telling string
	carded  *agentv1.Failure
	// Per-run launch overrides sent with the query.
	launch *agentv1.Launch
	// Current profile, session ID (updated across compactions), and hard-stop flag watched by interrupt.
	profile atomic.Pointer[string]
	current atomic.Pointer[string]
	cut     atomic.Bool
	// Reason the run detached for interactive input, or "" if not detached.
	detached string
	// streamed records whether reply chunks streamed since the last message, and cr tracks trailing CR across chunks.
	streamed bool
	cr       bool
	// Pre-run main-loop and helper-task usage for the starting session, subtracted from final totals.
	spent   *sessionsv1.Usage
	helped  map[string]*sessionsv1.Usage
	spentOn string
	// Session tracker used to run end hooks on shutdown.
	asked *agentlaunch.Asked
	// Reply and tool formatter (printed.go).
	print *printer
}

func (r *runner) run(parent context.Context, conn *connect.Client, query string) error {
	// Stop the active turn on the first signal, allowing signal grace before canceling the context.
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	defer cancel()
	go r.interrupt(parent, ctx, cancel, conn)
	err := r.ask(parent, ctx, conn, query)
	if err != nil && !r.cut.Load() {
		return err
	}
	done := r.finish(ctx)
	r.ended(ctx)
	return done
}

// ended ends the run's session when the server of this command stops with it, and prints what the end hooks say to standard
// error, because standard output is the answer. A run attached to another icebath tells that server it is done with the session,
// which the server ends when nobody else is in it, and a run that detached leaves its session waiting for input.
func (r *runner) ended(ctx context.Context) {
	if r.detached != "" {
		return
	}
	id := r.id
	if current := r.current.Load(); current != nil && *current != "" {
		id = *current
	}
	if !cli.OwnServer(ctx) {
		if _, err := r.agents.Leave(context.WithoutCancel(ctx), &agentv1.LeaveRequest{SessionId: id, Profile: r.on(),
			Reason: agentlaunch.CloseReason}); err != nil {
			log.Debug().Str("session", id).Err(err).Msg("Could not tell the server this command is done with the session")
		}
		return
	}
	response, err := r.agents.Finalize(context.WithoutCancel(ctx), &agentv1.FinalizeRequest{SessionIds: []string{id}, Reason: "shutdown",
		Profile: r.on()})
	if err != nil {
		return
	}
	for _, message := range response.GetMessages() {
		fmt.Fprintln(r.errs, drawable(message))
	}
}

// ask opens the watch stream, configures the session, sends the query, and follows events to completion.
func (r *runner) ask(parent, ctx context.Context, conn *connect.Client, query string) error {
	stream, err := r.agents.Watch(ctx, &agentv1.WatchRequest{SessionId: r.id, Profile: r.on()})
	if err != nil {
		return err
	}
	defer stream.Close()
	// Wait for the initial state event before sending so no turn events are missed.
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	r.model = first.GetState().GetModel()
	got, err := r.sessions.Get(ctx, &sessionsv1.GetRequest{Id: r.id, Profile: r.on()})
	if err != nil {
		return err
	}
	r.before, r.spent, r.helped, r.spentOn = len(got.GetMessages()), got.GetSession().GetUsage(), got.GetSession().GetHelpers(), r.id
	r.profile.Store(new(got.GetSession().GetProfile()))
	// Persist requested model and effort on the session, matching the This session screen.
	if err := r.hold(ctx); err != nil {
		return err
	}
	env, host := shell(ctx, conn, got.GetSession().GetProfile())
	if r.o.format == "stream-json" {
		r.emit(map[string]any{"type": "system", "subtype": "init", "model": cmp.Or(r.o.model, got.GetSession().GetModel(), r.model), "session_id": r.id})
	} else if !r.o.quiet && r.o.oneshot == "" {
		r.echo(query)
	}
	if parent.Err() != nil {
		// Interrupted before sending.
		r.cut.Store(true)
		return parent.Err()
	}
	// Mark runs spawned from an icebath terminal tool so their prompts are not attributed to a human.
	launched := terminal.Launched(os.LookupEnv)
	// A one-shot run approves the prompts of its own turn only. The message names the command line as its client whatever source
	// label the session was made with, because the label only files the session in lists.
	oneshot := r.o.oneshot != ""
	surface := querySource
	if oneshot {
		surface = oneshotSource
	}
	if _, err := sessions.Resend(ctx, nil, sessions.Reread(r.sessions, r.id, r.on()),
		func(ctx context.Context, _ *sessionsv1.Session) (*agentv1.SendResponse, error) {
			return r.agents.Send(ctx, &agentv1.SendRequest{SessionId: r.id, Text: query, ClientEnv: env, ClientHost: host,
				Yolo: r.o.yolo, Unattended: oneshot, Launch: r.launch, Finite: true, Launched: launched, Profile: r.on(), Surface: surface})
		}); err != nil {
		return sessions.Tell(lang.Of(ctx), err, nil)
	}
	return r.follow(stream)
}

// interrupt stops the active turn on parent cancellation and forces exit after the signal grace period.
func (r *runner) interrupt(parent, ctx context.Context, cancel context.CancelFunc, conn *connect.Client) {
	select {
	case <-ctx.Done():
		return
	case <-parent.Done():
	}
	r.agents.Stop(ctx, &agentv1.StopRequest{SessionId: *r.current.Load(), Profile: r.on()})
	select {
	case <-ctx.Done():
	case <-time.After(graceOf(ctx, configv1connect.NewConfigServiceClient(conn), r.on())):
		r.cut.Store(true)
		cancel()
	}
}

// graceOf reads the evaluated signal grace duration from settings, returning 0 if unavailable.
func graceOf(ctx context.Context, settings configv1connect.ConfigServiceClient, profile string) time.Duration {
	setting, err := settings.Value(ctx, &configv1.ValueRequest{Key: launchconfig.SignalGrace, Profile: profile, Raw: true})
	if err != nil || !setting.GetFound() {
		return 0
	}
	var value any
	yaml.Unmarshal([]byte(setting.GetJson()), &value)
	grace, _ := config.Length(value, time.Second)
	return grace
}

// hold applies CLI model, provider, and reasoning effort overrides to the session.
func (r *runner) hold(ctx context.Context) error {
	read := sessions.Reread(r.sessions, r.id, r.on())
	if r.o.model != "" || r.o.provider != "" {
		// Reject models with guard warnings since this headless run cannot answer prompts.
		if _, err := sessions.Resend(ctx, nil, read, func(ctx context.Context, _ *sessionsv1.Session) (*agentv1.SetModelResponse, error) {
			return r.agents.SetModel(ctx, &agentv1.SetModelRequest{SessionId: r.id, Provider: r.o.provider, Model: r.o.model, Profile: r.on(),
				Unattended: true})
		}); err != nil {
			return sessions.Tell(lang.Of(ctx), err, nil)
		}
	}
	if r.o.reasoning != "" {
		if _, err := sessions.Resend(ctx, nil, read, func(ctx context.Context, _ *sessionsv1.Session) (*agentv1.SetEffortResponse, error) {
			return r.agents.SetEffort(ctx, &agentv1.SetEffortRequest{SessionId: r.id, Effort: r.o.reasoning, Profile: r.on()})
		}); err != nil {
			return sessions.Tell(lang.Of(ctx), err, nil)
		}
	}
	return nil
}

// follow consumes watch events and prints output until the turn ends.
func (r *runner) follow(stream agentv1connect.AgentServiceWatchClientStream) error {
	started := false
	seen := 0
	for {
		event, err := stream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("Connection to icebath closed before the reply finished.")
			}
			return err
		}
		switch e := event.GetEvent().(type) {
		case *agentv1.WatchResponse_State:
			r.model = e.State.GetModel()
		case *agentv1.WatchResponse_Busy:
			if e.Busy {
				started = true
			} else if started {
				return nil
			}
		case *agentv1.WatchResponse_Delta:
			if !started {
				continue
			}
			r.delta(e.Delta.GetText())
		case *agentv1.WatchResponse_Notice:
			if !started {
				continue
			}
			r.notice(e.Notice)
		case *agentv1.WatchResponse_Stopped:
			if !started {
				continue
			}
			r.stopped = true
			switch e.Stopped.GetCause() {
			case agentv1.StopCause_STOP_CAUSE_SHUTDOWN, agentv1.StopCause_STOP_CAUSE_RESTART:
				r.halted = e.Stopped.GetNotice()
			}
		case *agentv1.WatchResponse_Message:
			if seen++; seen <= r.before || !started {
				continue
			}
			r.message(e.Message)
		case *agentv1.WatchResponse_Subagent:
			if started {
				r.subagent(e.Subagent)
			}
		case *agentv1.WatchResponse_Failure:
			if started {
				r.carded = e.Failure
			}
		case *agentv1.WatchResponse_Turn:
			// Record the turn exit status and any failure accumulated since the prior turn.
			if started {
				r.exit, r.failure, r.card = e.Turn.GetExit(), r.telling, r.carded
				r.telling, r.carded = "", nil
			}
		case *agentv1.WatchResponse_Continued:
			// Follow the session ID across context-compression continuations.
			if e.Continued != "" && e.Continued != r.id {
				r.id = e.Continued
				r.current.Store(new(r.id))
				r.asked.Hold(r.id, r.on())
			}
		case *agentv1.WatchResponse_Approvals:
			// Detach when the turn pauses for interactive approval or questions.
			if started && len(e.Approvals.GetPending()) > 0 {
				r.detached = waitingAnswer
				return nil
			}
		case *agentv1.WatchResponse_Questions:
			if started && len(e.Questions.GetQuestions()) > 0 {
				r.detached = waitingAnswer
				return nil
			}
		}
	}
}

// echo prints the sanitized query before the reply.
func (r *runner) echo(query string) {
	fmt.Fprintln(r.out, "Message: "+r.onScreen(query))
}

// delta emits a streamed reply chunk as stream-json or formatted terminal text.
func (r *runner) delta(text string) {
	r.streamed = r.streamed || text != ""
	if r.o.format == "stream-json" && text != "" {
		r.emit(map[string]any{"type": "text", "text": text})
	} else if !r.o.quiet && r.o.oneshot == "" {
		r.print.grew(r.piece(text))
	}
}

// notice records turn failure notices and prints other notices to stderr when verbose.
func (r *runner) notice(text string) {
	switch {
	case strings.HasPrefix(text, agentlaunch.Failed):
		r.telling = strings.TrimPrefix(text, agentlaunch.Failed)
	case r.o.verbose:
		fmt.Fprintln(r.errs, drawable(text))
	}
}

// onScreen sanitizes reply text for terminal output while passing piped output verbatim.
func (r *runner) onScreen(text string) string {
	if r.print == nil || !r.print.terminal {
		return text
	}
	return drawable(text)
}

// piece sanitizes streamed chunks for terminal output and coalesces split CR+LF sequences.
func (r *runner) piece(text string) string {
	if r.print == nil || !r.print.terminal {
		return text
	}
	if r.cr {
		text = strings.TrimPrefix(text, "\n")
	}
	r.cr = strings.HasSuffix(text, "\r")
	return drawable(text)
}

// subagent prints sanitized subagent progress, tool calls, and failure lines.
func (r *runner) subagent(event *agentv1.Subagent) {
	if r.o.format == "stream-json" {
		r.emit(map[string]any{"type": "subagent", "event": event.GetKind(), "subagent_id": event.GetId(), "parent_id": event.GetParentId(),
			"depth": event.GetDepth(), "task_index": event.GetTaskIndex(), "task_count": event.GetTaskCount(), "goal": event.GetGoal(),
			"tool": event.GetTool(), "text": event.GetText(), "status": event.GetStatus(), "duration_seconds": event.GetDurationSeconds()})
		return
	}
	if r.o.quiet || r.o.oneshot != "" {
		return
	}
	prefix := ""
	if event.GetTaskCount() > 1 {
		prefix = fmt.Sprintf("[%d/%d] ", event.GetTaskIndex()+1, event.GetTaskCount())
	}
	line := ""
	switch event.GetKind() {
	case "thinking":
		if text := plain(event.GetText()); text != "" {
			line = "Thinking: “" + strs.Fit(text, 56, "...") + "”"
		}
	case "tool":
		line = "Tool: " + plain(event.GetTool())
		if preview := plain(event.GetPreview()); preview != "" {
			line += "  “" + strs.Fit(preview, 36, "...") + "”"
		}
	case "complete":
		switch event.GetStatus() {
		case "failed", "error", "timeout":
			line = failureLine(event)
		}
	}
	if line != "" {
		fmt.Fprintln(r.errs, " "+prefix+"├─ "+line)
	}
}

// failureLine formats a sanitized single-line error message for a failed or timed-out subagent.
func failureLine(event *agentv1.Subagent) string {
	goal := strs.Fit(plain(event.GetGoal()), 60, "...")
	who := "A subagent"
	if goal != "" {
		who = "The subagent working on “" + goal + "”"
	}
	after := ""
	if seconds := event.GetDurationSeconds(); seconds > 0 {
		after = " after " + strs.About(time.Duration(seconds*float64(time.Second)))
	}
	if event.GetStatus() == "timeout" {
		return fmt.Sprintf("⚠ %s stopped%s before finishing; the agent is continuing without it. Ask the agent to retry, or raise "+
			"Idle under Subagents in /settings if such tasks take longer.", who, after)
	}
	line := "⚠ " + who + " failed" + after
	subagent := "the subagent"
	if reason := agentfailure.Gloss(event.GetFailureReason(), subagent, subagent+"'s"); reason != "" {
		line += " because " + reason + "."
	} else if reason = strs.Clip(cmp.Or(plain(event.GetSummary()), plain(event.GetText())), 200); reason != "" {
		line += ": " + strs.Sentence(reason)
	} else {
		line += "."
	}
	return line + " See /agents for details, or ask the agent to try again with a smaller task."
}

// message handles assistant replies, tool calls, and tool results in the configured output format.
func (r *runner) message(m *sessionsv1.Message) {
	switch m.GetRole() {
	case sessionsv1.Role_ROLE_ASSISTANT:
		if text := strings.TrimSpace(m.GetText()); text != "" {
			r.reply = text
		}
		// Print non-streamed replies (e.g., hook-replaced responses) using r.print.whole.
		whole := !r.streamed && m.GetText() != ""
		r.streamed = false
		switch {
		case whole && r.o.format == "stream-json":
			r.emit(map[string]any{"type": "text", "text": m.GetText()})
		case whole && !r.o.quiet && r.o.oneshot == "":
			r.print.whole(r.onScreen(m.GetText()))
		case !r.o.quiet && r.o.oneshot == "" && m.GetText() != "":
			r.print.ended()
		}
		for _, call := range m.GetToolCalls() {
			// Display calls routed through tool search under the target tool's name.
			call = tools.Shown(call)
			if r.tools == nil {
				r.tools = map[string]time.Time{}
			}
			r.tools[call.GetId()] = time.Now()
			switch {
			case r.o.format == "stream-json":
				var input any
				json.Unmarshal([]byte(cmp.Or(call.GetShown(), call.GetArguments())), &input)
				r.emit(map[string]any{"type": "tool_use", "name": call.GetName(), "tool_call_id": call.GetId(), "input": input})
			case !r.o.quiet && r.o.oneshot == "":
				// Sanitize model-provided tool names and arguments onto single lines.
				r.print.tool(plain(call.GetName()), plain(cmp.Or(call.GetShown(), call.GetArguments())))
			}
		}
	case sessionsv1.Role_ROLE_TOOL:
		took := time.Duration(0)
		if at, ok := r.tools[m.GetToolCallId()]; ok {
			took = time.Since(at)
		}
		switch {
		case r.o.format == "stream-json":
			r.emit(map[string]any{"type": "tool_result", "name": m.GetToolName(), "tool_call_id": m.GetToolCallId(), "output": strs.Clip(m.GetText(), streamOutputCap),
				"duration_ms": took.Milliseconds(), "is_error": m.GetFailed()})
		case r.o.verbose:
			// Sanitize tool output for stderr while preserving line breaks.
			fmt.Fprintf(r.errs, "  ┊ %s → %s\n", plain(m.GetToolName()), strs.Clip(drawable(m.GetText()), 400))
		}
	}
}

// finish prints final output, writes the usage report, and returns the exit status.
func (r *runner) finish(ctx context.Context) error {
	if r.detached != "" {
		fmt.Fprintln(r.errs, r.detached)
		if r.o.format == "stream-json" {
			r.emit(map[string]any{"type": "result", "session_id": r.id, "exit_code": exitDetached, "text": "", "error": r.detached,
				"duration_ms": time.Since(r.started).Milliseconds(), "tokens": map[string]any{"input": 0, "output": 0, "total": 0, "cache_read": 0, "cache_write": 0}})
		}
		return exit{code: exitDetached}
	}
	// Attribute failure notices after the last exit event to the final incomplete turn.
	if r.telling != "" || r.carded != nil {
		// Clear the earlier turn's exit since this failure started without completing a turn.
		r.failure, r.card, r.exit = r.telling, r.carded, ""
		r.telling, r.carded = "", nil
	}
	// Empty replies fail oneshot runs (exitEmpty) while succeeding in standard query runs unless failed or unfinished.
	code := 0
	switch oneshot := r.o.oneshot != ""; {
	case r.interrupted():
		code = exitInterrupted
	case oneshot && (r.failed() || r.unfinished()):
		code = exitFailed
	case r.failed() || r.unfinished() || r.reply == "" && oneshot:
		code = exitEmpty
	}
	// Resolve metadata only, because reading the full session loads every message.
	got, err := r.sessions.Resolve(context.WithoutCancel(ctx), &sessionsv1.ResolveRequest{Ref: r.id, Profile: r.on()})
	var session *sessionsv1.Session
	if err == nil {
		session = got.GetSession()
	}
	switch {
	case r.o.format == "stream-json":
		usage := r.whole(r.segments(context.WithoutCancel(ctx), session))
		result := map[string]any{"type": "result", "session_id": r.id, "exit_code": code, "text": r.reply, "duration_ms": time.Since(r.started).Milliseconds(),
			"tokens": map[string]any{"input": usage.GetInput() + usage.GetCacheRead() + usage.GetCacheWrite(), "output": usage.GetOutput(),
				"total": usage.GetInput() + usage.GetCacheRead() + usage.GetCacheWrite() + usage.GetOutput(), "cache_read": usage.GetCacheRead(),
				"cache_write": usage.GetCacheWrite()}}
		if r.failed() {
			result["error"] = r.why()
		}
		if reason, retryable, ok := r.verdict(); ok {
			result["failure_reason"], result["failure_retryable"] = reason, retryable
		}
		r.emit(result)
	case r.failed() && r.reply == "":
		fmt.Fprintln(r.errs, drawable(agentlaunch.Failed+r.why()))
	case r.o.quiet || r.o.oneshot != "":
		if r.reply != "" {
			r.print.final(r.onScreen(r.reply))
		}
	default:
		// Close the frame for an incomplete streamed reply.
		r.print.ended()
	}
	if r.failure != "" && r.reply != "" {
		fmt.Fprintln(r.errs, drawable(agentlaunch.Failed+r.failure))
	}
	if r.o.format != "stream-json" {
		switch {
		case r.interrupted() && r.reply == "":
			fmt.Fprintln(r.errs, cmp.Or(r.halted, "The reply was stopped before it finished. Resume the session to continue."))
		case r.o.oneshot != "" && code == exitEmpty:
			fmt.Fprintln(r.errs, "✗ The agent did not produce a final reply, so this run counts as failed.")
		}
	}
	// Sanitize imported session IDs onto a single safe line.
	if r.o.oneshot == "" {
		fmt.Fprintf(r.errs, "\nSession: %s\n", plain(r.id))
	}
	if !r.o.quiet && r.o.oneshot == "" {
		// Print resume instructions, including the profile flag for non-default profiles.
		flag := ""
		if profile := session.GetProfile(); profile != "" && profile != "default" && profile != "custom" {
			flag = " -p " + plain(profile)
		}
		fmt.Fprintf(r.out, "\nResume this session with:\n  icebath --resume %s%s\n", plain(r.id), flag)
	}
	r.report(ctx, session)
	if code != 0 {
		return exit{code: code}
	}
	return nil
}

// on returns the session profile, or "" if not yet known.
func (r *runner) on() string {
	if p := r.profile.Load(); p != nil {
		return *p
	}
	return ""
}

// interrupted reports whether the run was stopped by a notice or signal.
func (r *runner) interrupted() bool {
	return r.stopped || r.cut.Load()
}

// failed reports whether the turn ended with a failure message or failure card.
func (r *runner) failed() bool {
	return r.failure != "" || r.card != nil
}

// unfinished reports whether the turn stopped at a step/budget limit or truncated output.
func (r *runner) unfinished() bool {
	return r.exit == agentfailure.ExitBudget || strings.HasPrefix(r.exit, agentfailure.ExitSteps) || r.partial()
}

// partial reports whether the turn ended unfinished due to output truncation or a dropped stream (upstream partial_result).
func (r *runner) partial() bool {
	return strings.HasPrefix(r.exit, agentfailure.ExitTruncated) || strings.HasPrefix(r.exit, agentfailure.ExitCallDropped)
}

// completed reports whether the turn produced a reply without failing, stopping, or hitting limits.
func (r *runner) completed() bool {
	return r.reply != "" && !r.failed() && !r.interrupted() && !r.unfinished()
}

// why returns the turn's failure message from the recorded notice or failure card.
func (r *runner) why() string {
	if r.failure != "" || r.card == nil {
		return r.failure
	}
	return cmp.Or(strings.TrimSpace(r.card.GetMessage()), agentfailure.Told(r.exit, r.card.GetCode(), r.card.GetProviderTitle(), r.model))
}

// verdict returns the failure code and retryability from the turn exit or failure card.
func (r *runner) verdict() (string, bool, bool) {
	if exit, ok := agentfailure.Verdict(r.exit); ok {
		return exit.Code, exit.Retryable, true
	}
	if r.card != nil {
		return r.card.GetCode(), r.card.GetRetryable(), true
	}
	return "", false, false
}

// segments walks backward through continuation links to the initial session, returning only session if the chain is broken.
func (r *runner) segments(ctx context.Context, session *sessionsv1.Session) []*sessionsv1.Session {
	chain := []*sessionsv1.Session{session}
	for current := session; current.GetId() != r.spentOn; {
		if current.GetRelation() != sessions.RelationContinuation || current.GetParentId() == "" || len(chain) >= 100 {
			return chain[:1]
		}
		got, err := r.sessions.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: current.GetParentId(), Profile: r.on()})
		if err != nil {
			return chain[:1]
		}
		current = got.GetSession()
		chain = append(chain, current)
	}
	return chain
}

// whole computes main-loop token usage across segments, subtracting pre-run usage on the starting session.
func (r *runner) whole(chain []*sessionsv1.Session) *sessionsv1.Usage {
	parts := make([]*sessionsv1.Usage, len(chain))
	for i, segment := range chain {
		parts[i] = segment.GetUsage()
		if segment.GetId() == r.spentOn && r.spent != nil {
			parts[i] = agentusage.Since(segment.GetUsage(), r.spent)
		}
	}
	return agentusage.Sum(parts[0], parts[1:]...)
}

// usage splits run usage into main-loop, per-helper-task, and total helper usage.
func (r *runner) usage(chain []*sessionsv1.Session) (*sessionsv1.Usage, map[string]*sessionsv1.Usage, *sessionsv1.Usage) {
	helped := map[string]*sessionsv1.Usage{}
	for _, segment := range chain {
		for task, now := range segment.GetHelpers() {
			var before *sessionsv1.Usage
			if segment.GetId() == r.spentOn {
				before = r.helped[task]
			}
			if so, ok := helped[task]; ok {
				helped[task] = agentusage.Sum(so, agentusage.Since(now, before))
			} else {
				helped[task] = agentusage.Since(now, before)
			}
		}
	}
	return agentusage.Split(r.whole(chain), helped)
}

// counters formats a Usage proto into usage-report JSON keys.
func counters(used *sessionsv1.Usage) map[string]any {
	prompt := used.GetInput() + used.GetCacheRead() + used.GetCacheWrite()
	return map[string]any{"api_calls": used.GetApiCalls(), "input_tokens": prompt, "output_tokens": used.GetOutput(), "cache_read_tokens": used.GetCacheRead(),
		"cache_write_tokens": used.GetCacheWrite(), "reasoning_tokens": used.GetReasoning(), "estimated_cost_usd": used.GetEstimatedCost(),
		"total_tokens": prompt + used.GetOutput()}
}

// report writes the JSON usage file if requested, ignoring write errors.
func (r *runner) report(ctx context.Context, session *sessionsv1.Session) {
	if r.o.usageFile == "" {
		return
	}
	usage, byTask, aux := r.usage(r.segments(context.WithoutCancel(ctx), session))
	// Include the active service tier unless running on normal speed or unsupported.
	var tier any
	if chat, err := r.agents.Chat(context.WithoutCancel(ctx), &agentv1.ChatRequest{SessionId: r.id, Profile: r.on()}); err == nil && chat.GetTier() != "" {
		tier = chat.GetTier()
	}
	prompt := usage.GetInput() + usage.GetCacheRead() + usage.GetCacheWrite()
	report := map[string]any{"estimated_cost_usd": nil, "cost_status": cmp.Or(usage.GetCostStatus(), "unknown"), "cost_source": cmp.Or(usage.GetCostSource(), "none"),
		"input_tokens": prompt, "output_tokens": usage.GetOutput(), "cache_read_tokens": usage.GetCacheRead(), "cache_write_tokens": usage.GetCacheWrite(),
		"reasoning_tokens": usage.GetReasoning(), "total_tokens": prompt + usage.GetOutput(), "api_calls": usage.GetApiCalls(), "model": session.GetModel(),
		"provider": session.GetProvider(), "session_id": r.id, "completed": r.completed(), "partial": r.partial(), "interrupted": r.interrupted(),
		"turn_exit_reason": "completed", "failed": r.failed(), "service_tier": tier}
	// Prefer the explicit turn exit reason, falling back to observed state.
	switch {
	case r.exit != "":
		report["turn_exit_reason"] = r.exit
	case r.interrupted():
		report["turn_exit_reason"] = "interrupted"
	case r.failed():
		report["turn_exit_reason"] = "error"
	case r.reply == "":
		report["turn_exit_reason"] = "empty_response"
	}
	if r.failed() {
		report["failure"] = r.why()
	}
	if reason, retryable, ok := r.verdict(); ok {
		report["failure_reason"], report["failure_retryable"] = reason, retryable
	}
	// Include auxiliary helper model usage separately from main-loop usage.
	if len(byTask) > 0 {
		tasks := map[string]any{}
		for task, used := range byTask {
			tasks[task] = counters(used)
		}
		auxiliary := counters(aux)
		auxiliary["by_task"] = tasks
		report["auxiliary"] = auxiliary
		var cost any
		if usage.GetEstimatedCost() != 0 || aux.GetEstimatedCost() != 0 {
			cost = usage.GetEstimatedCost() + aux.GetEstimatedCost()
		}
		report["total_including_auxiliary"] = map[string]any{"estimated_cost_usd": cost, "api_calls": usage.GetApiCalls() + aux.GetApiCalls(),
			"total_tokens": prompt + usage.GetOutput() + aux.GetInput() + aux.GetCacheRead() + aux.GetCacheWrite() + aux.GetOutput()}
	}
	if usage.GetEstimatedCost() != 0 {
		report["estimated_cost_usd"] = usage.GetEstimatedCost()
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return
	}
	fsx.Write(fsx.ExpandHome(r.o.usageFile), append(data, '\n'), 0o644)
}

// emit writes a timestamped stream-json event line.
func (r *runner) emit(event map[string]any) {
	event["timestamp"] = time.Now().UnixMilli()
	data, err := json.Marshal(event)
	if err != nil {
		return
	}
	fmt.Fprintln(r.out, string(data))
}

// shell returns allowed client environment variables and the local hostname.
func shell(ctx context.Context, conn *connect.Client, profile string) (map[string]string, string) {
	host, _ := os.Hostname()
	return tools.ClientVariables(passthrough(ctx, configv1connect.NewConfigServiceClient(conn), profile)), host
}

// passthrough reads evaluated client environment variable names from settings.
func passthrough(ctx context.Context, settings configv1connect.ConfigServiceClient, profile string) []string {
	setting, err := settings.Value(ctx, &configv1.ValueRequest{Key: terminalconfig.ClientEnvPassthrough, Profile: profile, Raw: true})
	if err != nil || !setting.GetFound() {
		return nil
	}
	var held any
	yaml.Unmarshal([]byte(setting.GetJson()), &held)
	return cast.ToStringSlice(held)
}

// drawable strips terminal escapes, unsafe control characters, bidi controls, and TAG characters while preserving line breaks.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain collapses drawable text onto a single space-separated line.
func plain(text string) string {
	return strs.Line(drawable(text))
}
