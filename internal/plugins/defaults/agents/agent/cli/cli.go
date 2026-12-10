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

// Source names of the sessions that a one-shot run and a query run start
const (
	oneshotSource = "oneshot"
	querySource   = "cli"
)

// A run's exit codes, in order: stopped by a signal. Refused, or a one-shot run whose turn failed or stopped at its step limit. A turn that
// failed or stopped at its step limit, or a one-shot run with no reply. Left waiting for input
const (
	exitInterrupted = 130
	exitFailed      = 2
	exitEmpty       = 1
	exitDetached    = 3
)

// Why a run left its reply waiting: the agent asked something no one answers here
const waitingAnswer = "The agent is waiting for an answer that this run can't give. Open the session in icebath to answer, and the reply continues."

// Longest tool output a stream-json event carries
const streamOutputCap = 5000

// Ends the run with the exit code, after its output was written
type exit struct{ code int }

// Says nothing: what the run had to say it printed
func (e exit) Error() string { return "" }
func (e exit) ExitCode() int { return e.code }

type commands struct {
	// Launch flags that the features add, such as -w, and the work they do around the run
	launch *launch.Registry
	// The launch's sessions. Their session end hooks run once the run ends
	asked *agentlaunch.Asked
}

func Register(registry *cli.Registry, launches *launch.Registry, asked *agentlaunch.Asked) {
	registry.Register(commands{launch: launches, asked: asked})
}

func (c commands) Commands(conn *connect.Client) []*cobra.Command {
	return []*cobra.Command{c.chat(conn)}
}

