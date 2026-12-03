package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Longest a quick question to a helper program may take, such as its version
const probeTimeout = 5 * time.Second

// What a helper program printed and how it ended
type Output struct {
	Stdout, Stderr string
	Code           int
}

// Runs a helper program with exactly the variables given, those of this machine alone for none, its output as text; a timeout fails with
// the message given, a program that would not start with the label
func Run(ctx context.Context, argv []string, env map[string]string, timeout time.Duration, label, timedOut string, stdin io.Reader) (Output, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if env == nil {
		env = proc.Machine()
	}
	cmd.Env = proc.Environ(env)
	cmd.Stdin = stdin
	proc.HideWindow(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return Output{}, errors.New(timedOut)
	}
	out := Output{Stdout: strings.ToValidUTF8(stdout.String(), "�"), Stderr: strings.ToValidUTF8(stderr.String(), "�")}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		out.Code = proc.ExitCode(exit.ProcessState)
		return out, nil
	}
	if err != nil {
		return Output{}, fmt.Errorf("icebath can't start %s: %v.", label, err)
	}
	return out, nil
}

// Words of a helper's failure that say which kind it is, the first rule to match winning
type Rule struct {
	Kind  Failure
	Words []string
}

// Kind of a helper's failure by its text, internal when no rule matches
func Classify(text string, rules []Rule) Failure {
	lowered := strings.ToLower(text)
	for _, rule := range rules {
		if slices.ContainsFunc(rule.Words, func(word string) bool { return strings.Contains(lowered, word) }) {
			return rule.Kind
		}
	}
	return Internal
}

// Longest a program found or missed on a search path stands before the path is searched again, so one installed meanwhile is soon found
const lookAgain = 2 * time.Second

// Most lookups of programs and versions of programs kept at once
const lookupsKept, versionsKept = 32, 16

// A program looked up by its name on a search path
type lookup struct{ name, path string }

// Where a lookup found its program, empty for nowhere, and when
type sighting struct {
	found string
	at    time.Time
}

// Programs looked up within lookAgain, by lookup
var sightings = struct {
	mu   sync.Mutex
	held map[lookup]sighting
}{held: map[lookup]sighting{}}

// Program of the name on the search path as packages.Which finds it, empty when there is none; the answer stands for lookAgain, so the
// several reads of one page search the path once
func Which(name, path string) string {
	key := lookup{name: name, path: path}
	sightings.mu.Lock()
	held, ok := sightings.held[key]
	sightings.mu.Unlock()
	if ok && time.Since(held.at) < lookAgain {
		return held.found
	}
	found := packages.Which(name, path)
	now := time.Now()
	sightings.mu.Lock()
	defer sightings.mu.Unlock()
	if len(sightings.held) >= lookupsKept {
		maps.DeleteFunc(sightings.held, func(_ lookup, old sighting) bool { return now.Sub(old.at) >= lookAgain })
		if len(sightings.held) >= lookupsKept {
			clear(sightings.held)
		}
	}
	sightings.held[key] = sighting{found: found, at: now}
	return found
}

// What a program said of its version, with the version of its file taken before it was asked (fsx.Settled)
type said struct {
	file string
	text string
}

// Versions programs run with the variables of this machine alone said, by their path; a program is asked again once its file changes
var versions = struct {
	mu   sync.Mutex
	held map[string]said
}{held: map[string]said{}}

// First line of what the program says of its version, "version unknown" when it says nothing or fails. A program run with the variables
// of this machine alone says the same of the same file, so what it said is kept until its file changes; a file changed a moment ago is
// asked on each call, as a change right after it may keep its version, and what it said then is not kept
func Version(ctx context.Context, binary string, env map[string]string) string {
	file, settled := fsx.Settled(binary)
	keep := env == nil && file != ""
	if keep && settled {
		versions.mu.Lock()
		held, ok := versions.held[binary]
		versions.mu.Unlock()
		if ok && held.file == file {
			return held.text
		}
	}
	text := askVersion(ctx, binary, env)
	if keep && settled && text != "version unknown" {
		versions.mu.Lock()
		if len(versions.held) >= versionsKept {
			clear(versions.held)
		}
		versions.held[binary] = said{file: file, text: text}
		versions.mu.Unlock()
	}
	return text
}

// First line of what the program says of its version when asked, "version unknown" when it says nothing or fails
func askVersion(ctx context.Context, binary string, env map[string]string) string {
	out, err := Run(ctx, []string{binary, "--version"}, env, probeTimeout, binary, binary+" --version timed out", nil)
	if err != nil || out.Code != 0 {
		return "version unknown"
	}
	text := strings.TrimSpace(out.Stdout)
	if text == "" {
		text = strings.TrimSpace(out.Stderr)
	}
	if first, _, _ := strings.Cut(text, "\n"); strings.TrimSpace(first) != "" {
		return strings.TrimSpace(first)
	}
	return "version unknown"
}
