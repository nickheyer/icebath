// Package trajectories saves session transcripts as training trajectories, manages trajectory files,
// uploads datasets to Hugging Face, and compresses trajectories to a token budget.
package trajectories

import (
	"context"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tokenizers"
	trajectoriesconfig "github.com/lotekrelay/icebath/v2/internal/trajectories/config"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// Trajectory file categories.
const (
	// Saved session transcripts.
	KindTurns  = "turns"
	KindFailed = "failed"
	// Batch evaluation trajectories.
	KindBatch = "batch"
	// Compressed trajectory outputs.
	KindCompressed = "compressed"
)

// File describes a trajectory JSONL file.
type File struct {
	// Full filesystem path.
	Path string
	// Display title (for example, "Batch nightly").
	Title string
	// File category constant.
	Kind string
	// Target path in the Hugging Face dataset (for example, "batches/nightly/trajectories.jsonl").
	Name string
}

type Registrant interface {
	// Files returns existing trajectory files for the given profile.
	Files(cfg *config.Config) []File
}

type Registry struct {
	registrants []Registrant
	// Parent Trajectories host (nil on the root registry).
	host *Trajectories
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the parent Trajectories instance.
func (r *Registry) Host() *Trajectories {
	return r.host
}

func (r *Registry) Files(cfg *config.Config) []File {
	var files []File
	for _, registrant := range r.registrants {
		files = append(files, registrant.Files(cfg)...)
	}
	return files
}

// Told describes a saved trajectory event for metrics.
type Told struct {
	Profile string
	// True if the reply completed normally.
	Completed bool
	Bytes     int
}

// Ended describes a finished compression job event for metrics.
type Ended struct {
	Profile string
	// Final job state (done, stopped, failed).
	State string
	// Job trajectory counts, tokens saved, and elapsed seconds.
	Total, Compressed int
	Saved             int64
	Seconds           float64
}

// Host supplies profile scheduling and emergency-stop pause state to the trajectories service. A pause that stops active work stops
// compressions through Halt, and one that only blocks new work leaves them running: Held is asked only before work starts.
type Host interface {
	Starts(profile string) bool
	Held(profile string) string
	Shifted() <-chan struct{}
}

type Trajectories struct {
	Registry
	config *config.Config
	// Dependencies used for summary generation.
	tasks       *auxiliary.Registry
	providers   *provider.Registry
	transports  *transport.Registry
	credentials *credentials.Registry
	// Tokenizers for counting turn tokens.
	tokenizers *tokenizers.Tokenizers

	mu sync.Mutex
	// Runner host used to gate auto-resume and pause active jobs.
	runner Host
	// Optional callbacks for saved trajectories and finished jobs.
	told  func(Told)
	ended func(Ended)
	// Service context while Hold is active.
	ctx context.Context
	// True after startup job resumption completes.
	up bool
	// Closed while Hold is ready after startup resumption and replaced when Hold exits
	upped chan struct{}
	// Active compression jobs keyed by profile/id.
	live map[string]*job
	// Buffered (size 1) signal channel that wakes Hold to resume interrupted jobs when a pause lifts.
	wake chan struct{}
	// Tracks active compression goroutines for clean shutdown.
	group sync.WaitGroup
	// listeners hear the profile whose compression jobs changed (Listen), listened numbers them, and listening guards both.
	listening sync.Mutex
	listeners map[int]func(profile string)
	listened  int
}

func New(cfg *config.Config, ax *auxiliary.Auxiliary, providers *provider.Registry, transports *transport.Registry,
	accounts *credentials.Registry, tk *tokenizers.Tokenizers) *Trajectories {
	t := &Trajectories{config: cfg, tasks: &ax.Registry, providers: providers, transports: transports, credentials: accounts,
		tokenizers: tk, upped: make(chan struct{}), live: map[string]*job{}, wake: make(chan struct{}, 1)}
	t.Registry.host = t
	trajectoriesconfig.Register(cfg)
	return t
}

// Register adds a registrant and links nested registries to this host.
func (t *Trajectories) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = t
	}
	t.Registry.Register(registrant)
}

// Settings returns the active profile configuration.
func (t *Trajectories) Settings() *config.Config {
	return t.config
}

// Going returns the number of compression jobs currently running.
func (t *Trajectories) Going() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.live)
}

// Bind connects the trajectories service to the runner host for scheduling and pause coordination.
func (t *Trajectories) Bind(host Host) {
	t.mu.Lock()
	t.runner = host
	t.mu.Unlock()
}

// Telling registers callbacks for trajectory saves and finished compression jobs.
func (t *Trajectories) Telling(saved func(Told), ended func(Ended)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.told, t.ended = saved, ended
}
