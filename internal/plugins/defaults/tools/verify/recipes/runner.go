package recipes

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Defaults of the longest one phase command may take and of the wait for the started app to answer, in seconds
const (
	PhaseTimeout = 600.0
	ReadyTimeout = 60.0
)

// tailChars is the number of characters at the end of a command's output that a result keeps, its budget in the model's context.
const tailChars = 2000

// tail returns the end of a command's output within tailChars. A longer output starts with a line that says how much is left out and that
// running the command again shows all of it, which the model and the window both read.
func tail(output string) string {
	total := utf8.RuneCountInString(output)
	if total <= tailChars {
		return output
	}
	return fmt.Sprintf("[%d earlier characters were not kept. Run the command again to see all of it.]\n...", total-tailChars) + strs.Tail(output, tailChars)
}

// Phases that run commands, in their order. Start runs the app after them
var Phases = []string{"bootstrap", "build", "test"}

// One command of a phase as it ran: its exit code, nil when it timed out, how long it took and the end of its output
type PhaseResult struct {
	Phase    string
	Command  string
	ExitCode *int
	Duration float64
	Tail     string
	TimedOut bool
}

// Whether it exited zero in time
func (p *PhaseResult) OK() bool { return p.ExitCode != nil && *p.ExitCode == 0 && !p.TimedOut }

func (p *PhaseResult) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Phase    string  `json:"phase"`
		Command  string  `json:"command"`
		ExitCode *int    `json:"exitCode"`
		Duration float64 `json:"duration"`
		OK       bool    `json:"ok"`
		TimedOut bool    `json:"timedOut"`
		Tail     string  `json:"outputTail"`
	}{p.Phase, p.Command, p.ExitCode, round(p.Duration), p.OK(), p.TimedOut, p.Tail})
}

// How the started app answered: the URL asked, whether and with what status it answered, the last failure to reach it, and the end of
// its output
type Readiness struct {
	URL      string
	Ready    bool
	Status   *int
	Duration float64
	Error    string
	Tail     string
}

func (r *Readiness) MarshalJSON() ([]byte, error) {
	var failure *string
	if r.Error != "" {
		failure = &r.Error
	}
	return json.Marshal(struct {
		URL      string  `json:"url"`
		Ready    bool    `json:"ready"`
		Status   *int    `json:"statusCode"`
		Duration float64 `json:"duration"`
		Error    *string `json:"error"`
		Tail     string  `json:"outputTail"`
	}{r.URL, r.Ready, r.Status, round(r.Duration), failure, r.Tail})
}

// A whole verification pass
type Result struct {
	Recipe    string
	Phases    []*PhaseResult
	Readiness *Readiness
	// Where the recipe came from, manifest or detected, when the result is to say it
	Source string
}

// Whether every phase passed and the app, when it was started, answered
func (r *Result) OK() bool {
	return passed(r.Phases) && (r.Readiness == nil || r.Readiness.Ready)
}

func passed(phases []*PhaseResult) bool {
	for _, p := range phases {
		if !p.OK() {
			return false
		}
	}
	return true
}

func (r *Result) MarshalJSON() ([]byte, error) {
	phases := r.Phases
	if phases == nil {
		phases = []*PhaseResult{}
	}
	return json.Marshal(struct {
		Recipe    string         `json:"recipe"`
		OK        bool           `json:"ok"`
		Phases    []*PhaseResult `json:"phases"`
		Readiness *Readiness     `json:"readiness"`
		Source    string         `json:"source,omitempty"`
	}{r.Recipe, r.OK(), phases, r.Readiness, r.Source})
}

// Seconds rounded to milliseconds
func round(seconds float64) float64 { return math.Round(seconds*1000) / 1000 }

// Output as text: invalid bytes replaced, line ends made \n
func decode(data []byte) string {
	return strings.ReplaceAll(strings.ReplaceAll(terminal.Decode(data), "\r\n", "\n"), "\r", "\n")
}

