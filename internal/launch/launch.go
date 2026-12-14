// Package launch manages CLI launch flags and lifecycle hooks that wrap terminal app execution (such as git worktrees).
package launch

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

type folderKey struct{}

// WithFolder returns a context carrying dir as the launch working directory without changing the process directory.
func WithFolder(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, folderKey{}, dir)
}

// Folder returns the launch working directory from ctx, falling back to os.Getwd or empty string.
func Folder(ctx context.Context) string {
	if dir, ok := ctx.Value(folderKey{}).(string); ok && dir != "" {
		return dir
	}
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	return dir
}

// Flag defines a CLI launch flag.
type Flag struct {
	// Names lists flag spellings such as -w and --worktree.
	Names []string
	Help  string
	// Value specifies the flag argument placeholder (for example "names"), or is empty for boolean flags.
	Value string
}

// Given maps each provided launch flag's primary spelling to its values in argument order.
type Given map[string][]string

// Has reports whether the named flag was provided.
func (g Given) Has(name string) bool {
	_, ok := g[name]
	return ok
}

// Values returns comma-split, trimmed non-empty values for name, or nil if absent.
func (g Given) Values(name string) []string {
	var out []string
	for _, value := range g[name] {
		for part := range strings.SplitSeq(value, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

// With returns a copy of g with values appended to name.
func (g Given) With(name string, values ...string) Given {
	out := Given{}
	for key, held := range g {
		out[key] = slices.Clone(held)
	}
	out[name] = append(out[name], values...)
	return out
}

// Run continues launch execution inside Around hooks.
type Run func(ctx context.Context) error

type Registrant interface {
	// Flags returns the launch flags supported by this registrant.
	Flags() []Flag
	// Around wraps app execution according to the parsed launch flags and config.
	Around(ctx context.Context, conn *connect.Client, given Given, run Run) error
}

type Registry struct {
	registrants []Registrant
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Flags() []Flag {
	var flags []Flag
	for _, registrant := range r.registrants {
		flags = append(flags, registrant.Flags()...)
	}
	return flags
}

// Around wraps run in all registered hooks, with the first registered running outermost.
func (r *Registry) Around(ctx context.Context, conn *connect.Client, given Given, run Run) error {
	for _, registrant := range slices.Backward(r.registrants) {
		next := run
		run = func(ctx context.Context) error { return registrant.Around(ctx, conn, given, next) }
	}
	return run(ctx)
}

// Take extracts registered launch flags from leading flag arguments, normalizing by primary spelling. Non-flag leading commands are
// returned unchanged.
func (r *Registry) Take(args []string) ([]string, Given) {
	given := Given{}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args, given
	}
	var rest []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" || !strings.HasPrefix(arg, "-") {
			rest = append(rest, args[i:]...)
			break
		}
		taken := false
		for _, flag := range r.Flags() {
			name, value, inline := strings.Cut(arg, "=")
			if !slices.Contains(flag.Names, name) || inline && flag.Value == "" {
				continue
			}
			taken = true
			switch {
			case flag.Value == "":
				given[flag.Names[0]] = given[flag.Names[0]]
			case inline:
				given[flag.Names[0]] = append(given[flag.Names[0]], value)
			case i+1 < len(args) && !strings.HasPrefix(args[i+1], "-"):
				i++
				given[flag.Names[0]] = append(given[flag.Names[0]], args[i])
			default:
				// Record a missing trailing value as an empty slice so callers detect the flag.
				given[flag.Names[0]] = given[flag.Names[0]]
			}
			break
		}
		if !taken {
			rest = append(rest, arg)
			name, _, inline := strings.Cut(arg, "=")
			if !inline && (name == "-r" || name == "--resume" || name == "-c" || name == "--continue") &&
				i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				rest = append(rest, args[i])
			}
		}
	}
	return rest, given
}

// WithGiven returns a context carrying launch flags parsed ahead of a command.
func WithGiven(ctx context.Context, given Given) context.Context {
	return context.WithValue(ctx, givenKey{}, given)
}

// From returns the launch flags stored in ctx, or nil if absent.
func From(ctx context.Context) Given {
	given, _ := ctx.Value(givenKey{}).(Given)
	return given
}

type givenKey struct{}

type Launch struct {
	Registry
	config *config.Config
	// cleaning is true once shutdown cleanup starts, transferring watchdog responsibility.
	cleaning atomic.Bool
	// backstop returns when another watchdog has ended the process at the latest after a stop begins, nil when none guards it.
	backstop atomic.Pointer[func() time.Duration]
}

func New(cfg *config.Config) *Launch {
	launchconfig.Register(cfg)
	return &Launch{config: cfg}
}

// Signaled arms a 2x exit watchdog when ctx is canceled unless cleanup starts first, using kill to terminate child commands.
func (l *Launch) Signaled(ctx context.Context, kill func(), code func() int) (disarm func()) {
	var mu sync.Mutex
	var timer *time.Timer
	var stopped bool
	stopAfter := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if !stopped {
			timer = l.watchdog(2*l.config.GetDuration(launchconfig.ExitWatchdog), true, kill, code)
		}
	})
	return func() {
		stopAfter()
		mu.Lock()
		stopped = true
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
	}
}

// Cleaning marks shutdown as active and arms the exit watchdog, using kill to terminate child commands.
func (l *Launch) Cleaning(kill func(), code func() int) (disarm func()) {
	l.cleaning.Store(true)
	timer := l.watchdog(l.config.GetDuration(launchconfig.ExitWatchdog), false, kill, code)
	return func() {
		if timer != nil {
			timer.Stop()
		}
	}
}

// Backstopped makes the exit watchdog wait at least as long as backstop returns, so it never cuts short a watchdog that records why a
// stop hung, such as a server's shutdown watchdog.
func (l *Launch) Backstopped(backstop func() time.Duration) {
	l.backstop.Store(&backstop)
}

// watchdog ends the process after after unless it is zero: a stop whose cleanup step is wedged still exits. A signal-armed watchdog
// yields to the one cleanup arms, and neither fires before the backstop handed over by Backstopped.
func (l *Launch) watchdog(after time.Duration, signaled bool, kill func(), code func() int) *time.Timer {
	if after <= 0 {
		return nil
	}
	if backstop := l.backstop.Load(); backstop != nil {
		after = max(after, (*backstop)())
	}
	return time.AfterFunc(after, func() {
		if signaled && l.cleaning.Load() {
			return
		}
		log.Warn().
			Msgf("Exit watchdog fired after %.0fs, forcing process exit (a cleanup step or non-daemon thread is wedged).", after.Seconds())
		if kill != nil {
			kill()
		}
		status := 1
		if code != nil {
			status = code()
		}
		proc.Exit(status)
	})
}
