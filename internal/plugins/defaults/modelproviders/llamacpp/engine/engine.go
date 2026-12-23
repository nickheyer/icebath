// Package engine manages the local llama.cpp server, models, downloads, and hardware budgets.
package engine

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tokenizers"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Purpose identifies the managed server in the process registry.
const Purpose = "local-models"

// Engine manages local llama.cpp models, downloads, and the shared server process.
type Engine struct {
	config     *config.Config
	packages   *packages.Packages
	terminal   *terminal.Terminal
	providers  *provider.Registry
	tokenizers *tokenizers.Tokenizers
	// archs stores per-architecture load behavior learned from server logs.
	archs architectures

	mu sync.Mutex
	// Cached model header facts keyed by path, valid while file size and mtime remain unchanged.
	facts map[string]facts
	// Active and recent background jobs for this process, oldest first.
	jobs []*Job
	// Loading progress per model ID.
	loading map[string]Progress
	// Last request time per model ID, persisted for idle-unload tracking.
	used map[string]time.Time
	// Supervisor error message when server supervision is unhealthy. Empty when healthy.
	unready string
	// Process-local lock serializing server startup alongside the cross-process lock.
	starting sync.Mutex
	// spawned wakes the supervisor when this process starts a new server.
	spawned chan struct{}
	// reading tracks cache paths currently refreshing from Hugging Face.
	reading map[string]bool
	// changed closes, and a fresh channel takes its place, each time a job starts, moves, pauses or ends.
	changed chan struct{}
	// shifted closes, and a fresh channel takes its place, each time something the overview shows changes, apart from the readings of
	// the computer.
	shifted chan struct{}
	// restocked closes, and a fresh channel takes its place, each time the catalog or what its fits are judged by changes.
	restocked chan struct{}
}

func New(cfg *config.Config, pk *packages.Packages, tm *terminal.Terminal, providers *provider.Registry, tk *tokenizers.Tokenizers) *Engine {
	return &Engine{config: cfg, packages: pk, terminal: tm, providers: providers, tokenizers: tk, facts: map[string]facts{},
		loading: map[string]Progress{}, used: map[string]time.Time{}, spawned: make(chan struct{}, 1), reading: map[string]bool{},
		changed: make(chan struct{}), shifted: make(chan struct{}), restocked: make(chan struct{})}
}

// wake closes signal and puts a fresh channel in its place, which wakes every watcher waiting on it. The caller holds e.mu.
func wake(signal *chan struct{}) {
	close(*signal)
	*signal = make(chan struct{})
}

// notify wakes the watchers of jobs. The caller holds e.mu.
func (e *Engine) notify() {
	wake(&e.changed)
}

// shift wakes the watchers of the overview.
func (e *Engine) shift() {
	e.mu.Lock()
	wake(&e.shifted)
	e.mu.Unlock()
}

// restock wakes the watchers of the catalog.
func (e *Engine) restock() {
	e.mu.Lock()
	wake(&e.restocked)
	e.mu.Unlock()
}

// JobsChanged returns a channel that closes the next time a job starts, moves, pauses or ends. A watcher takes the channel before it
// reads the jobs, so no change between the read and the wait goes unseen.
func (e *Engine) JobsChanged() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.changed
}

// OverviewChanged returns a channel that closes the next time something Overview reports changes in this process: the server starts
// or stops, a model loads, unloads, is used, downloaded or deleted, a preset or a learned fact changes, an engine fails or is cleared,
// or supervision changes. Jobs have JobsChanged, and the readings of the computer change without a signal.
func (e *Engine) OverviewChanged() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.shifted
}

// CatalogChanged returns a channel that closes the next time something Fits depends on changes in this process: the catalog is
// refreshed, a model is downloaded or deleted, an engine is installed, fails or is cleared, the server starts or stops, a speed is
// measured or an architecture's needs are learned.
func (e *Engine) CatalogChanged() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.restocked
}

// Dir returns the shared localmodels state directory for the settings root.
func (e *Engine) Dir() string {
	return filepath.Join(e.config.Dir(), "localmodels")
}

// ModelsDir returns the resolved local models directory.
func (e *Engine) ModelsDir() string {
	return fsx.Resolved(e.config.GetPath(llamacppconfig.ModelsDir))
}

// AssetsDir returns the directory for auxiliary files such as vision projectors and draft models.
func (e *Engine) AssetsDir() string {
	return filepath.Join(e.ModelsDir(), "assets")
}

// LogPath returns the path to the managed llama-server log file.
func (e *Engine) LogPath() string {
	return filepath.Join(e.config.Dir(), "logs", "llama-server.log")
}

// Enabled reports whether autostart is enabled for local models.
func (e *Engine) Enabled() bool {
	return e.config.GetBool(llamacppconfig.Enabled)
}

// port returns the configured server port (1-65535).
func (e *Engine) port() int {
	return e.config.GetInt(llamacppconfig.Port)
}

