// Package peers manages named remote icebath connections per profile, storing server URLs in config and API keys in the profile .env file.
package peers

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	peersconfig "github.com/lotekrelay/icebath/v2/internal/peers/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Field length limits for peer entries.
const (
	maxName = 64
	maxNote = 500
	maxKey  = 4096
)

// shape validates peer names: lowercase letters, digits, dashes, and underscores, starting with a letter or digit.
var shape = lazyRegexp(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// ErrNoPeer is returned when a named peer does not exist in the profile registry.
var ErrNoPeer = errors.New("Unknown peer. Run /peers to list configured peers.")

type Registrant interface {
	// Needs returns user-facing descriptions of resources using peer in cfg. Non-empty needs block peer removal
	Needs(cfg *config.Config, peer string) []string
}

type Registry struct {
	registrants []Registrant
	// host points to the owning Peers instance (nil on the root host)
	host *Peers
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Needs aggregates removal blockers for peer across all registrants.
func (r *Registry) Needs(cfg *config.Config, peer string) []string {
	var out []string
	for _, registrant := range r.registrants {
		out = append(out, registrant.Needs(cfg, peer)...)
	}
	return out
}

// Host returns the parent Peers instance for nested plugin registries.
func (r *Registry) Host() *Peers {
	return r.host
}

// Prober declares capability endpoints used during peer health checks.
type Prober interface {
	// Routes maps endpoint paths to capability descriptions
	Routes() map[string]string
}

// all flattens nested registries into a single slice of registrants.
func (r *Registry) all() []Registrant {
	var out []Registrant
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.all()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// Routes aggregates capability descriptions across all Prober registrants.
func (r *Registry) Routes() map[string]string {
	out := map[string]string{}
	for _, registrant := range r.all() {
		if prober, ok := registrant.(Prober); ok {
			for route, does := range prober.Routes() {
				out[route] = does
			}
		}
	}
	return out
}

// Peers manages remote peer connections for all profiles, and the runs this server started on peers.
type Peers struct {
	Registry
	config *config.Config
	// runs guards what follows: the stop of every followed run keyed by followKey, the listeners of changes to kept runs and the
	// number the last one got, and whether the peers closed.
	runs      sync.Mutex
	followed  map[string]context.CancelFunc
	listeners map[int]func(profile string)
	listened  int
	closed    bool
	// ctx ends every follower when the peers close (cancel), and following counts the followers Close waits for.
	ctx       context.Context
	cancel    context.CancelFunc
	following sync.WaitGroup
}

func New(cfg *config.Config) *Peers {
	peersconfig.Register(cfg)
	p := &Peers{config: cfg}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.Registry.host = p
	return p
}

// Register adds a registrant, linking nested plugin registries to this host.
func (p *Peers) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = p
	}
	p.Registry.Register(registrant)
}

// Peer describes a configured remote icebath connection.
type Peer struct {
	// Name is the lowercase identifier (up to 64 chars)
	Name string
	// URL is the base server address without a trailing slash
	URL string
	// Profile is the remote profile name (empty uses the server default)
	Profile string
	Note    string
	// Keyed reports whether an API key is stored in .env
	Keyed bool
}

// Target identifies a resolved peer and remote profile for API calls.
type Target struct {
	Peer Peer
	// Profile is the target remote profile (empty uses the server default)
	Profile string
	// Base is the peer URL with /p/<profile> appended when Profile is set
	Base string
	key  string
	cfg  *config.Config
}

// String returns the target label as "<peer>" or "<peer>/<profile>".
func (t Target) String() string {
	if t.Profile == "" || t.Profile == t.Peer.Profile {
		return t.Peer.Name
	}
	return t.Peer.Name + "/" + t.Profile
}

// KeyVariable returns the .env variable name storing the API key for name.
func KeyVariable(name string) string {
	return peersconfig.KeyPrefix + strings.ToUpper(strings.ReplaceAll(name, "-", "_")) + "_KEY"
}

// named validates and normalizes a peer name.
func named(text string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(text))
	if !shape().MatchString(name) {
		return "", fmt.Errorf("Invalid peer name %s. Use up to %d lowercase letters, digits, dashes, or underscores, starting with a letter or digit.",
			strs.Typed(text), maxName)
	}
	return name, nil
}