// The choices that the flags give a chat run
type options struct {
	query, queryFile, oneshot, usageFile, format, image string
	model, provider, reasoning, resume, continued, in   string
	source                                              string
	quiet, verbose, yolo, create, listTools, listSets   bool
	// The run's requests to its session beyond the profile's settings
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
			// Asks given ahead of the command count just like the command's flags
			o.safeMode = o.safeMode || given.Has("--safe-mode") || config.Yes(os.Getenv("ICEBATH_SAFE_MODE"))
			o.ignoreConfig = o.ignoreConfig || given.Has("--ignore-user-config") || config.Yes(os.Getenv("ICEBATH_IGNORE_USER_CONFIG"))
			o.ignoreRules = o.ignoreRules || given.Has("--ignore-rules")
			o.passSession = o.passSession || given.Has("--pass-session-id")
			o.skills = append(given.Values("-s"), o.skills...)
			// The work around the run leaves out the same parts of the profile, such as consent to the hooks in a settings file that the
			// run ignores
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

// Runs the session inside the work that the features do around a launch, such as the worktree of -w. A run that prints only its reply or
// JSON on the standard output keeps the lines of that work off it
func (c commands) around(cmd *cobra.Command, conn *connect.Client, o options, given launch.Given) error {
	ctx := cmd.Context()
	if given.Has("-w") && o.in != "" {
		// The worktree is made of the repository --in names, and the session works in it. The process keeps its own folder
		dir, err := folder(ctx, o.in)
		if err != nil {
			return err
		}
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			if err == nil {
				err = fmt.Errorf("%s is not a folder", dir)
			}
			return fmt.Errorf("icebath can't work in %s, the folder --in names. %s", o.in, agentprompt.Cause(err, "open"))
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
		return exit{code: exitEmpty}.with(cmd, "✗ --safe-mode and --ignore-user-config leave out your settings file, and so do ICEBATH_SAFE_MODE and "+
			"ICEBATH_IGNORE_USER_CONFIG, so no model is chosen. Set a model with --model, such as:\n"+
			"  icebath chat --safe-mode --provider <provider id> --model <model id> -q \"hello\"")
	}
	if o.safeMode {
		// Sessions this process serves itself leave out every customization, MCP servers it would start included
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
	// The replies print as the profile's settings of command line sessions say
	r.print = printing(ctx, conn, session.GetProfile(), r.out, r.errs)
	r.profile.Store(new(session.GetProfile()))
	r.current.Store(new(session.GetId()))
	return r.run(ctx, conn, query)
}

// launch returns the run's requests to its session beyond the profile's settings, made only from the flags given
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

// text returns the run's query from -z, -q, --query-file or piped stdin, and refuses two at once or an empty file
func (o *options) text(cmd *cobra.Command) (string, error) {
	query := cmp.Or(o.oneshot, o.query)
	if o.oneshot != "" && o.query != "" {
		return "", exit{code: exitFailed}.with(cmd, "✗ Give the message with -z or with -q, not both.")
	}
	if o.queryFile != "" {
		if query != "" {
			return "", exit{code: exitFailed}.with(cmd, "✗ Give the message with -q, -z or --query-file, not more than one.")
		}
		var raw []byte
		var err error
		if o.queryFile == "-" {
			raw, err = io.ReadAll(os.Stdin)
		} else {
			raw, err = os.ReadFile(o.queryFile)
		}
		if err != nil {
			return "", exit{code: exitFailed}.with(cmd, fmt.Sprintf("✗ The file %s that --query-file names can't be read. %s", o.queryFile, agentprompt.Cause(err, "read")))
		}
		query = strings.TrimPrefix(strings.ToValidUTF8(string(raw), "\uFFFD"), "\ufeff")
		if strings.TrimSpace(query) == "" {
			return "", exit{code: exitFailed}.with(cmd, fmt.Sprintf("✗ The file %s that --query-file names is empty.", o.queryFile))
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
		return "", exit{code: exitFailed}.with(cmd, "✗ Give a message with -q, -z or --query-file, or pipe it in.")
	}
	if o.image != "" {
		path, err := filepath.Abs(o.image)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(path); err != nil {
			return "", exit{code: exitFailed}.with(cmd, fmt.Sprintf("✗ The image %s that --image names can't be read. %s", o.image, agentprompt.Cause(err, "read")))
		}
		query = strings.TrimSpace(query + "\n\n" + "Look at the image " + path)
	}
	return query, nil
}

// Prints the message on stderr and ends the run with the code. A message can quote why a model run failed or a file can't be read, so it
// prints without escape sequences, control characters other than its line breaks, bidi controls and TAG characters
func (e exit) with(cmd *cobra.Command, message string) error {
	fmt.Fprintln(cmd.ErrOrStderr(), drawable(message))
	return e
}

// folder returns the folder for the session: the folder that --in names, otherwise the launch's folder, such as the worktree that -w
// made, otherwise the folder this process runs in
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
		return "", fmt.Errorf("%s is not a folder. Give --in a folder that exists.", in)
	}
	return dir, nil
}

// surface returns where the run shows its session: --source when given, otherwise oneshot for a one-shot query, otherwise the command
// line. A new session starts there, and a resumed session moves there while the run writes to it
func (o *options) surface() string {
	switch {
	case o.source != "":
		return o.source
	case o.oneshot != "":
		return oneshotSource
	}
	return querySource
}

// session returns the run's session: a resumed session, or a new session in the folder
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
			return nil, errors.New("This folder has no session to continue. Leave out -c and -r to start a new one.")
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

// Lists the tools a session gets by name with their toolsets, or only the toolsets with their counts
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
	// An MCP server names its tools and their toolset, so each name prints as one line that is safe to show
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

// runner runs one chat: it watches the session, sends the query and prints the reply in the format and quietness asked for, until the
// turn ends
type runner struct {
	o        options
	agents   agentv1connect.AgentServiceClient
	sessions sessionsv1connect.SessionServiceClient
	id       string
	out      io.Writer
	errs     io.Writer
	started  time.Time
	// The count of the session's messages before the query, then the run's last reply, why it failed, and whether it stopped
	before  int
	reply   string
	failure string
	stopped bool
	tools   map[string]time.Time
	model   string
	// The exit the turn told it ended on, and the card a client draws of the failure it ended on, nil when it did not fail. A failure told
	// and a card that came belong to the turn whose exit comes after them, and to the run when no exit came after them
	exit    string
	card    *agentv1.Failure
	telling string
	carded  *agentv1.Failure
	// The run's requests to its session, sent with the query
	launch *agentv1.Launch
	// The session's profile, and the session that the conversation is in after a compression continues it. The stop signal's watch reads
	// both while the run lasts. cut is set once a stop signal ends the run before its turn ends
	profile atomic.Pointer[string]
	current atomic.Pointer[string]
	cut     atomic.Bool
	// Why the run left its turn waiting on input no one gives here, empty while it did not
	detached string
	// Text of the reply was streamed since the last message. cr is set while the last piece printed on a terminal ended with a CR
	streamed bool
	cr       bool
	// The usage of the session's model calls before the run, by the main loop and by each helper task, which the run's own report leaves
	// out, and the session it belongs to
	spent   *sessionsv1.Usage
	helped  map[string]*sessionsv1.Usage
	spentOn string
	// The launch's sessions. Their session end hooks run once the run ends
	asked *agentlaunch.Asked
	// How the replies and the tools print (printed.go)
	print *printer
}

func (r *runner) run(parent context.Context, conn *connect.Client, query string) error {
	// A stop signal stops the turn, and the run waits up to the signal grace for the turn to end. A second signal ends the process
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	defer cancel()
	go r.interrupt(parent, ctx, cancel, conn)
	err := r.ask(parent, ctx, conn, query)
	if err != nil && !r.cut.Load() {
		return err
	}
	return r.finish(ctx)
}

// Sends the query once the session is watched, and follows the turn it starts to its end
func (r *runner) ask(parent, ctx context.Context, conn *connect.Client, query string) error {
	stream, err := r.agents.Watch(ctx, &agentv1.WatchRequest{SessionId: r.id, Profile: r.on()})
	if err != nil {
		return err
	}
	defer stream.Close()
	// The watch is in place once its first event, the session's state, came: nothing is sent before then, so the run gets every event in
	// the turn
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
	// The session keeps the model and effort this launch asks for, the same way the rows in This session do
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
		// Stopped before the query went
		r.cut.Store(true)
		return parent.Err()
	}
	// A run that an icebath turn started, such as a command of the terminal tool, says so from the marks in its own environment, so its
	// prompts are not taken as a person's
	launched := terminal.Launched(os.LookupEnv)
	if _, err := sessions.Resend(ctx, nil, sessions.Reread(r.sessions, r.id, r.on()),
		func(ctx context.Context, _ *sessionsv1.Session) (*agentv1.SendResponse, error) {
			return r.agents.Send(ctx, &agentv1.SendRequest{SessionId: r.id, Text: query, ClientEnv: env, ClientHost: host,
				Yolo: r.o.yolo || r.o.oneshot != "", Launch: r.launch, Finite: true, Launched: launched, Profile: r.on(), Surface: r.o.surface()})
		}); err != nil {
		return sessions.Tell(lang.Of(ctx), err, nil)
	}
	return r.follow(stream)
}

