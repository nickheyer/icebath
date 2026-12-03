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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	botsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most characters of the role of a bot as its teammates read it, and of the title a bot shows
const (
	roleChars  = 160
	TitleChars = 80
)

// How long what a peer told of its bots is taken as it stands before the peer is asked again
const peerFresh = 30 * time.Second

// Longest a peer is waited for as it is asked for its bots
const peerWait = 10 * time.Second

// Words no alias of a bot can be, as they address everyone, the person or the default profile
var reserved = strs.Set("all", "everyone", "user", "default", mail.DefaultHandle)

var (
	unslugged = regexp.MustCompile(`[^a-z0-9_-]+`)
	aliased   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	handled   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// A bot as its teammates and the Bots screen know it
type Bot struct {
	// Profile of this icebath that is the bot, empty for a bot of a peer
	Profile string
	// Peer of the profile asking that the bot lives on, empty for a bot of this icebath; and its handle there
	Peer, There string
	// What it is addressed by with an @ before it: icebath for the default profile, the name of any other, and the peer, a slash and the
	// handle there for a bot of a peer
	Handle string
	// What a person reads for it: its title, else the display name of its profile, else its handle
	Name string
	// Title it shows as a bot, as set
	Title string
	// One line of what it is, as its teammates read it: its display name, its title and the description of its profile
	Role        string
	Description string
	// The bot of the profile the peer stands for, which the peer's name alone addresses
	Own bool
	// Its Bot Session is told who its teammates are and may message them
	Teammate bool
}

// A peer of the profile whose bots could not be read, and why
type Unreached struct {
	Peer, Why string
}

// Whether the text has the shape of the handle of a bot of this icebath
func Handled(handle string) bool {
	return handled.MatchString(handle)
}

// The bots of this icebath and of the peers of each profile: the profiles that are bots, read from their profile.yaml, and what each peer
// tells of its own, asked of it again once what it told is half a minute old
type Roster struct {
	config *config.Config
	peers  *peers.Peers
	store  *mail.Store
	mu     sync.Mutex
	// What each peer of each profile told of its bots last, by the profile and the peer
	told map[string]telling
}

// What a peer told of its bots, or why it could not be asked, and when
type telling struct {
	bots    []Bot
	icebath string
	why     string
	at      time.Time
}

func New(cfg *config.Config, host *peers.Peers, store *mail.Store) *Roster {
	return &Roster{config: cfg, peers: host, store: store, told: map[string]telling{}}
}

// The bot of the profile of this icebath, false for a profile that is no bot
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
		Role: Role(display, meta.BotTitle, meta.Description), Description: meta.Description,
		Teammate: r.config.In(name).GetBool(botsconfig.Teammates)}, true
}

// One line of what a bot is: the parts that are set joined by dashes, on one line, cut to what a roster shows
func Role(parts ...string) string {
	var kept []string
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			kept = append(kept, part)
		}
	}
	return strs.Fit(strs.Line(strings.Join(kept, " — ")), roleChars, "…")
}