// Address validates and normalizes a peer server URL.
func Address(text string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(text), "/")
	parsed, err := url.Parse(trimmed)
	switch {
	case err != nil, parsed.Scheme != "http" && parsed.Scheme != "https", parsed.Host == "":
		return "", fmt.Errorf("Invalid server URL %s. Use an http:// or https:// address such as http://spark.lan:7433.",
			strs.Typed(text))
	case parsed.User != nil:
		return "", errors.New("Peer URLs cannot include credentials. Enter the key in the key field.")
	case parsed.RawQuery != "" || parsed.Fragment != "":
		return "", errors.New("Peer URLs cannot include query parameters or fragments.")
	}
	return trimmed, nil
}

// List returns all peers configured for cfg, sorted by name.
func (p *Peers) List(cfg *config.Config) ([]Peer, error) {
	table := cast.ToStringMap(cfg.Get(peersconfig.List))
	names := make([]string, 0, len(table))
	for name := range table {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]Peer, 0, len(names))
	for _, name := range names {
		out = append(out, entry(cfg, name, table[name]))
	}
	return out, nil
}

// entry builds a Peer from a raw config map entry.
func entry(cfg *config.Config, name string, value any) Peer {
	fields := cast.ToStringMapString(value)
	return Peer{Name: name, URL: strings.TrimRight(strings.TrimSpace(fields[peersconfig.URL]), "/"),
		Profile: strings.TrimSpace(fields[peersconfig.Profile]), Note: strings.TrimSpace(fields[peersconfig.Note]),
		Keyed: strings.TrimSpace(cfg.Getenv(KeyVariable(name))) != ""}
}

// Peer returns the named peer in cfg, or ErrNoPeer if not found.
func (p *Peers) Peer(cfg *config.Config, name string) (Peer, error) {
	name, err := named(name)
	if err != nil {
		return Peer{}, err
	}
	value, ok := cast.ToStringMap(cfg.Get(peersconfig.List))[name]
	if !ok {
		return Peer{}, absent(fmt.Sprintf("Unknown peer %q in profile %s. Run /peers to list configured peers.", name,
			cfg.Profile()))
	}
	return entry(cfg, name, value), nil
}

// absent wraps a peer-not-found message while matching ErrNoPeer.
type absent string

func (a absent) Error() string      { return string(a) }
func (absent) Is(target error) bool { return target == ErrNoPeer }

// Save creates or updates a peer entry and stores key in .env when non-empty. Returns the saved peer and whether it is new.
func (p *Peers) Save(cfg *config.Config, peer Peer, key string) (Peer, bool, error) {
	name, err := named(peer.Name)
	if err != nil {
		return Peer{}, false, err
	}
	address, err := Address(peer.URL)
	if err != nil {
		return Peer{}, false, err
	}
	there := strings.TrimSpace(peer.Profile)
	if there != "" && !config.Named(there) {
		return Peer{}, false, fmt.Errorf("Invalid profile name %s. Use lowercase letters, digits, dashes, and underscores.",
			strs.Typed(there))
	}
	note := strings.TrimSpace(peer.Note)
	if len([]rune(note)) > maxNote {
		return Peer{}, false, fmt.Errorf("Peer note cannot exceed %d characters.", maxNote)
	}
	key = strings.TrimSpace(key)
	switch {
	case len(key) > maxKey:
		return Peer{}, false, fmt.Errorf("Peer key cannot exceed %d characters.", maxKey)
	case strings.ContainsAny(key, "\r\n\t "):
		return Peer{}, false, errors.New("Peer key cannot contain spaces or line breaks.")
	}
	_, known := cast.ToStringMap(cfg.Get(peersconfig.List))[name]
	fields := map[string]any{peersconfig.URL: address}
	if there != "" {
		fields[peersconfig.Profile] = there
	}
	if note != "" {
		fields[peersconfig.Note] = note
	}
	if err := cfg.SetNamed(peersconfig.List, fields, name); err != nil {
		return Peer{}, false, err
	}
	if key != "" {
		if err := cfg.SaveEnv(KeyVariable(name), key); err != nil {
			return Peer{}, false, fmt.Errorf("Saved peer %s, but failed to write key to .env: %s", name,
				strs.Sentence(err.Error()))
		}
	}
	saved, err := p.Peer(cfg, name)
	return saved, !known, err
}

