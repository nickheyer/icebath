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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Default phase and readiness probe timeouts in seconds.
const (
	PhaseTimeout = 600.0
	ReadyTimeout = 60.0
)

// tailChars caps retained trailing characters per command output, and tailBytes bounds buffered raw bytes in memory.
const (
	tailChars = 2000
	tailBytes = 64 << 10
)

type capturedTail struct {
	data    []byte
	dropped int
}

// runeCounter counts runes across arbitrarily split byte chunks, matching utf8.RuneCount on the full stream.
type runeCounter struct {
	rem   [utf8.UTFMax]byte
	n     int
	count int
}

func (c *runeCounter) write(p []byte) {
	if c.n > 0 {
		take := min(len(p), utf8.UTFMax-c.n)
		var scratch [utf8.UTFMax]byte
		buf := scratch[:c.n+take]
		copy(buf, c.rem[:c.n])
		copy(buf[c.n:], p[:take])
		consumed := 0
		for consumed < c.n && consumed < len(buf) {
			if !utf8.FullRune(buf[consumed:]) {
				c.n = copy(c.rem[:], buf[consumed:])
				return
			}
			_, size := utf8.DecodeRune(buf[consumed:])
			c.count++
			consumed += size
		}
		p = p[consumed-c.n:]
		c.n = 0
	}
	cut := len(p)
	for tail := 1; tail <= min(utf8.UTFMax-1, len(p)); tail++ {
		if utf8.RuneStart(p[len(p)-tail]) {
			if !utf8.FullRune(p[len(p)-tail:]) {
				cut = len(p) - tail
			}
			break
		}
	}
	c.count += utf8.RuneCount(p[:cut])
	if cut < len(p) {
		c.n = copy(c.rem[:], p[cut:])
	}
}

func (c *runeCounter) finish() int {
	if c.n > 0 {
		c.count += utf8.RuneCount(c.rem[:c.n])
		c.n = 0
	}
	return c.count
}

// drainTail drains r while retaining at most tailBytes of trailing output and counting dropped runes.
func drainTail(r io.Reader) capturedTail {
	if r == nil {
		return capturedTail{}
	}
	ring := make([]byte, tailBytes)
	var total, pos int
	var runes runeCounter
	buf := make([]byte, 16<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			runes.write(chunk)
			if len(chunk) >= tailBytes {
				chunk = chunk[len(chunk)-tailBytes:]
				copy(ring, chunk)
				pos = 0
			} else if pos+len(chunk) <= tailBytes {
				copy(ring[pos:], chunk)
				pos = (pos + len(chunk)) % tailBytes
			} else {
				first := tailBytes - pos
				copy(ring[pos:], chunk[:first])
				copy(ring, chunk[first:])
				pos = len(chunk) - first
			}
			total += n
		}
		if err != nil {
			break
		}
	}
	if total <= tailBytes {
		return capturedTail{data: ring[:total]}
	}
	out := make([]byte, tailBytes)
	copy(out, ring[pos:])
	copy(out[tailBytes-pos:], ring[:pos])
	trim := 0
	for trim < min(3, len(out)) && (out[trim]&0xc0) == 0x80 {
		trim++
	}
	kept := out[trim:]
	return capturedTail{data: kept, dropped: max(0, runes.finish()-utf8.RuneCount(kept))}
}

// tail returns the trailing tailChars runes of output, prepending a truncation notice when earlier characters were omitted.
func tail(output string) string {
	return tailClipped(output, 0)
}

func tailClipped(output string, dropped int) string {
	total := utf8.RuneCountInString(output)
	if dropped == 0 && total <= tailChars {
		return output
	}
	omitted := dropped + max(0, total-tailChars)
	return fmt.Sprintf("[%d earlier characters omitted. Re-run the command to see full output.]\n...", omitted) + strs.Tail(output, tailChars)
}

// Phases defines the ordered verification command phases prior to start.
var Phases = []string{"bootstrap", "build", "test"}

// PhaseResult stores the execution result of a single phase command.
type PhaseResult struct {
	Phase    string
	Command  string
	ExitCode *int
	Duration float64
	Tail     string
	TimedOut bool
}

// OK reports whether the phase command exited 0 without timing out.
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

// Readiness stores the HTTP readiness probe outcome and output tail for the started app.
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

// Result stores the complete outcome of a verification run.
type Result struct {
	Recipe    string
	Phases    []*PhaseResult
	Readiness *Readiness
	// Recipe origin ("manifest" or "detected") when populated.
	Source string
}

// OK reports whether all phases passed and the app (if started) became ready.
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

// round rounds seconds to millisecond precision.
func round(seconds float64) float64 { return math.Round(seconds*1000) / 1000 }

// decode converts raw command output bytes to UTF-8 with LF line endings.
func decode(data []byte) string {
	return strings.ReplaceAll(strings.ReplaceAll(terminal.Decode(data), "\r\n", "\n"), "\r", "\n")
}