// Address returns the server API base URL and API key.
func (e *Engine) Address() (string, string) {
	key, _ := e.key()
	if record, ok := e.Running(); ok {
		return record.Base(), key
	}
	return fmt.Sprintf("http://127.0.0.1:%d/v1", e.port()), key
}

// Managed reports whether base points to icebath's managed local server rather than an external server.
func (e *Engine) Managed(base string) bool {
	parsed, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return false
	}
	host, port := parsed.Hostname(), parsed.Port()
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return false
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return false
	}
	if record, ok := e.record(); ok && record.Port == n {
		return true
	}
	return n == e.port()
}

// battery returns the active battery policy (full performance, power saving, or paused).
func (e *Engine) battery() string {
	choice := e.config.GetString(llamacppconfig.OnBattery)
	if choice == llamacppconfig.BatteryFull || choice == "" {
		return llamacppconfig.BatteryFull
	}
	if b, ok := proc.ReadBattery(); ok && b.Draining {
		return choice
	}
	return llamacppconfig.BatteryFull
}

// IdleUnload returns the idle timeout before unloading a model (1 minute in power-saving mode).
func (e *Engine) IdleUnload() time.Duration {
	if e.battery() == llamacppconfig.BatterySaving {
		return time.Minute
	}
	return e.config.GetDuration(llamacppconfig.IdleUnload)
}

// onBattery says why local models do not run while the computer runs on battery power.
const onBattery = "This computer runs on battery power, and On battery in /settings llamacpp is set to pause local models until it is " +
	"plugged in."

// refused returns a non-retriable API error with fallback enabled.
func refused(model, text string, kind provider.ErrorKind) error {
	no, yes := false, true
	return &provider.APIError{Provider: llamacppconfig.Title, Model: model, Kind: kind, Message: text, Own: true, Retry: &no, Fallback: &yes}
}

// Prepare ensures the managed server is running and the target model is loaded with an adequate context window before sending a request.
func (e *Engine) Prepare(ctx context.Context, cfg *config.Config, route provider.Route, request *provider.Request,
	emit provider.StreamFunc) (provider.Route, error) {
	if !e.Managed(route.BaseURL) {
		return route, nil
	}
	model := route.Model
	if request != nil && request.Model != "" {
		model = request.Model
	}
	wait := func(text string) { _ = emit(provider.StreamEvent{Kind: provider.EventWait, Text: text}) }
	defer wait("")
	if e.battery() == llamacppconfig.BatteryPause {
		return route, refused(model, onBattery, provider.ErrServer)
	}
	found, ok := e.Model(model)
	switch {
	case !ok:
		return route, refused(model, fmt.Sprintf("llama.cpp model %s is not downloaded. Download it with /llamacpp download <repository>, or "+
			"pick a downloaded model from /llamacpp models.", model), provider.ErrModelNotFound)
	case found.Problem != "":
		return route, refused(model, fmt.Sprintf("Cannot load llama.cpp model %s: %s Run /llamacpp delete %s and download it again.", model,
			found.Problem, model), provider.ErrModelNotFound)
	case found.Needs != "":
		return route, refused(model, needsText(found), provider.ErrServer)
	}
	record, running := e.Running()
	if !running {
		if !e.Enabled() {
			return route, refused(model, "The llama.cpp server is not running and Autostart is off. Run /llamacpp start, or turn on Autostart "+
				"in /settings llamacpp.", provider.ErrServer)
		}
		wait("Starting the local model server.")
		var err error
		if record, err = e.Start(ctx, cfg, wait); err != nil {
			return route, refused(model, err.Error(), provider.ErrServer)
		}
	}
	// Count request tokens using the model's GGUF tokenizer and chat template.
	tokens := 0
	if request != nil {
		counted := route
		counted.Model = model
		tokens = e.tokenizers.Local(ctx, cfg, counted, tokenizers.Request{Messages: request.Messages, Tools: request.Tools},
			e.tokenizers.ImagePrice(cfg, counted)).Tokens
	}
	if err := e.grow(ctx, record, found, tokens, wait); err != nil {
		return route, refused(model, err.Error(), provider.ErrServer)
	}
	if err := e.Load(ctx, record, model, func(p Progress) { wait(p.Line(model)) }); err != nil {
		if ctx.Err() != nil {
			return route, ctx.Err()
		}
		return route, refused(model, err.Error(), provider.ErrServer)
	}
	e.touch(model)
	key, err := e.key()
	if err != nil {
		return route, refused(model, err.Error(), provider.ErrServer)
	}
	route.BaseURL, route.APIKey = record.Base(), key
	return route, nil
}

// serving returns the backend name and binary path of the running or selected engine.
func (e *Engine) serving() (string, string) {
	if record, ok := e.Running(); ok {
		return record.Backend, record.Binary
	}
	if pick, ok := e.Pick(); ok {
		return pick.Backend.Name, pick.Binary
	}
	return "", ""
}