// Remove deletes a peer and its .env key unless another feature still depends on it.
func (p *Peers) Remove(cfg *config.Config, name string) error {
	found, err := p.Peer(cfg, name)
	if err != nil {
		return err
	}
	if needs := p.Needs(cfg, found.Name); len(needs) > 0 {
		return fmt.Errorf("Cannot remove peer %s while %s uses it.", found.Name, strs.And(needs))
	}
	if err := cfg.SetNamed(peersconfig.List, nil, found.Name); err != nil {
		return err
	}
	if _, err := cfg.RemoveEnv(KeyVariable(found.Name)); err != nil {
		return fmt.Errorf("Removed peer %s, but its key remains in .env as %s: %s", found.Name,
			KeyVariable(found.Name), strs.Sentence(err.Error()))
	}
	return nil
}

// Target resolves a "<peer>" or "<peer>/<profile>" spec into a callable Target.
func (p *Peers) Target(cfg *config.Config, spec string) (Target, error) {
	name, there, _ := strings.Cut(strings.TrimSpace(spec), "/")
	if strings.TrimSpace(name) == "" {
		return Target{}, errors.New("Specify a peer name, optionally followed by /profile (for example, spark/coder).")
	}
	found, err := p.Peer(cfg, name)
	if err != nil {
		return Target{}, err
	}
	there = strings.ToLower(strings.TrimSpace(there))
	if there != "" && !config.Named(there) {
		return Target{}, fmt.Errorf("%s is not a valid profile name on %s.", strs.Typed(there), found.Name)
	}
	if found.URL == "" {
		return Target{}, fmt.Errorf("Peer %s is missing a server URL. Set it with /peers set %s.", found.Name, found.Name)
	}
	key := strings.TrimSpace(cfg.Getenv(KeyVariable(found.Name)))
	if key == "" {
		return Target{}, fmt.Errorf("Peer %s is missing an API key. Set it with /peers set %s --key, or add %s to profile %s .env.",
			found.Name, found.Name, KeyVariable(found.Name), cfg.Profile())
	}
	target := Target{Peer: found, Profile: strs.Filled(there, found.Profile), Base: found.URL, key: key, cfg: cfg}
	if target.Profile != "" {
		target.Base += "/p/" + url.PathEscape(target.Profile)
	}
	return target, nil
}

// Located pairs a profile name with a matching peer entry.
type Located struct {
	Profile string
	Peer    Peer
}

// Find returns all peers across profiles matching address, with keyed peers first.
func (p *Peers) Find(address string) []Located {
	wanted, err := Address(address)
	if err != nil {
		return nil
	}
	names, err := profile.Names(p.config)
	if err != nil {
		return nil
	}
	var keyed, bare []Located
	for _, name := range names {
		cfg := p.config.In(name)
		listed, err := p.List(cfg)
		if err != nil {
			continue
		}
		for _, peer := range listed {
			if !strings.EqualFold(peer.URL, wanted) {
				continue
			}
			if peer.Keyed {
				keyed = append(keyed, Located{Profile: name, Peer: peer})
			} else {
				bare = append(bare, Located{Profile: name, Peer: peer})
			}
		}
	}
	return append(keyed, bare...)
}