// What a pass runs: the phases chosen, every one when empty, their limits, whether the app is started, the port to ask it on, and
// whether a failed command stops the pass
type Options struct {
	Phases       []string
	PhaseTimeout time.Duration
	ReadyTimeout time.Duration
	SkipStart    bool
	Port         int
	StopOnFail   bool
	// Process the app's group is owned by, so it dies with icebath however icebath dies, and whose spawn ledger records it
	Supervisor *terminal.Supervisor
	Config     *config.Config
	// Environment every command runs with, the profile's child environment without the credentials commands may not see. None of the
	// user's variables when nil
	Env map[string]string
	// Told each command as its step starts it, the start command included. nil to tell nothing
	Doing func(phase, command string)
}

// Environment of the commands as a child takes it, the variables of this machine alone when the options give none
func (o Options) environ() map[string]string {
	if o.Env == nil {
		return proc.Machine()
	}
	return o.Env
}

// Variable of the environment the readiness probe is asked in: the profile's when the options name it, otherwise the commands' own
func (o Options) getenv(name string) string {
	if o.Config != nil {
		return o.Config.Getenv(name)
	}
	return o.environ()[name]
}

// Tells the options the command its step starts
func (o Options) doing(phase, command string) {
	if o.Doing != nil {
		o.Doing(phase, command)
	}
}

// Options of a pass of every phase with the default limits, stopping at the first failure
func Defaults() Options {
	return Options{PhaseTimeout: seconds(PhaseTimeout), ReadyTimeout: seconds(ReadyTimeout), StopOnFail: true}
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// Shell command of a recipe line, run in the project's root in a group of its own with the environment of the options
func shell(command, root string, env map[string]string) *exec.Cmd {
	cmd := shellCommand(command)
	cmd.Dir, cmd.Env = root, proc.Environ(env)
	terminal.NewSession(cmd)
	return cmd
}

// Runs one command of a phase as a group icebath owns, the whole group stopped and the output so far kept once it outlives the limit or the
// run is stopped
func runPhase(ctx context.Context, phase, command, root string, o Options) (*PhaseResult, error) {
	started := time.Now()
	child, err := terminal.Start(shell(command, root, o.environ()), nil)
	if err != nil {
		return nil, err
	}
	if o.Supervisor != nil {
		child.Own(o.Supervisor)
		defer child.Release()
	}
	collected := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(child.Output())
		collected <- data
	}()
	exited := make(chan int, 1)
	go func() {
		code, _ := child.Wait(0)
		exited <- code
	}()
	var expire <-chan time.Time
	if o.PhaseTimeout > 0 {
		timer := time.NewTimer(o.PhaseTimeout)
		defer timer.Stop()
		expire = timer.C
	}
	result := &PhaseResult{Phase: phase, Command: command}
	select {
	case code := <-exited:
		result.ExitCode = &code
	case <-expire:
		child.KillTree()
		<-exited
		result.TimedOut = true
	case <-ctx.Done():
		child.KillTree()
		<-exited
		child.Output().Close()
		return nil, ctx.Err()
	}
	var output []byte
	select {
	case output = <-collected:
	case <-time.After(time.Second):
		// A descendant that escaped the group keeps the pipe open. What came so far is kept
		child.Output().Close()
		output = <-collected
	}
	child.Output().Close()
	result.Duration = time.Since(started).Seconds()
	result.Tail = tail(decode(output))
	return result, nil
}

// Starts the app as a group icebath owns, polls it until it answers or the wait runs out, then stops the group and keeps the end of its
// output
func runStart(ctx context.Context, recipe *Recipe, root string, o Options) (*Readiness, error) {
	port := 8000
	switch {
	case o.Port != 0:
		port = o.Port
	case recipe.Port != 0:
		port = recipe.Port
	}
	url := fmt.Sprintf("http://127.0.0.1:%d%s", port, recipe.ReadinessPath)
	if err := checkURL(url); err != nil {
		return nil, err
	}
	started := time.Now()
	child, err := terminal.Start(shell(recipe.Start, root, o.environ()), nil)
	if err != nil {
		return nil, err
	}
	if o.Supervisor != nil {
		child.Own(o.Supervisor)
		defer child.Release()
	}
	if o.Config != nil {
		terminal.RegisterChild(o.Config, child.Pid(), "verify-app")
	}
	collected := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(child.Output())
		collected <- data
	}()
	ready, status, failure := poll(ctx, o.getenv, url, o.ReadyTimeout, time.Second)
	stop(child)
	var output []byte
	select {
	case output = <-collected:
	case <-time.After(time.Second):
		child.Output().Close()
		output = <-collected
	}
	child.Output().Close()
	return &Readiness{URL: url, Ready: ready, Status: status, Duration: time.Since(started).Seconds(), Error: failure, Tail: tail(decode(output))},
		ctx.Err()
}

