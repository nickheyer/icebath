// Package trajectories keeps what sessions did as the trajectories training and evaluation tools read: the trajectory of a session saved
// each time one of its replies ends while the settings say so, the files of trajectories every feature keeps, their upload to the person's
// Hugging Face dataset, and their compression to a token budget, a helper model summarizing the middle of each that runs over it
package trajectories

import (
	"context"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
	trajectoriesconfig "github.com/nickheyer/icebath/v2/internal/trajectories/config"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// Kinds of file of trajectories, by what made it
const (
	// The sessions saved as their replies ended in an answer, and those that did not
	KindTurns  = "turns"
	KindFailed = "failed"
	// The trajectories of a batch of the agent run over a dataset
	KindBatch = "batch"
	// What a compression wrote
	KindCompressed = "compressed"
)

// A file of trajectories a feature keeps, one JSON line each
type File struct {
	// Whole path of the file
	Path string
	// What a person calls it, such as "Batch nightly"
	Title string
	// One of the kinds
	Kind string
	// Path an upload puts it at in the person's dataset of trajectories, such as batches/nightly/trajectories.jsonl
	Name string
}

type Registrant interface {
	// Files of trajectories the feature keeps for the profile of the settings, read quickly: those there now
	Files(cfg *config.Config) []File
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Trajectories
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which plugins save trajectories and compress them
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

// A session saved as its reply ended, as the measures of the trajectories count it
type Told struct {
	Profile string
	// Its last reply ended in an answer
	Completed bool
	Bytes     int
}

// A compression that ended, as the measures of the trajectories count it
type Ended struct {
	Profile string
	// Done, stopped, failed
	State string
	// Trajectories it ended with in all and those a summary shortened, the tokens it saved, and how long it ran this time
	Total, Compressed int
	Saved             int64
	Seconds           float64
}

type Trajectories struct {
	Registry
	config *config.Config
	// What the summaries of the compressor are asked of: the helper tasks, the providers of the profiles, their clients and accounts, and
	// what the calls learn as they go
	tasks       *auxiliary.Registry
	providers   *provider.Registry
	transports  *transport.Registry
	credentials *credentials.Registry
	learned     *auxiliary.State
	// Tokenizers of the models, which count the tokens of each turn
	tokenizers *tokenizers.Tokenizers

	mu sync.Mutex
	// Told of each session saved and each compression that ended, nil until the measures hand their functions over
	told  func(Told)
	ended func(Ended)
	// Context of the service of the compressions while it runs here, nil before it started and once it stopped
	ctx context.Context
	// The service runs here and went on with the compressions icebath's stop interrupted, so what follows one finds it going
	up bool
	// Compressions going on here, by profile and id
	live map[string]*job
	// The compressions going on, which the service waits for as it stops
	group sync.WaitGroup
}

func New(cfg *config.Config, ax *auxiliary.Auxiliary, providers *provider.Registry, transports *transport.Registry,
	accounts *credentials.Registry, tk *tokenizers.Tokenizers) *Trajectories {
	t := &Trajectories{config: cfg, tasks: &ax.Registry, providers: providers, transports: transports, credentials: accounts,
		learned: auxiliary.NewState(), tokenizers: tk, live: map[string]*job{}}
	t.Registry.host = t
	trajectoriesconfig.Register(cfg)
	return t
}

// Adds a registrant; a registry nested in the host reaches it through Host
func (t *Trajectories) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = t
	}
	t.Registry.Register(registrant)
}

// Settings of the profile in use, through which those of every profile are read
func (t *Trajectories) Settings() *config.Config {
	return t.config
}

// Compressions going on in this icebath
func (t *Trajectories) Going() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.live)
}

// Hands over what the measures of the trajectories are told of each session saved and of each compression that ended
func (t *Trajectories) Telling(saved func(Told), ended func(Ended)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.told, t.ended = saved, ended
}
