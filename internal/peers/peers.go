// Package peers keeps the other icebaths each profile reaches over their HTTP API, by the name the profile gives each: the address of the
// server, the profile there and the key that profile takes. Features reach a peer through it with that key, as the rooms do when they
// seat a profile of a peer or share a room with one, and a person starts runs there, follows them and stops them
package peers

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	peersconfig "github.com/nickheyer/icebath/v2/internal/peers/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most characters of the name of a peer, of its note, and of a key it takes
const (
	maxName = 64
	maxNote = 500
	maxKey  = 4096
)

// Shape of the name of a peer: lower case letters, digits, dashes and underscores, starting with a letter or a digit
var shape = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// No peer of the name is in the registry of the profile
var ErrNoPeer = errors.New("There is no peer of that name. /peers lists the peers of this profile.")

type Registrant interface {
	// What of the feature counts on the peer of the profile, each in words a person reads, such as a room shared with it; none for a
	// feature that counts on none. A peer something counts on is not removed
	Needs(cfg *config.Config, peer string) []string
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Peers
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// What of every registrant counts on the peer of the profile
func (r *Registry) Needs(cfg *config.Config, peer string) []string {
	var out []string
	for _, registrant := range r.registrants {
		out = append(out, registrant.Needs(cfg, peer)...)
	}
	return out
}

// Host the registry is nested in, through which plugins reach the peers of each profile
func (r *Registry) Host() *Peers {
	return r.host
}

// Registrant that reaches peers through routes of its own, which a check of a peer says the peer serves or not
type Prober interface {
	// What each route of the feature lets a peer do, by the name the API of an icebath lists the route under, in words that follow can,
	// such as seat its profiles in your rooms
	Routes() map[string]string
}

// Every registrant, those of nested registries in their place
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

// What the routes of every registrant that has some let it do with a peer, by the name each is listed under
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

// The peers of the profiles of this computer
type Peers struct {
	Registry
	config *config.Config
}

func New(cfg *config.Config) *Peers {
	peersconfig.Register(cfg)
	p := &Peers{config: cfg}
	p.Registry.host = p
	return p
}

// Adds a registrant; a registry nested in the host reaches it through Host
func (p *Peers) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = p
	}
	p.Registry.Register(registrant)
}

// Another icebath a profile reaches over its HTTP API, by the name the profile gives it
type Peer struct {
	// Lower case letters, digits, dashes and underscores, 64 at most
	Name string
	// Address of its server, such as http://spark.lan:7433, no slash at the end
	URL string
	// Profile there the peer stands for, empty for the one its server runs on
	Profile string
	Note    string
	// A key is kept for it
	Keyed bool
}

// A bot of a peer as a request reaches it
type Target struct {
	Peer Peer
	// Profile addressed there: the one the target named, else the peer's own; empty for the one its server runs on
	Profile string
	// Address the routes of that profile are under: the peer's URL, with /p/<profile> when a profile is addressed
	Base string
	// Key the profile there takes, and the environment of the profile here the requests are made in
	key string
	cfg *config.Config
}

// What a target is called as a person reads it: the peer, and the profile after a slash where one is addressed
func (t Target) String() string {
	if t.Profile == "" || t.Profile == t.Peer.Profile {
		return t.Peer.Name
	}
	return t.Peer.Name + "/" + t.Profile
}

// Variable of a profile's .env that holds the key of the peer of the name
func KeyVariable(name string) string {
	return peersconfig.KeyPrefix + strings.ToUpper(strings.ReplaceAll(name, "-", "_")) + "_KEY"
}

// The name of a peer as typed, in lower case; a refusal for one that can't be a name
func named(text string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(text))
	if !shape.MatchString(name) {
		return "", fmt.Errorf("%s can't be the name of a peer. Use up to %d lower case letters, digits, dashes and underscores, starting "+
			"with a letter or a digit.", strs.Typed(text), maxName)
	}
	return name, nil
}

// The address of a server as typed, with no slash at the end; a refusal for one that is no http or https address of a host
func Address(text string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(text), "/")
	parsed, err := url.Parse(trimmed)
	switch {
	case err != nil, parsed.Scheme != "http" && parsed.Scheme != "https", parsed.Host == "":
		return "", fmt.Errorf("%s is no address of a server. Give it as http:// or https:// and the host, such as http://spark.lan:7433.",
			strs.Typed(text))
	case parsed.User != nil:
		return "", errors.New("The address of a peer holds no user or password. Its key goes in its own field.")
	case parsed.RawQuery != "" || parsed.Fragment != "":
		return "", errors.New("The address of a peer ends at its host and path, with no ? or # part.")
	}
	return trimmed, nil
}

// The peers of the profile, by name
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