// Stops the app's group: TERM, then KILL after ten seconds for what is left
func stop(child *terminal.HostProc) {
	if _, done := child.Poll(); done {
		return
	}
	if err := terminal.SignalGroup(child.Pid(), false); err != nil && !errors.Is(err, terminal.ErrGone) {
		child.Kill()
	}
	if _, err := child.Wait(10 * time.Second); err == nil {
		return
	}
	if err := terminal.SignalGroup(child.Pid(), true); err != nil && !errors.Is(err, terminal.ErrGone) {
		child.Kill()
	}
	child.Wait(5 * time.Second)
}

// Why docker compose build and up must not run in the root, empty to go ahead: its project already has containers running, whose
// state a rebuild would destroy, or that could not be ruled out
func composeLive(root string, env map[string]string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, packages.Lookup("docker", env), "compose", "ps", "--status", "running", "--format", "{{.Name}}")
	cmd.Dir, cmd.Env = root, proc.Environ(env)
	proc.HideWindow(cmd)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "docker compose ps did not answer within 15 seconds, so running containers cannot be ruled out"
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		code := proc.ExitCode(exit.ProcessState)
		text := cmp.Or(strings.TrimSpace(stderr.String()), strings.TrimSpace(stdout.String()))
		if parts := strings.Split(text, "\n"); text != "" {
			return fmt.Sprintf("docker compose ps failed with exit code %d, saying “%s”", code, strings.TrimSpace(parts[len(parts)-1]))
		}
		return fmt.Sprintf("docker compose ps failed with exit code %d and printed nothing", code)
	}
	if err != nil {
		// docker is not installed, so nothing of the project runs
		return ""
	}
	var names []string
	for _, line := range strings.Split(stdout.String(), "\n") {
		if strings.TrimSpace(line) != "" {
			names = append(names, strings.TrimRight(line, "\r"))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "this compose project already has " + strs.Count(len(names), "running container") + ", " + strings.Join(names, ", ")
}

func (r *Recipe) commands(phase string) []string {
	switch phase {
	case "bootstrap":
		return r.Bootstrap
	case "build":
		return r.Build
	}
	return r.Test
}

// Runs the chosen phases in order, then starts the app, waits for it to answer and stops it. A compose project with containers running
// is refused before anything that would rebuild them
func Run(ctx context.Context, root string, recipe *Recipe, o Options) (*Result, error) {
	selected := o.Phases
	if len(selected) == 0 {
		selected = append(slices.Clone(Phases), "start")
	}
	result := &Result{Recipe: recipe.Name}
	mutating := slices.Contains(selected, "build") || slices.Contains(selected, "start") && !o.SkipStart
	if recipe.Kind == "compose" && mutating {
		if reason := composeLive(root, o.environ()); reason != "" {
			command := "docker compose build"
			if len(recipe.Build) > 0 {
				command = recipe.Build[0]
			}
			one := 1
			result.Phases = append(result.Phases, &PhaseResult{Phase: "build", Command: command, ExitCode: &one,
				Tail: "Nothing was run, because " + reason + ". Building and starting would replace the running containers whenever their image " +
					"changed, losing what is kept only inside them. To rebuild this running deployment, run docker compose build and docker compose up " +
					"yourself."})
			return result, nil
		}
	}
	for _, phase := range Phases {
		if !slices.Contains(selected, phase) {
			continue
		}
		for _, command := range recipe.commands(phase) {
			o.doing(phase, command)
			ran, err := runPhase(ctx, phase, command, root, o)
			if err != nil {
				return nil, err
			}
			result.Phases = append(result.Phases, ran)
			if !ran.OK() && o.StopOnFail {
				return result, nil
			}
		}
	}
	if !o.SkipStart && slices.Contains(selected, "start") && recipe.Start != "" && passed(result.Phases) {
		o.doing("start", recipe.Start)
		readiness, err := runStart(ctx, recipe, root, o)
		if err != nil {
			return nil, err
		}
		result.Readiness = readiness
	}
	return result, nil
}
