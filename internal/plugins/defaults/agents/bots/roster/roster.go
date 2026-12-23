package roster

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	botsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// TitleChars is the maximum length of a bot's title.
const TitleChars = 80

// PeerFresh is how long a peer bot roster stays cached before the peer is asked again.
const PeerFresh = 30 * time.Second

// Timeout for querying a peer's bot roster
const peerWait = 10 * time.Second

// Aliases reserved for broadcast or user references rather than specific bots
var reserved = []string{"all", "everyone", "user", "default", mail.DefaultHandle}

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

var (
	unslugged = lazyRegexp(`[^a-z0-9_-]+`)
	aliased   = lazyRegexp(`^[a-z0-9][a-z0-9_-]*$`)
	handled   = lazyRegexp(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// Bot describes a local or peer bot on the roster.
type Bot struct {
	// Local profile name for this bot, empty for peer bots
	Profile string
	// Peer name and remote handle for a peer bot, empty for local bots
	Peer, There string
	// Addressable handle without the leading @ (e.g. "icebath", profile name, or "peer/handle")
	Handle string
	// Display name: title, profile display name, or handle
	Name string
	// Configured bot title
	Title string
	// Single-line summary combining profile display name, title, and description
	Role        string
	Description string
	// Whether this is the peer's own profile bot, addressable by peer name without a handle
	Own bool
	// Whether this bot's Bot Session receives teammate rules and can message teammates
	Teammate bool
	// Relaying client connection and its label for a bot on the client's other connections, empty otherwise
	Link, LinkLabel string
	// Liveness the relaying client reported, or nil when unknown or not relayed
	Online *bool
}

// Unreached describes a peer for which the bot roster could not be fetched.
type Unreached struct {
	Peer, Why string
}

// Handled reports whether handle is a valid local bot handle.
func Handled(handle string) bool {
	return handled().MatchString(handle)
}

// Roster tracks local bot profiles and cached peer bot listings.
type Roster struct {
	config *config.Config
	peers  *peers.Peers
	store  *mail.Store
	mu     sync.Mutex
	// Cached peer roster responses keyed by "<profile>\x00<peer>"
	told map[string]telling
}

// Cached peer roster lookup result and timestamp
type telling struct {
	bots    []Bot
	icebath string
	why     string
	at      time.Time
}

func New(cfg *config.Config, host *peers.Peers, store *mail.Store) *Roster {
	return &Roster{config: cfg, peers: host, store: store, told: map[string]telling{}}
}

// Here returns the local Bot for the named profile, or false if the profile is missing or not registered as a bot.
func (r *Roster) Here(name string) (Bot, bool) {
	if name != profile.Default && !r.config.Exists(name) {
		return Bot{}, false
	}
	meta := profile.ReadMeta(r.config.ProfileDir(name))
	if !meta.Bot {
		return Bot{}, false
	}
	handle := mail.HandleOf(name)
	display := meta.DisplayName
	if strings.EqualFold(display, name) || strings.EqualFold(display, meta.BotTitle) {
		display = ""
	}
	return Bot{Profile: name, Handle: handle, Name: strs.Filled(meta.BotTitle, meta.DisplayName, handle), Title: meta.BotTitle,
		Role:     Role(display, meta.BotTitle),
		Teammate: r.config.In(name).GetBool(botsconfig.Teammates)}, true
}

// Role formats non-empty bot metadata parts into a single-line summary.
func Role(parts ...string) string {
	var kept []string
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			kept = append(kept, part)
		}
	}
	return strs.Line(strings.Join(kept, ", "))
}

// Local returns all local bots, with the default profile first followed by the remaining profiles in name order.
func (r *Roster) Local() ([]Bot, error) {
	names, err := profile.Names(r.config)
	if err != nil {
		return nil, fmt.Errorf("Could not list local profiles: %s Check that the profiles folder is readable.",
			strs.Sentence(err.Error()))
	}
	var out []Bot
	for _, name := range names {
		if bot, ok := r.Here(name); ok {
			out = append(out, bot)
		}
	}
	return out, nil
}

// Profiles returns all local profile names, with the default profile first.
func (r *Roster) Profiles() ([]string, error) {
	return profile.Names(r.config)
}

// Abroad returns all bots advertised by the profile's peers and any peers that could not be reached.
// Results are cached for PeerFresh and each peer query times out after peerWait.
func (r *Roster) Abroad(ctx context.Context, cfg *config.Config) ([]Bot, []Unreached) {
	if r.peers == nil {
		return nil, nil
	}
	listed, err := r.peers.List(cfg)
	if err != nil {
		return nil, []Unreached{{Why: strs.Full(err.Error())}}
	}
	var out []Bot
	var unreached []Unreached
	results := make([]telling, len(listed))
	var wg sync.WaitGroup
	for i, peer := range listed {
		wg.Go(func() { results[i] = r.ask(ctx, cfg, peer.Name) })
	}
	wg.Wait()
	for i, peer := range listed {
		if results[i].why != "" {
			unreached = append(unreached, Unreached{Peer: peer.Name, Why: results[i].why})
			continue
		}
		out = append(out, results[i].bots...)
	}
	return out, unreached
}

