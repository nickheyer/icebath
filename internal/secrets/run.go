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

	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// probeTimeout caps quick probes of a helper program, such as version checks.
const probeTimeout = 5 * time.Second

// Output captures a helper command's stdout, stderr, and exit code.
type Output struct {
	Stdout, Stderr string
	Code           int
}

// Run executes argv with the given env (or the machine environment if nil) and returns its UTF-8 output.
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
		return Output{}, fmt.Errorf("icebath cannot start %s: %v", label, err)
	}
	return out, nil
}

// Rule maps substrings in helper failure output to a Failure kind.
type Rule struct {
	Kind  Failure
	Words []string
}

// Classify maps helper error text to the first matching Failure kind, defaulting to Internal.
func Classify(text string, rules []Rule) Failure {
	lowered := strings.ToLower(text)
	for _, rule := range rules {
		if slices.ContainsFunc(rule.Words, func(word string) bool { return strings.Contains(lowered, word) }) {
			return rule.Kind
		}
	}
	return Internal
}

// lookAgain caches executable lookups briefly so newly installed binaries are found quickly.
const lookAgain = 2 * time.Second

// Maximum cached binary lookups and version strings.
const lookupsKept, versionsKept = 32, 16

// lookup keys a binary search by executable name and PATH.
type lookup struct{ name, path string }

// sighting records a cached executable path and lookup timestamp.
type sighting struct {
	found string
	at    time.Time
}

// sightings caches recent executable lookups. The map is made on the first write.
var sightings struct {
	mu   sync.Mutex
	held map[lookup]sighting
}

// Which returns the path of name on path, caching results for lookAgain.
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
	if sightings.held == nil {
		sightings.held = map[lookup]sighting{}
	}
	sightings.held[key] = sighting{found: found, at: now}
	return found
}

// said caches a binary's version output alongside its file state.
type said struct {
	file string
	text string
}

// versions caches binary version strings when run with the default machine environment. The map is made on the first write.
var versions struct {
	mu   sync.Mutex
	held map[string]said
}

// Version returns the first line of --version output for binary, or "version unknown" on failure.
// Results with nil env are cached until the file changes.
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
		if versions.held == nil {
			versions.held = map[string]said{}
		}
		versions.held[binary] = said{file: file, text: text}
		versions.mu.Unlock()
	}
	return text
}

// askVersion runs binary --version and returns its first non-empty output line.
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
