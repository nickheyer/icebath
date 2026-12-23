package terminal

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/device/bridge"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type registrant struct {
	bridge *bridge.Bridge
}

func Register(registry *terminal.Registry, b *bridge.Bridge) {
	registry.Register(registrant{bridge: b})
}

// Backends registers the user's own computer as a bound backend: only a device="user" call reaches it, and terminal.backend never names
// it. Like the SDK backends it starts no local process: each command is one exec request to the window that declared the device, run with
// that computer's POSIX shell, so the shared shell's snapshot, working folder and timeouts, and every file tool that runs through it,
// work there unchanged.
func (r registrant) Backends() []terminal.Backend {
	return []terminal.Backend{{
		Name:   bridge.Name,
		Title:  "User's computer",
		About:  "The computer the user chats from, offered by their icebath client",
		Where:  "the user's own computer",
		Remote: true,
		Bound:  true,
		Cwd:    "~",
		Create: r.create,
	}}
}

// Bind pins a device="user" call to the user's computer: every environment the call acquires is the device environment it was routed to.
func (r registrant) Bind(ctx context.Context, cfg *config.Config, _ string) (string, string, bool) {
	key, ok := bridge.Binding(ctx, cfg.Profile())
	if !ok {
		return "", "", false
	}
	return bridge.Name, key, true
}

// create builds the environment for a device environment key. It never falls back to this machine: without a route registered for the
// key it refuses.
func (r registrant) create(ctx context.Context, spec *terminal.Spec) (terminal.Environment, error) {
	profile := spec.Config.Profile()
	key := strings.TrimPrefix(spec.Key, profile+"/"+bridge.Name+"/")
	route := r.bridge.EnvRoute(profile, key)
	if route == nil {
		return nil, errors.New("The user's computer is not connected to this chat, so nothing can run there.")
	}
	device := route.Device()
	windows := device.OS == "windows"
	run := &runner{route: route, windows: windows, temp: cmp.Or(shellPath(device.TempDir, windows), "/tmp")}
	shell := terminal.NewShell(spec, run, terminal.ShellOptions{
		Backend:       bridge.Name,
		Cwd:           cmp.Or(shellPath(device.Cwd, windows), "~"),
		Timeout:       spec.Timeout,
		Persist:       true,
		SessionScoped: true,
	})
	if home := shellPath(device.Home, windows); strings.HasPrefix(home, "/") {
		shell.StampHome(strings.TrimRight(home, "/"))
	}
	shell.Init(ctx)
	return &environment{Shell: shell, route: route, windows: windows}, nil
}

// runner sends each command to the user's computer as one exec request.
type runner struct {
	route   *bridge.Route
	windows bool
	temp    string
}

// Admit settles the grant a command starts under before the shell starts the command's timer: the grant of the call that runs it, or
// the route's standing grant for work outside a call, which is asked for here when none is held. A poll allows seconds while a
// consent prompt waits for the user, so asking under the timer would time the poll out and raise the prompt again on the next one. A
// command the computer has not allowed never starts, and its result says so the way a refused exec does.
func (r *runner) Admit(ctx context.Context) *terminal.Result {
	if grant, _ := r.route.Grant(ctx); grant != "" {
		return nil
	}
	return &terminal.Result{Output: bridge.NotRunPrefix + ": it has not allowed this action]", Code: bridge.NotRunCode}
}

// Run sends script under the grant of the call that runs it, or the route's standing grant for work outside a call, which Admit
// settled before the command's timer started.
func (r *runner) Run(ctx context.Context, script string, login bool, timeout time.Duration, stdin *string) (terminal.Proc, error) {
	grant, renew := r.route.Grant(ctx)
	id := strs.Random(32)
	stopped := make(chan struct{})
	var once sync.Once
	command := bridge.Command{ID: id, Script: script, Login: login, Timeout: timeout, Stdin: stdin}
	return terminal.NewFuncProc(func() (string, int) {
		return r.route.Exec(ctx, command, grant, renew, stopped)
	}, func() {
		once.Do(func() { close(stopped) })
		go r.route.Cancel(id)
	})
}

func (r *runner) Kill(p terminal.Proc)      { p.Kill() }
func (r *runner) ForceKill(p terminal.Proc) { p.Kill() }

// Cleanup stops nothing on this side: the client owns its processes and ends them with the chat.
func (r *runner) Cleanup(bool) error { return nil }

// TempDir is the temporary folder on the user's computer, in its shell's form, where the shell's snapshot files go.
func (r *runner) TempDir() string { return r.temp }

func (r *runner) QuoteCwd(cwd string) string   { return terminal.QuoteCwd(shellPath(cwd, r.windows)) }
func (r *runner) QuotePath(path string) string { return strs.Quote(shellPath(path, r.windows)) }
