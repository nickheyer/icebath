// The local models of this computer: llama.cpp's server started for a session that asks for a model, kept on a port of this computer
// alone with a key of its own and shared by every icebath of the settings folder; the models it serves, kept in a folder every profile
// shares and launched with a window and a share of the graphics this computer's memory holds; the downloads and installs that bring them;
// and other servers of models a person runs themselves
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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/catalog"
	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// What the ledger records the server as
const Purpose = "local-models"

// The local models of the settings folder and what this process does with them
type Engine struct {
	config     *config.Config
	packages   *packages.Packages
	terminal   *terminal.Terminal
	providers  *provider.Registry
	tokenizers *tokenizers.Tokenizers
	catalog    *catalog.Catalog

	mu sync.Mutex
	// Facts of the model files read, by path, kept while the file's size and time stay
	facts map[string]facts
	// Jobs of this process, oldest first
	jobs []*Job
	// Models being loaded, by id, and how far each is
	loading map[string]Progress
	// When this process last sent each model a request, kept to the file every icebath writes in turn
	used map[string]time.Time
	// Why the supervision of the server is not well now, empty when it is
	unready string
	// One start of the server at a time in this process, beside the lock every icebath takes
	starting sync.Mutex
}

func New(cfg *config.Config, pk *packages.Packages, tm *terminal.Terminal, providers *provider.Registry, tk *tokenizers.Tokenizers) *Engine {
	return &Engine{config: cfg, packages: pk, terminal: tm, providers: providers, tokenizers: tk, facts: map[string]facts{},
		loading: map[string]Progress{}, used: map[string]time.Time{}}
}

// Folder of the server's record, key, presets and the rest every icebath of the settings folder shares
func (e *Engine) Dir() string {
	return filepath.Join(e.config.Dir(), "localmodels")
}

// Folder the models are kept in: the settings', else the models folder of the settings folder
func (e *Engine) ModelsDir() string {
	if dir := strings.TrimSpace(e.config.GetString(llamacppconfig.ModelsDir)); dir != "" {
		return fsx.Resolved(fsx.ExpandHome(dir))
	}
	return filepath.Join(e.config.Dir(), "models")
}

// Folder of the companions of the models, the projectors of images and the drafts, which the server never mistakes for models
func (e *Engine) AssetsDir() string {
	return filepath.Join(e.ModelsDir(), "assets")
}

// Log of the server's output
func (e *Engine) LogPath() string {
	return filepath.Join(e.config.Dir(), "logs", "llama-server.log")
}

// The catalog of models a person picks from
func (e *Engine) Catalog() *catalog.Catalog {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.catalog == nil {
		e.catalog = catalog.New(e.Dir())
	}
	return e.catalog
}

// Whether icebath starts the server by itself for a session that uses a local model
func (e *Engine) Enabled() bool {
	return e.config.GetBool(llamacppconfig.Enabled)
}

// Port the server takes: the settings', else the default
func (e *Engine) port() int {
	if port := e.config.GetInt(llamacppconfig.Port); port > 0 && port < 65536 {
		return port
	}
	return llamacppconfig.DefaultPort
}

// Where the server answers and the key it takes: the running one's address, else the one it starts at
func (e *Engine) Address() (string, string) {
	key, _ := e.key()
	if record, ok := e.Running(); ok {
		return record.Base(), key
	}
	return fmt.Sprintf("http://127.0.0.1:%d/v1", e.port()), key
}

// Whether an address is the server's: this computer at the port it runs on or starts at, as opposed to a server a person runs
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

// What the battery asks of the models now: as on power, lighter, or none loaded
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

// How long a model stays loaded with nothing asking it: a minute on battery when saving power, else the settings'
func (e *Engine) idleUnload() time.Duration {
	if e.battery() == llamacppconfig.BatterySaving {
		return time.Minute
	}
	return e.config.GetDuration(llamacppconfig.IdleUnload)
}

// A failure of a request to a local model, said in words, after which the session moves to its fallback model where it has one
func refused(model, text string, kind provider.ErrorKind) error {
	no, yes := false, true
	return &provider.APIError{Provider: llamacppconfig.Title, Model: model, Kind: kind, Message: text, Own: true, Retry: &no, Fallback: &yes}
}

// Readies the server for a request to a local model before it goes out: the server started where it is not running and the settings let
// it start by itself, the model given a larger window when the session fills the one it has, the model loaded with its progress told in
// place of the request's line. A route to a server a person runs is left as it is. The route on the server as it runs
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
		return route, refused(model, "This computer runs on battery, and local models wait until it is plugged in, as On battery in /local says.",
			provider.ErrServer)
	}
	found, ok := e.Model(model)
	switch {
	case !ok:
		return route, refused(model, fmt.Sprintf("The local model %s is not on this computer. Download it in /local, or pick one that is.", model),
			provider.ErrModelNotFound)
	case found.Problem != "":
		return route, refused(model, fmt.Sprintf("The local model %s can't be loaded: %s Download it again in /local.", model, found.Problem),
			provider.ErrModelNotFound)
	}
	record, running := e.Running()
	if !running {
		if !e.Enabled() {
			return route, refused(model, "The local model server is not running, and Start by itself is off. Start it in /local, or turn Start by "+
				"itself on there.", provider.ErrServer)
		}
		wait("Starting the local model server.")
		var err error
		if record, err = e.Start(ctx, cfg, wait); err != nil {
			return route, refused(model, err.Error(), provider.ErrServer)
		}
	}
	// The tokens of the request as the model's own tokenizer, read from its file, counts them with its chat template around them
	tokens := 0
	if request != nil {
		counted := route
		counted.Model = model
		tokens = e.tokenizers.Local(ctx, cfg, counted, tokenizers.Request{Messages: request.Messages, Tools: request.Tools}).Tokens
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

// The backend and the program of the engine in use: the running server's, else the one a start would take; empty when none is installed
func (e *Engine) serving() (string, string) {
	if record, ok := e.Running(); ok {
		return record.Backend, record.Binary
	}
	if pick, ok := e.Pick(); ok {
		return pick.Backend.Name, pick.Binary
	}
	return "", ""
}