// Peers returns the configured peer names for cfg's profile, or nil if peers cannot be read.
func (r *Roster) Peers(cfg *config.Config) []string {
	if r.peers == nil {
		return nil
	}
	listed, err := r.peers.List(cfg)
	if err != nil {
		return nil
	}
	names := make([]string, len(listed))
	for i, peer := range listed {
		names[i] = peer.Name
	}
	return names
}

// Told is the wire representation of a bot returned by a peer's /api/bots endpoint.
type Told struct {
	Handle      string `json:"handle"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Role        string `json:"role,omitempty"`
	Description string `json:"description,omitempty"`
	// Whether this bot belongs to the profile associated with the caller's peer key
	Own bool `json:"own,omitempty"`
}

// Roll is the response payload returned by /api/bots.
type Roll struct {
	// Instance ID of the responding icebath
	Icebath string `json:"icebath"`
	Bots    []Told `json:"bots"`
}

// Fetches and caches a peer's bot list for PeerFresh, recording its icebath instance ID for sender attribution.
func (r *Roster) ask(ctx context.Context, cfg *config.Config, name string) telling {
	key := cfg.Profile() + "\x00" + name
	r.mu.Lock()
	kept, ok := r.told[key]
	r.mu.Unlock()
	if ok && time.Since(kept.at) < PeerFresh {
		return kept
	}
	fresh := telling{at: time.Now()}
	target, err := r.peers.Target(cfg, name)
	if err != nil {
		fresh.why = strs.Full(err.Error())
	} else {
		var roll Roll
		err := target.Call(ctx, peers.Call{Path: "/api/bots", Timeout: peerWait}, &roll)
		switch {
		case err != nil:
			fresh.why = strs.Full(err.Error())
		default:
			fresh.icebath = roll.Icebath
			for _, bot := range roll.Bots {
				if !Handled(bot.Handle) {
					continue
				}
				fresh.bots = append(fresh.bots, Bot{Peer: name, There: bot.Handle, Handle: name + "/" + bot.Handle,
					Name: strs.Filled(bot.Name, bot.Handle), Title: bot.Title, Role: Role(bot.Role), Description: bot.Description,
					Own: bot.Own})
			}
			if r.store != nil && roll.Icebath != "" {
				if err := r.store.Kin(ctx, cfg.Profile(), name, roll.Icebath); err != nil {
					log.Debug().Str("profile", cfg.Profile()).Str("peer", name).Err(err).Msg("Could not save peer icebath ID")
				}
			}
		}
	}
	r.mu.Lock()
	r.told[key] = fresh
	r.mu.Unlock()
	return fresh
}

// Forget clears all cached peer bot rosters so the next lookup refreshes them.
func (r *Roster) Forget() {
	r.mu.Lock()
	r.told = map[string]telling{}
	r.mu.Unlock()
}

// Kinsman resolves an icebath instance ID to the configured peer name for cfg's profile, refreshing peer rosters if needed.
func (r *Roster) Kinsman(ctx context.Context, cfg *config.Config, icebath string) (string, bool) {
	if icebath == "" || r.store == nil {
		return "", false
	}
	if peer, ok, err := r.store.Kinsman(ctx, cfg.Profile(), icebath); err == nil && ok {
		return peer, true
	}
	if r.peers == nil {
		return "", false
	}
	listed, err := r.peers.List(cfg)
	if err != nil {
		return "", false
	}
	for _, peer := range listed {
		r.mu.Lock()
		delete(r.told, cfg.Profile()+"\x00"+peer.Name)
		r.mu.Unlock()
		if told := r.ask(ctx, cfg, peer.Name); told.icebath == icebath {
			return peer.Name, true
		}
	}
	return "", false
}

// Aliases returns normalized slug forms of value, excluding reserved names.
func Aliases(value string) []string {
	name := strings.ToLower(strings.TrimSpace(value))
	var out []string
	slug, alias := unslugged(), aliased()
	for _, form := range []string{strings.Trim(slug.ReplaceAllString(name, "-"), "-"), slug.ReplaceAllString(name, "")} {
		if form != "" && alias.MatchString(form) && !slices.Contains(reserved, form) && !slices.Contains(out, form) {
			out = append(out, form)
		}
	}
	return out
}

// ErrNoBot is returned when no bot matches the requested name or handle.
var ErrNoBot = errors.New("No bot matches that name. Use /bots to list available bots.")

// Find matches query against local bots by handle, profile name, or unique title/display-name alias.
func Find(bots []Bot, query string) (Bot, error) {
	want := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(query), "@"))
	if want == "" {
		return Bot{}, errors.New("Provide the bot's handle, such as @" + mail.DefaultHandle + ".")
	}
	for _, bot := range bots {
		if bot.Handle == want || bot.Profile != "" && bot.Profile == want {
			return bot, nil
		}
	}
	forms := append(Aliases(want), want)
	var hits []Bot
	for _, bot := range bots {
		if bot.Peer != "" {
			continue
		}
		for _, friendly := range []string{bot.Title, bot.Name} {
			if slices.ContainsFunc(Aliases(friendly), func(form string) bool { return slices.Contains(forms, form) }) {
				hits = append(hits, bot)
				break
			}
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return Bot{}, fmt.Errorf("No bot matches %s. %w", strs.Typed(query), ErrNoBot)
	}
	handles := make([]string, len(hits))
	for i, bot := range hits {
		handles[i] = "@" + bot.Handle
	}
	return Bot{}, fmt.Errorf("%d bots match %s. Use a handle: %s.", len(hits), strs.Typed(query), strs.Or(handles))
}

// Resolve finds a local or peer bot by handle, name, peer/handle, handle@peer, or bare peer name.
// If an unreachable peer is addressed with a valid handle, returns a target bot so delivery can attempt/queue it.
func (r *Roster) Resolve(ctx context.Context, cfg *config.Config, query string) (Bot, error) {
	want := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(query), "@"))
	peer, there := "", ""
	switch {
	case strings.Contains(want, "/"):
		peer, there, _ = strings.Cut(want, "/")
	case strings.Contains(want, "@"):
		there, peer, _ = strings.Cut(want, "@")
		// A connection of a relaying client, not a configured peer, carries handle@connection.
		if r.peers == nil || !r.configured(cfg, peer) {
			return r.linked(ctx, cfg, there, peer, query)
		}
	}
	local, err := r.Local()
	if err != nil {
		return Bot{}, err
	}
	if peer == "" {
		found, err := Find(local, want)
		if err == nil || !errors.Is(err, ErrNoBot) {
			return found, err
		}
		// Fall back to a bare peer name for its default bot, then to a bot a relaying client reaches.
		if r.peers == nil || !r.configured(cfg, want) {
			if linked, lerr := r.linked(ctx, cfg, want, "", query); !errors.Is(lerr, ErrNoBot) {
				return linked, lerr
			}
			return Bot{}, err
		}
		peer = want
	}
	if _, err := r.peers.Peer(cfg, peer); err != nil {
		return Bot{}, fmt.Errorf("Peer %s is not configured for profile %s, so %s cannot be resolved. Use /peers to list peers.",
			strs.Typed(peer), cfg.Profile(), strs.Typed(query))
	}
	told := r.ask(ctx, cfg, peer)
	for _, bot := range told.bots {
		if there == "" && bot.Own || there != "" && bot.There == there {
			return bot, nil
		}
	}
	if there == "" {
		if told.why != "" {
			return Bot{}, fmt.Errorf("Could not fetch bots from peer %s, so its default bot is unknown. %s Use %s/<handle>.", peer,
				told.why, peer)
		}
		return Bot{}, fmt.Errorf("Peer %s does not have a default bot. Use %s/<handle> for one of its bots.", peer, peer)
	}
	if !Handled(there) {
		return Bot{}, fmt.Errorf("%s is not a valid bot handle. Handles must be lowercase names, such as %s.", strs.Typed(there),
			mail.DefaultHandle)
	}
	if told.why == "" {
		return Bot{}, fmt.Errorf("Peer %s does not have a bot named %s. Available bots: %s.", peer, strs.Typed(there),
			strs.Or(handles(told.bots)))
	}
	// Peer is unreachable, so pass the target through for the relay to queue or refuse
	return Bot{Peer: peer, There: there, Handle: peer + "/" + there, Name: peer + "/" + there}, nil
}

// configured reports whether name is a peer configured for cfg's profile.
func (r *Roster) configured(cfg *config.Config, name string) bool {
	_, err := r.peers.Peer(cfg, name)
	return err == nil
}

// Formats bot handles with a leading @, returning ["none"] if empty.
func handles(bots []Bot) []string {
	out := make([]string, len(bots))
	for i, bot := range bots {
		out[i] = "@" + bot.Handle
	}
	if len(out) == 0 {
		return []string{"none"}
	}
	return out
}

// Route builds a peer bot HTTP API path for the given remote handle and path segments.
func Route(there string, rest ...string) string {
	path := "/api/bots"
	if there != "" {
		path += "/" + url.PathEscape(there)
	}
	for _, part := range rest {
		path += "/" + url.PathEscape(part)
	}
	return path
}