// The peer of an entry of the registry
func entry(cfg *config.Config, name string, value any) Peer {
	fields := cast.ToStringMapString(value)
	return Peer{Name: name, URL: strings.TrimRight(strings.TrimSpace(fields[peersconfig.URL]), "/"),
		Profile: strings.TrimSpace(fields[peersconfig.Profile]), Note: strings.TrimSpace(fields[peersconfig.Note]),
		Keyed: strings.TrimSpace(cfg.Getenv(KeyVariable(name))) != ""}
}

// The peer of the name in the registry of the profile; ErrNoPeer when there is none
func (p *Peers) Peer(cfg *config.Config, name string) (Peer, error) {
	name, err := named(name)
	if err != nil {
		return Peer{}, err
	}
	value, ok := cast.ToStringMap(cfg.Get(peersconfig.List))[name]
	if !ok {
		return Peer{}, absent(fmt.Sprintf("There is no peer %s in the profile %s. /peers lists the peers of the profile.", name,
			cfg.Profile()))
	}
	return entry(cfg, name, value), nil
}

// A peer that is not there, in words that name it, which is ErrNoPeer
type absent string

func (a absent) Error() string      { return string(a) }
func (absent) Is(target error) bool { return target == ErrNoPeer }

// Adds the peer to the registry of the profile, or changes the one of its name, and keeps the key given in the profile's .env; a key
// left empty keeps the one kept. The peer as kept, and whether it is new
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
		return Peer{}, false, fmt.Errorf("%s can't be the name of a profile. A profile is named with lower case letters, digits, dashes and "+
			"underscores.", strs.Typed(there))
	}
	note := strings.TrimSpace(peer.Note)
	if len([]rune(note)) > maxNote {
		return Peer{}, false, fmt.Errorf("The note of a peer has %d characters at most.", maxNote)
	}
	key = strings.TrimSpace(key)
	switch {
	case len(key) > maxKey:
		return Peer{}, false, fmt.Errorf("The key of a peer has %d characters at most.", maxKey)
	case strings.ContainsAny(key, "\r\n\t "):
		return Peer{}, false, errors.New("The key of a peer is one word, with no space or line break in it.")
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
			return Peer{}, false, fmt.Errorf("The peer %s was kept, but its key could not be written to the .env of the profile: %s", name,
				strs.Sentence(err.Error()))
		}
	}
	saved, err := p.Peer(cfg, name)
	return saved, !known, err
}

// Takes the peer out of the registry of the profile with its key; refused while something counts on it, which the refusal names
func (p *Peers) Remove(cfg *config.Config, name string) error {
	found, err := p.Peer(cfg, name)
	if err != nil {
		return err
	}
	if needs := p.Needs(cfg, found.Name); len(needs) > 0 {
		return fmt.Errorf("The peer %s is not removed while %s counts on it. Let go of that first.", found.Name, strs.And(needs))
	}
	if err := cfg.SetNamed(peersconfig.List, nil, found.Name); err != nil {
		return err
	}
	if _, err := cfg.RemoveEnv(KeyVariable(found.Name)); err != nil {
		return fmt.Errorf("The peer %s was removed, but its key stays in the .env of the profile as %s: %s", found.Name,
			KeyVariable(found.Name), strs.Sentence(err.Error()))
	}
	return nil
}

// The bot of a peer that the words name: the peer by its name, and the profile there after a slash, else the peer's own. Refused for a
// peer that is not there, a profile that can't be one, and a peer whose key is not kept
func (p *Peers) Target(cfg *config.Config, spec string) (Target, error) {
	name, there, _ := strings.Cut(strings.TrimSpace(spec), "/")
	if strings.TrimSpace(name) == "" {
		return Target{}, errors.New("Name the peer, and the profile there after a slash where it is not the peer's own, such as spark/coder.")
	}
	found, err := p.Peer(cfg, name)
	if err != nil {
		return Target{}, err
	}
	there = strings.ToLower(strings.TrimSpace(there))
	if there != "" && !config.Named(there) {
		return Target{}, fmt.Errorf("%s can't be the name of a profile of %s.", strs.Typed(there), found.Name)
	}
	if found.URL == "" {
		return Target{}, fmt.Errorf("The peer %s has no address. Give it one in /peers set %s.", found.Name, found.Name)
	}
	key := strings.TrimSpace(cfg.Getenv(KeyVariable(found.Name)))
	if key == "" {
		return Target{}, fmt.Errorf("No key is kept for the peer %s. Give it the key its profile takes in /peers set %s --key, or put it in "+
			"the .env of the profile %s as %s.", found.Name, found.Name, cfg.Profile(), KeyVariable(found.Name))
	}
	target := Target{Peer: found, Profile: strs.Filled(there, found.Profile), Base: found.URL, key: key, cfg: cfg}
	if target.Profile != "" {
		target.Base += "/p/" + url.PathEscape(target.Profile)
	}
	return target, nil
}

// A peer of a profile of this computer
type Located struct {
	Profile string
	Peer    Peer
}

// The peers of every profile of this computer whose server is at the address, those with a key kept first, each profile in the order
// the profiles are listed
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