// Options configures a verification run.
type Options struct {
	Phases       []string
	PhaseTimeout time.Duration
	ReadyTimeout time.Duration
	SkipStart    bool
	Port         int
	StopOnFail   bool
	// Supervisor that owns spawned process groups for cleanup and tracking.
	Supervisor *terminal.Supervisor
	Config     *config.Config
	// Filtered child environment variables; nil uses the host machine environment.
	Env map[string]string
	// Optional progress callback invoked before each command starts.
	Doing func(phase, command string)
}

// environ returns o.Env or the host machine environment if nil.
func (o Options) environ() map[string]string {
	if o.Env == nil {
		return proc.Machine()
	}
	return o.Env
}

// getenv reads a variable from o.Config or falls back to o.environ().
func (o Options) getenv(name string) string {
	if o.Config != nil {
		return o.Config.Getenv(name)
	}
	return o.environ()[name]
}

// doing invokes o.Doing if non-nil.
func (o Options) doing(phase, command string) {
	if o.Doing != nil {
		o.Doing(phase, command)
	}
}

// Defaults returns Options with default timeouts and StopOnFail enabled.
func Defaults() Options {
	return Options{PhaseTimeout: seconds(PhaseTimeout), ReadyTimeout: seconds(ReadyTimeout), StopOnFail: true}
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// shell builds an exec.Cmd for command in root with env in its own process session.
func shell(command, root string, env map[string]string) *exec.Cmd {
	cmd := shellCommand(command)
	cmd.Dir, cmd.Env = root, proc.Environ(env)
	terminal.NewSession(cmd)
	return cmd
}

// runPhase executes a single phase command under o.PhaseTimeout and captures its trailing output.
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
	collected := make(chan capturedTail, 1)
	go func() {
		collected <- drainTail(child.Output())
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
	var output capturedTail
	select {
	case output = <-collected:
	case <-time.After(time.Second):
		// A descendant escaping the process group may keep stdout open; close and collect buffered output.
		child.Output().Close()
		output = <-collected
	}
	child.Output().Close()
	result.Duration = time.Since(started).Seconds()
	result.Tail = tailClipped(decode(output.data), output.dropped)
	return result, nil
}

// runStart launches recipe.Start, polls the readiness URL, stops the process group, and captures trailing output.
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
		pid := child.Pid()
		terminal.RegisterChild(o.Config, pid, "verify-app")
		defer terminal.UnregisterChild(pid)
	}
	collected := make(chan capturedTail, 1)
	go func() {
		collected <- drainTail(child.Output())
	}()
	ready, status, failure := poll(ctx, o.getenv, url, o.ReadyTimeout, time.Second)
	stop(child)
	var output capturedTail
	select {
	case output = <-collected:
	case <-time.After(time.Second):
		child.Output().Close()
		output = <-collected
	}
	child.Output().Close()
	return &Readiness{URL: url, Ready: ready, Status: status, Duration: time.Since(started).Seconds(), Error: failure,
		Tail: tailClipped(decode(output.data), output.dropped)}, ctx.Err()
}

// stop terminates the app process group with SIGTERM followed by tree kill after 10 seconds.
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
	child.KillTree()
	child.Wait(5 * time.Second)
}

// composeLive checks whether a Docker Compose project already has running containers, returning a refusal reason or "".
func composeLive(root string, env map[string]string) string {
	cmd := exec.Command(packages.Lookup("docker", env), "compose", "ps", "--status", "running", "--format", "{{.Name}}")
	cmd.Dir, cmd.Env = root, proc.Environ(env)
	proc.HideWindow(cmd)
	terminal.NewSession(cmd)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		// Docker is unavailable, so no compose containers are running.
		return ""
	}
	hp := terminal.Watch(cmd)
	code, err := hp.Wait(15 * time.Second)
	if errors.Is(err, context.DeadlineExceeded) {
		hp.KillTree()
		hp.Wait(time.Second)
		return "docker compose ps timed out after 15 seconds, so running containers cannot be ruled out"
	}
	if code != 0 {
		text := cmp.Or(strings.TrimSpace(stderr.String()), strings.TrimSpace(stdout.String()))
		if parts := strings.Split(text, "\n"); text != "" {
			return fmt.Sprintf("docker compose ps failed with exit code %d: %q", code, strings.TrimSpace(parts[len(parts)-1]))
		}
		return fmt.Sprintf("docker compose ps failed with exit code %d and produced no output", code)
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
	return "this compose project already has " + strs.Count(len(names), "running container") + ": " + strings.Join(names, ", ")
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

// Run executes selected phases and readiness checks, refusing compose rebuilds if containers are already running.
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
				Tail: "Skipped because " + reason + ". Building and starting would replace running containers if their image changed, " +
					"losing ephemeral container state. Run docker compose build and docker compose up manually to rebuild this deployment."})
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