// Stops the turn as the first stop signal comes, and ends the run without it once the signal grace passes and the turn still runs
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

// graceOf returns how long a run waits for its turn to stop after a stop signal, from the profile's setting read for use: a length written
// as ${NAME} is the length in that variable. Zero when the setting can't be read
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

// hold sets the model, provider and reasoning effort that the launch asks for on the session, through the same functions as the rows in
// This session
func (r *runner) hold(ctx context.Context) error {
	read := sessions.Reread(r.sessions, r.id, r.on())
	if r.o.model != "" || r.o.provider != "" {
		// Nobody can answer the run's questions before its query goes, so a model with a guard warning is refused, since nobody watches
		// the run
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

// follow reads the session's events and prints each one when it comes, until the query's turn ends
func (r *runner) follow(stream agentv1connect.AgentServiceWatchClientStream) error {
	started := false
	seen := 0
	for {
		event, err := stream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("The connection to icebath ended before the reply did.")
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
			// The turn ended on its exit with what it told of its failure since the turn before ended
			if started {
				r.exit, r.failure, r.card = e.Turn.GetExit(), r.telling, r.carded
				r.telling, r.carded = "", nil
			}
		case *agentv1.WatchResponse_Continued:
			// The conversation continued in a new session after its context was compressed, and the run follows it there
			if e.Continued != "" && e.Continued != r.id {
				r.id = e.Continued
				r.current.Store(new(r.id))
				r.asked.Hold(r.id, r.on())
			}
		case *agentv1.WatchResponse_Approvals:
			// No one answers a prompt the run waits on: it leaves the turn waiting for an interactive window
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

// echo prints the run's message before the reply, as it shows on the standard output
func (r *runner) echo(query string) {
	fmt.Fprintln(r.out, "Message: "+r.onScreen(query))
}

// delta takes in a piece of the streamed reply: a stream-json event, or the piece printed as it comes unless the run prints only its final
// reply
func (r *runner) delta(text string) {
	r.streamed = r.streamed || text != ""
	if r.o.format == "stream-json" && text != "" {
		r.emit(map[string]any{"type": "text", "text": text})
	} else if !r.o.quiet && r.o.oneshot == "" {
		r.print.grew(r.piece(text))
	}
}

// notice takes in a notice from the turn: that it stopped, why it failed, or with --verbose any other notice, on stderr. A notice can quote
// a tool's output or a provider's words, so it prints without escape sequences, control characters other than its line breaks, bidi
// controls and TAG characters
func (r *runner) notice(text string) {
	switch {
	case text == agentlaunch.Stopped:
		r.stopped = true
	case strings.HasPrefix(text, agentlaunch.Failed):
		r.telling = strings.TrimPrefix(text, agentlaunch.Failed)
	case r.o.verbose:
		fmt.Fprintln(r.errs, drawable(text))
	}
}

// onScreen returns reply text for the standard output. A terminal gets it as drawable makes it, so a reply can't clear the screen, retitle
// the window or hide a line. A pipe gets the text as the agent wrote it, because a script reads it as data
func (r *runner) onScreen(text string) string {
	if r.print == nil || !r.print.terminal {
		return text
	}
	return drawable(text)
}

// piece returns the next piece of a streamed reply as onScreen returns it. On a terminal a lone CR becomes a line break, so a CR LF split
// between two pieces loses its LF and stays one line break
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

// Prints a subagent's step under the reply as its tree line: what it thinks and the tools it calls, and why it failed. The step's text,
// the tool and its preview come from the model and the tool's output, so each prints as one line that is safe to show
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

// failureLine returns a line about a subagent that failed or ran out of time, and tells the user what to do next: why it failed in the
// clause of its failure's reason, the subagent named, otherwise in its own words. The goal, the summary and the text come from the model,
// so each shows as one line that is safe to print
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
		return fmt.Sprintf("⚠ %s stopped%s without finishing, and the agent goes on without it. Ask the agent to try it again, or raise "+
			"Idle under Subagents in /settings if such tasks take longer.", who, after)
	}
	line := "⚠ " + who + " failed" + after
	if reason := agentfailure.Gloss(event.GetFailureReason(), "the subagent", "the subagent's"); reason != "" {
		line += " because " + reason + "."
	} else if reason = strs.Clip(cmp.Or(plain(event.GetSummary()), plain(event.GetText())), 200); reason != "" {
		line += ": " + strs.Sentence(reason)
	} else {
		line += "."
	}
	return line + " See /agents for details, or ask the agent to try again with a smaller task."
}

// message takes in one message from the run: a reply's text becomes the final reply so far, and a tool call and its result show in the
// run's format
func (r *runner) message(m *sessionsv1.Message) {
	switch m.GetRole() {
	case sessionsv1.Role_ROLE_ASSISTANT:
		if text := strings.TrimSpace(m.GetText()); text != "" {
			r.reply = text
		}
		// A reply that came complete, such as a reply a hook wrote in place of the model's reply, prints as a reply that did not stream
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
			// A call through tool search is shown under the name of the tool that it runs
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
				// The model writes the name and the arguments, so each prints on stderr as one line that is safe to show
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
			// A tool's output can hold anything a program wrote, so it prints on stderr with its line breaks and nothing else a terminal acts on
			fmt.Fprintf(r.errs, "  ┊ %s → %s\n", plain(m.GetToolName()), strs.Clip(drawable(m.GetText()), 400))
		}
	}
}

// Prints the outcome, writes the usage report and ends with the run's exit code
func (r *runner) finish(ctx context.Context) error {
	if r.detached != "" {
		fmt.Fprintln(r.errs, r.detached)
		if r.o.format == "stream-json" {
			r.emit(map[string]any{"type": "result", "session_id": r.id, "exit_code": exitDetached, "text": "", "error": r.detached,
				"duration_ms": time.Since(r.started).Milliseconds(), "tokens": map[string]any{"input": 0, "output": 0, "total": 0, "cache_read": 0, "cache_write": 0}})
		}
		return exit{code: exitDetached}
	}
	// What a turn told of its failure after the last exit came is of the turn the run ended in
	if r.telling != "" || r.carded != nil {
		// Such a turn never began, so it ended on no exit
		r.failure, r.card, r.exit = r.telling, r.carded, ""
		r.telling, r.carded = "", nil
	}
	// A one-shot run fails apart from answering with nothing. A query run fails alike for both, a turn that ended with no reply ending well.
	// A turn that stopped at its step limit did not finish, whatever it answered there
	code := 0
	switch oneshot := r.o.oneshot != ""; {
	case r.interrupted():
		code = exitInterrupted
	case oneshot && (r.failed() || r.unfinished()):
		code = exitFailed
	case r.failed() || r.unfinished() || r.reply == "" && oneshot:
		code = exitEmpty
	}
	// Only the session is asked for, because reading it in full reads every message in it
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
		// A reply cut off before its message came is closed as one that ended
		r.print.ended()
	}
	if r.failure != "" && r.reply != "" {
		fmt.Fprintln(r.errs, drawable(agentlaunch.Failed+r.failure))
	}
	if r.o.format != "stream-json" {
		switch {
		case r.interrupted() && r.reply == "":
			fmt.Fprintln(r.errs, "The reply was stopped before it finished. Resume the session to continue.")
		case r.o.oneshot != "" && code == exitEmpty:
			fmt.Fprintln(r.errs, "✗ The agent did not produce a final reply, so this run counts as failed.")
		}
	}
	// A session imported from another agent keeps the id that agent gave it, so the id prints as one line that is safe to show
	if r.o.oneshot == "" {
		fmt.Fprintf(r.errs, "\nSession: %s\n", plain(r.id))
	}
	if !r.o.quiet && r.o.oneshot == "" {
		// How to continue the session, with the profile named unless it is the default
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

// on returns the run's session profile, or empty text for the window's profile until the run knows it
func (r *runner) on() string {
	if p := r.profile.Load(); p != nil {
		return *p
	}
	return ""
}

// Whether the run was stopped: its turn reported a stop, or a stop signal ended the run before its turn ended
func (r *runner) interrupted() bool {
	return r.stopped || r.cut.Load()
}

// Whether the run's turn failed: it told why, or the card of its failure came, which is all a turn that its own exit failed tells
func (r *runner) failed() bool {
	return r.failure != "" || r.card != nil
}

// Whether the turn did not finish: it stopped at its step limit, or it ended on a reply cut at its output limit that could not be
// continued, which a reply it wrote there does not finish
func (r *runner) unfinished() bool {
	return r.exit == agentfailure.ExitBudget || strings.HasPrefix(r.exit, agentfailure.ExitSteps) || r.partial()
}

// Whether the turn ended unfinished with what came of a reply cut at its output limit (upstream partial_result)
func (r *runner) partial() bool {
	return strings.HasPrefix(r.exit, agentfailure.ExitTruncated) || strings.HasPrefix(r.exit, agentfailure.ExitCallDropped)
}

// Whether the turn completed: it answered, did not fail, was not stopped and did not stop at its step limit
func (r *runner) completed() bool {
	return r.reply != "" && !r.failed() && !r.interrupted() && !r.unfinished()
}

// why returns the words the turn failed with: the words it told, otherwise for a turn that its own exit failed the words of its card, or
// the words every reader of a turn's end hears for that exit. Empty for a turn that did not fail
func (r *runner) why() string {
	if r.failure != "" || r.card == nil {
		return r.failure
	}
	return cmp.Or(strings.TrimSpace(r.card.GetMessage()), agentfailure.Told(r.exit, r.card.GetCode(), r.card.GetProviderTitle(), r.model))
}

// verdict returns why the turn failed or ended short, in the words of the failure reasons and codes, and whether sending its message again
// may work, as every reader of a turn's end hears it: the verdict its exit carries where it stands over the card of the failure, otherwise
// from that card. false for a turn that has neither
func (r *runner) verdict() (string, bool, bool) {
	if exit, ok := agentfailure.Verdict(r.exit); ok {
		return exit.Code, exit.Retryable, true
	}
	if r.card != nil {
		return r.card.GetCode(), r.card.GetRetryable(), true
	}
	return "", false, false
}

// segments returns the sessions the run went through, newest first: the session given and, while a session continues another after
// a compression, the session it continues, each read alone through the session service, back to the session the run began on. When
// that session is not reached, because the chain ends first or a session on the way can't be read, it returns the session given alone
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

// whole returns the usage of the session's own model calls in this run over the sessions of segments, which the session counters hold
// without the helper model calls: the session the run began on less its usage before the run, and each continuation after it in full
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

// usage splits the run's usage over the sessions of segments into the main loop's part, the part each helper model task took, and the
// helpers' parts together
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

// counters returns a usage's counters under the names that the usage file uses
func counters(used *sessionsv1.Usage) map[string]any {
	prompt := used.GetInput() + used.GetCacheRead() + used.GetCacheWrite()
	return map[string]any{"api_calls": used.GetApiCalls(), "input_tokens": prompt, "output_tokens": used.GetOutput(), "cache_read_tokens": used.GetCacheRead(),
		"cache_write_tokens": used.GetCacheWrite(), "reasoning_tokens": used.GetReasoning(), "estimated_cost_usd": used.GetEstimatedCost(),
		"total_tokens": prompt + used.GetOutput()}
}

// report writes the usage file when the run was asked for one, failure included. A report that can't be written does not change the outcome
func (r *runner) report(ctx context.Context, session *sessionsv1.Session) {
	if r.o.usageFile == "" {
		return
	}
	usage, byTask, aux := r.usage(r.segments(context.WithoutCancel(ctx), session))
	// The service tier the session's requests carried, none at normal speed or where its model has no faster tier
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
	// Why the turn ended as the turn told it, otherwise as the run saw it end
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
	// The helper models' calls, apart from the main loop's calls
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

// Writes one stream-json event line with its time
func (r *runner) emit(event map[string]any) {
	event["timestamp"] = time.Now().UnixMilli()
	data, err := json.Marshal(event)
	if err != nil {
		return
	}
	fmt.Fprintln(r.out, string(data))
}

// shell returns this shell's variables that the session takes as its client variables, and this machine's name
func shell(ctx context.Context, conn *connect.Client, profile string) (map[string]string, string) {
	host, _ := os.Hostname()
	return tools.ClientVariables(passthrough(ctx, configv1connect.NewConfigServiceClient(conn), profile)), host
}

// passthrough returns the names of extra shell variables that the profile's sessions take beside the usual variables, from the setting
// read for use: each ${NAME} in it stands for the names in that variable
func passthrough(ctx context.Context, settings configv1connect.ConfigServiceClient, profile string) []string {
	setting, err := settings.Value(ctx, &configv1.ValueRequest{Key: terminalconfig.ClientEnvPassthrough, Profile: profile, Raw: true})
	if err != nil || !setting.GetFound() {
		return nil
	}
	var held any
	yaml.Unmarshal([]byte(setting.GetJson()), &held)
	return cast.ToStringSlice(held)
}

// drawable returns text from the model, a tool or the server that is safe to print with its line breaks kept. term.SanitizeDisplay removes
// the escape sequences and control characters that could clear the screen, retitle the window or hide a line behind a carriage return,
// and term.StripToolMetadata removes the bidi controls that would turn the text around and the TAG characters a terminal never shows.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain returns text as drawable makes it on one line, with every run of spaces and line breaks as one space
func plain(text string) string {
	return strs.Line(drawable(text))
}