// The bots of this icebath, the default profile first and the others by name
func (r *Roster) Local() ([]Bot, error) {
	names, err := profile.Names(r.config)
	if err != nil {
		return nil, fmt.Errorf("The profiles of this computer could not be listed: %s Check that the folder of the profiles can be read.",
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

// Names of the profiles of this computer, the default one first
func (r *Roster) Profiles() ([]string, error) {
	return profile.Names(r.config)
}

// The bots of the peers of the profile of the settings, each peer in the order of their names, and the peers whose bots could not be read
// with why. A peer is asked at most once in half a minute, and waited for ten seconds at most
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

// Names of the peers of the profile of the settings, none when they can't be read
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

// What a bot of another icebath is as the routes of the bots tell it
type Told struct {
	Handle      string `json:"handle"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Role        string `json:"role,omitempty"`
	Description string `json:"description,omitempty"`
	// It is the bot of the profile the key of the asking icebath is of
	Own bool `json:"own,omitempty"`
}

// What the routes of the bots answer of the bots of an icebath
type Roll struct {
	// Id of that icebath among the bots of others
	Icebath string `json:"icebath"`
	Bots    []Told `json:"bots"`
}

// What the peer of the profile tells of its bots: kept for half a minute, then asked again; the id of its icebath kept as the peer's,
// so a message it sends is known as from that peer
func (r *Roster) ask(ctx context.Context, cfg *config.Config, name string) telling {
	key := cfg.Profile() + "\x00" + name
	r.mu.Lock()
	kept, ok := r.told[key]
	r.mu.Unlock()
	if ok && time.Since(kept.at) < peerFresh {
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
					log.Debug().Str("profile", cfg.Profile()).Str("peer", name).Err(err).Msg("The id a peer told of its icebath was not kept")
				}
			}
		}
	}
	r.mu.Lock()
	r.told[key] = fresh
	r.mu.Unlock()
	return fresh
}

// Forgets what every peer told of its bots, so the next read asks them again
func (r *Roster) Forget() {
	r.mu.Lock()
	r.told = map[string]telling{}
	r.mu.Unlock()
}

// The peer of the profile of the settings whose icebath told the id: from what the peers told before, else after asking each of them
// again; false when none of them is that icebath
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

// Alias forms of a friendly name: in lower case, every run of other characters a dash, and every such run taken out, the forms that
// address everyone, the person or the default profile left out
func Aliases(value string) []string {
	name := strings.ToLower(strings.TrimSpace(value))
	var out []string
	for _, form := range []string{strings.Trim(unslugged.ReplaceAllString(name, "-"), "-"), unslugged.ReplaceAllString(name, "")} {
		if form != "" && aliased.MatchString(form) && !reserved[form] && !slices.Contains(out, form) {
			out = append(out, form)
		}
	}
	return out
}

// No bot answers to the words given
var ErrNoBot = errors.New("No bot answers to that name. /bots lists the bots.")

// The bot of this icebath the words name: by its handle, with or without the @, by the name of its profile, else by the one bot whose
// title or display name reads as the words; ErrNoBot, in words that name them, when none does
func Find(bots []Bot, words string) (Bot, error) {
	want := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(words), "@"))
	if want == "" {
		return Bot{}, errors.New("Name the bot by its handle, such as @" + mail.DefaultHandle + ".")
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
		return Bot{}, fmt.Errorf("No bot answers to %s. %w", strs.Typed(words), ErrNoBot)
	}
	handles := make([]string, len(hits))
	for i, bot := range hits {
		handles[i] = "@" + bot.Handle
	}
	return Bot{}, fmt.Errorf("%d bots answer to %s. Name the one you mean by its handle: %s.", len(hits), strs.Typed(words), strs.Or(handles))
}

// The bot the words name among the bots of this icebath and those of the peers of the profile of the settings: a handle of a bot here, the
// peer and a handle there as peer/handle or handle@peer, or the name of a peer alone for the bot of the profile it stands for. A bot of a
// peer is found by what the peer told; one it did not tell of is taken as named, which the peer refuses when it has none of that handle
func (r *Roster) Resolve(ctx context.Context, cfg *config.Config, words string) (Bot, error) {
	want := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(words), "@"))
	peer, there := "", ""
	switch {
	case strings.Contains(want, "/"):
		peer, there, _ = strings.Cut(want, "/")
	case strings.Contains(want, "@"):
		there, peer, _ = strings.Cut(want, "@")
	}
	local, err := r.Local()
	if err != nil {
		return Bot{}, err
	}
	if peer == "" {
		found, err := Find(local, want)
		if err == nil || !errors.Is(err, ErrNoBot) || r.peers == nil {
			return found, err
		}
		// A word that names no bot here may name a peer, whose own bot it addresses
		if _, perr := r.peers.Peer(cfg, want); perr != nil {
			return Bot{}, err
		}
		peer = want
	}
	if _, err := r.peers.Peer(cfg, peer); err != nil {
		return Bot{}, fmt.Errorf("No peer %s is known to the profile %s, so it has no bot %s. /peers lists its peers.", strs.Typed(peer),
			cfg.Profile(), strs.Typed(words))
	}
	told := r.ask(ctx, cfg, peer)
	for _, bot := range told.bots {
		if there == "" && bot.Own || there != "" && bot.There == there {
			return bot, nil
		}
	}
	if there == "" {
		if told.why != "" {
			return Bot{}, fmt.Errorf("The bots of the peer %s could not be read, so its own is not known. %s Name it as %s/<handle>.", peer,
				told.why, peer)
		}
		return Bot{}, fmt.Errorf("The peer %s tells of no bot of its own. Name one of its bots as %s/<handle>.", peer, peer)
	}
	if !Handled(there) {
		return Bot{}, fmt.Errorf("%s can't be the handle of a bot. A handle is a lower case name, such as %s.", strs.Typed(there),
			mail.DefaultHandle)
	}
	if told.why == "" {
		return Bot{}, fmt.Errorf("The peer %s has no bot %s. Its bots are %s.", peer, strs.Typed(there), strs.Or(handles(told.bots)))
	}
	// The peer did not answer: the message goes as named, and waits for the peer to take it or refuse it
	return Bot{Peer: peer, There: there, Handle: peer + "/" + there, Name: peer + "/" + there}, nil
}

// Handles of the bots, each with its @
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

// Path of the routes of a bot of the icebath a peer reaches, under its handle there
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
