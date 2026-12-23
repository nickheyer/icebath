package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	buzzconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/buzz/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Nostr event kinds for chat messages, reactions, deletions, and channel membership updates.
const (
	chatKind       = 9
	reactionKind   = 7
	deletionKind   = 5
	membershipKind = 44100
)

// messageKinds lists Nostr event kinds treated as messages (chat, forum posts, and comments).
var messageKinds = []int{chatKind, 45001, 45003}

// heardKinds lists all Nostr event kinds subscribed to per channel: the message kinds, reactions and deletions.
var heardKinds = []int{chatKind, 45001, 45003, reactionKind, deletionKind}

// Batch size for message fetches, CLI execution timeout, and channel discovery cadence.
const (
	fetchLimit    = 50
	programLimit  = 30 * time.Second
	discoverEvery = 5
)

// seenKept caps per-channel deduplication history; rootsKept caps tracked thread roots.
const (
	seenKept  = 500
	rootsKept = 512
)

// messageLimit is the maximum characters per Buzz message before splitting.
const messageLimit = 4096

// hint instructs the model on Buzz formatting and mention behavior.
const hint = "You are collaborating in a Buzz workspace (Block's Nostr-based human+agent platform). Markdown IS supported. Users address " +
	"you by @-mentioning your name or npub in channels, and direct messages reach you without a mention. Keep responses conversational."

func Register(registry *gateway.Registry, host *terminal.Terminal) {
	registry.Register(gateway.Platform{
		Name:   buzzconfig.Name,
		Title:  "Buzz",
		About:  "Your account in a Buzz community",
		Limit:  messageLimit,
		Hint:   hint,
		Access: buzzconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			if strings.TrimSpace(cfg.GetString(buzzconfig.RelayURL)) == "" {
				return false
			}
			if strings.TrimSpace(cfg.GetString(buzzconfig.PrivateKey)) != "" {
				return true
			}
			key, _ := credentials(cfg.GetString(buzzconfig.Credentials))
			return key != ""
		},
		Connect: func(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
			return connect(ctx, link, host)
		},
	})
}

// known stores cached author and snippet metadata for replied-to messages.
type known struct {
	Author  string `json:"author"`
	Snippet string `json:"snippet"`
}

// channel tracks persisted cursor state and in-memory metadata for a Buzz channel or DM.
type channel struct {
	Direct bool `json:"direct"`
	// Timestamp of the latest seen message (Unix seconds) and recently seen event IDs.
	Last int64    `json:"last_ts"`
	Seen []string `json:"seen"`
	// Cached message metadata by event ID.
	meta  map[string]known
	order []string
	// Recent reaction events by event ID so deletions can emit reaction removals.
	reactions map[string]reacted
	reacting  []string
}

// reacted pairs a reaction event's author with the normalized gateway reaction.
type reacted struct {
	author   string
	reaction gateway.Reaction
}

// keep caches a reaction event, evicting the oldest entry past seenKept.
func (c *channel) keep(id, author string, reaction gateway.Reaction) {
	if id == "" {
		return
	}
	if c.reactions == nil {
		c.reactions = map[string]reacted{}
	}
	if _, held := c.reactions[id]; !held {
		c.reacting = append(c.reacting, id)
	}
	c.reactions[id] = reacted{author: author, reaction: reaction}
	for len(c.reacting) > seenKept {
		delete(c.reactions, c.reacting[0])
		c.reacting = c.reacting[1:]
	}
}

// saw records event ID and reports whether it was already seen.
func (c *channel) saw(id string) bool {
	if slices.Contains(c.Seen, id) {
		return true
	}
	if c.Seen = append(c.Seen, id); len(c.Seen) > seenKept {
		c.Seen = c.Seen[len(c.Seen)-seenKept:]
	}
	return false
}

// remember caches author and content snippet for event id, evicting old entries past seenKept.
func (c *channel) remember(id, author, content string) {
	if id == "" {
		return
	}
	if c.meta == nil {
		c.meta = map[string]known{}
	}
	if _, held := c.meta[id]; !held {
		c.order = append(c.order, id)
	}
	c.meta[id] = known{Author: author, Snippet: content}
	for len(c.order) > seenKept {
		delete(c.meta, c.order[0])
		c.order = c.order[1:]
	}
}

// marks is the persisted cursor file format tracking per-channel sync state.
type marks struct {
	Identity string              `json:"identity"`
	Relay    string              `json:"relay"`
	Channels map[string]*channel `json:"channels"`
}

// label caches a resolved user display name and lookup timestamp.
type label struct {
	name string
	at   time.Time
}

// roster caches a channel's member public keys and lookup timestamp.
type roster struct {
	keys []string
	at   time.Time
}

// ran holds the exit code, stdout, and stderr from executing the buzz CLI.
type ran struct {
	code     int
	out, err string
}

// account represents a connected Buzz account and its relay/CLI client state.
type account struct {
	link *gateway.Link
	// Terminal host used to run the buzz CLI with the profile's child environment.
	terminal *terminal.Terminal
	// Relay URL, CLI binary path, private key, and owner approval auth tag.
	relay, program, key, approval string
	// Configured channel filter, poll interval, and transport mode.
	chosen    []string
	every     time.Duration
	transport string
	// Allowed attachment download origins and reaction-only user public keys.
	hosts     map[string]bool
	reactOnly map[string]bool
	// CLI execution hook (overridden in tests).
	run func(ctx context.Context, args []string, input *string) (ran, error)

	mu sync.Mutex
	// Resolved hex public key, npub, and display name.
	self, selfNpub, displayName string
	// Tracked channels in discovery order and channels closed as restricted by the relay.
	watched    map[string]*channel
	order      []string
	restricted map[string]bool
	// Channel titles, descriptions, and cached user display names.
	titles map[string]string
	about  map[string]string
	people map[string]label
	// Cached channel member lists for @mention resolution.
	rosters map[string]roster
	// Expected SHA-256 digests for inbound attachments, ordered oldest first.
	digests     map[string]string
	digestOrder []string
	// Thread root event IDs keyed by message ID.
	roots     map[string]string
	rootOrder []string
	// Unix timestamp of last channel discovery for membership subscription filtering.
	joined int64
	// Cancels background receive loops and closes done when exited.
	stop context.CancelFunc
	done chan struct{}
}

// origin normalizes a URL or host into "hostname:port" for attachment host allowlist checks.
func origin(address string) string {
	address = strings.TrimSpace(address)
	if address == "" {
		return ""
	}
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}
	parsed, err := url.Parse(address)
	if err != nil || parsed.Hostname() == "" || parsed.Scheme != "https" && parsed.Scheme != "wss" {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".") + ":" + strs.Filled(parsed.Port(), "443")
}

// CLI location and execution hooks (replaced in tests).
var (
	locate = (*account).find
	invoke = (*account).execute
)

// find locates the buzz executable from config, PATH, or ~/bin/buzz.
func (a *account) find(configured string) string {
	if configured = strings.TrimSpace(configured); configured != "" {
		if path := fsx.ExpandHome(configured); fsx.Executable(path) {
			return path
		}
		return ""
	}
	env := a.terminal.ChildEnv(a.link.Config, nil)
	key, _ := terminal.PathKey(env)
	if found := packages.Which("buzz", env[key]); found != "" {
		return found
	}
	if home, err := os.UserHomeDir(); err == nil && fsx.Executable(filepath.Join(home, "bin", "buzz")) {
		return filepath.Join(home, "bin", "buzz")
	}
	return ""
}

// credentials reads private key and auth tag from file or ~/.config/buzz/*credentials*.json.
func credentials(file string) (key, approval string) {
	var paths []string
	if file = strings.TrimSpace(file); file != "" {
		paths = []string{fsx.ExpandHome(file)}
	} else if home, err := os.UserHomeDir(); err == nil {
		paths, _ = filepath.Glob(filepath.Join(home, ".config", "buzz", "*credentials*.json"))
	}
	for _, path := range paths {
		if key, approval = record(path); key != "" {
			return key, approval
		}
	}
	return "", ""
}

// record parses private key and auth tag fields from a buzz credentials JSON file.
func record(path string) (key, approval string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	var held map[string]json.RawMessage
	if json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &held) != nil {
		return "", ""
	}
	for _, field := range []string{"nsec", "private_key_hex", "private_key"} {
		var value string
		if json.Unmarshal(held[field], &value) == nil && strings.TrimSpace(value) != "" {
			key = strings.TrimSpace(value)
			break
		}
	}
	if tag := held["auth_tag"]; len(tag) > 0 && string(tag) != "null" {
		var written string
		if json.Unmarshal(tag, &written) == nil {
			approval = written
		} else {
			approval = string(tag)
		}
	}
	return key, approval
}

// signing resolves the relay URL, private key and owner approval tag the buzz CLI signs in with: the settings, falling back to the buzz
// credentials file for a missing key, or for a missing tag when a file is named.
func signing(cfg *config.Config) (relay, key, approval string) {
	relay, key = strings.TrimSpace(cfg.GetString(buzzconfig.RelayURL)), strings.TrimSpace(cfg.GetString(buzzconfig.PrivateKey))
	approval = strings.TrimSpace(cfg.GetString(buzzconfig.AuthTag))
	if file := cfg.GetString(buzzconfig.Credentials); key == "" || strings.TrimSpace(file) != "" && approval == "" {
		found, tag := credentials(file)
		key, approval = strs.Filled(key, found), strs.Filled(approval, tag)
	}
	return relay, key, approval
}

// Signing returns the variables the buzz CLI signs in with for cfg's account: the relay URL, the private key, and the owner approval tag
// in the JSON form the CLI reads. A value the account lacks, or an approval tag that is malformed, is left out.
func Signing(cfg *config.Config) map[string]string {
	relay, key, approval := signing(cfg)
	out := make(map[string]string, 3)
	if relay != "" {
		out["BUZZ_RELAY_URL"] = relay
	}
	if key != "" {
		out["BUZZ_PRIVATE_KEY"] = key
	}
	if tag, err := authTag(approval); approval != "" && err == nil {
		written, _ := json.Marshal(tag)
		out["BUZZ_AUTH_TAG"] = string(written)
	}
	return out
}

func connect(ctx context.Context, link *gateway.Link, host *terminal.Terminal) (gateway.Connection, error) {
	cfg := link.Config
	relay, key, approval := signing(cfg)
	a := &account{link: link, terminal: host, relay: relay, key: key, approval: approval, every: cfg.GetDuration(buzzconfig.PollInterval),
		transport: cfg.GetString(buzzconfig.Transport), hosts: map[string]bool{}, reactOnly: map[string]bool{}, watched: map[string]*channel{},
		restricted: map[string]bool{}, titles: map[string]string{}, about: map[string]string{}, people: map[string]label{},
		rosters: map[string]roster{}, digests: map[string]string{}, roots: map[string]string{}, done: make(chan struct{})}
	a.program = locate(a, cfg.GetString(buzzconfig.Program))
	a.run = func(ctx context.Context, args []string, input *string) (ran, error) {
		return invoke(a, ctx, args, input)
	}
	for _, id := range cfg.GetStringSlice(buzzconfig.Channels) {
		for _, one := range strings.Split(id, ",") {
			if one = strings.TrimSpace(one); one != "" {
				a.chosen = append(a.chosen, one)
			}
		}
	}
	for _, address := range append(cfg.GetStringSlice(buzzconfig.AttachmentHosts), a.relay) {
		if where := origin(address); where != "" {
			a.hosts[where] = true
		}
	}
	for _, who := range cfg.GetStringSlice(buzzconfig.ReactionOnly) {
		if key := person(who); key != "" {
			a.reactOnly[key] = true
		}
	}
	if a.program == "" {
		return nil, errors.New("The buzz CLI was not found on this computer. Install it from https://github.com/block/buzz, or set its path in " +
			"/settings buzz.")
	}
	if a.key == "" {
		return nil, errors.New("Buzz requires a private key. Set Private key in /settings buzz.")
	}
	if _, err := publicKey(a.key); err != nil {
		return nil, err
	}
	if a.approval != "" {
		tag, err := authTag(a.approval)
		if err != nil {
			return nil, err
		}
		written, _ := json.Marshal(tag)
		a.approval = string(written)
	}
	// Clean up any leftover temp media directories from previous runs.
	for _, folder := range []string{"incoming", "outgoing"} {
		os.RemoveAll(filepath.Join(link.Folder(), folder))
	}
	if err := a.start(ctx); err != nil {
		return nil, err
	}
	return a, nil
}

// start resolves the account identity, loads channels and cursors, and starts WebSocket or polling reception.
func (a *account) start(ctx context.Context) error {
	who, err := a.listed(ctx, "users", "get")
	if err != nil {
		return fmt.Errorf("Buzz failed to resolve account at %s: %w.", a.relay, err)
	}
	if len(who) == 0 || text(who[0]["pubkey"]) == "" {
		return errors.New("Buzz found no account for this key. Verify the key is registered as a community member.")
	}
	a.self = strings.ToLower(text(who[0]["pubkey"]))
	a.selfNpub, a.displayName = npub(a.self), strings.TrimSpace(text(who[0]["display_name"]))
	channels, err := a.listed(ctx, "channels", "list")
	if err != nil {
		return fmt.Errorf("Buzz failed to list channels: %w.", err)
	}
	var all []string
	for _, one := range channels {
		if id := text(one["channel_id"]); id != "" {
			a.titles[id], a.about[id] = strs.Filled(text(one["name"]), id), strings.TrimSpace(text(one["description"]))
			all = append(all, id)
		}
	}
	restored := a.restore()
	watch := a.chosen
	if len(watch) == 0 {
		watch = all
	}
	for _, id := range watch {
		if kept := restored[id]; kept != nil {
			a.watch(id, kept)
			continue
		}
		a.seed(ctx, id, false)
	}
	a.joined = time.Now().Unix()
	a.discover(ctx, restored, true)
	a.keep()
	a.mu.Lock()
	heard := len(a.order)
	a.mu.Unlock()
	a.link.Log().Info().Str("relay", a.relay).Str("account", strs.Filled(a.displayName, a.selfNpub)).Int("channels", heard).
		Str("transport", a.transport).Msg("Buzz signed in")
	running, stop := context.WithCancel(a.link.Context())
	a.stop = stop
	socket := a.transport != buzzconfig.TransportPoll
	ready := make(chan error, 1)
	go func() {
		defer close(a.done)
		if socket && a.listen(running, ready) || running.Err() != nil {
			return
		}
		a.poll(running)
	}()
	if !socket {
		return nil
	}
	// Wait for the initial WebSocket handshake; fall back to polling unless Persistent mode is selected.
	select {
	case err := <-ready:
		if err != nil && a.transport == buzzconfig.TransportSocket {
			stop()
			return fmt.Errorf("Buzz failed to connect to the relay WebSocket: %w.", err)
		}
	case <-ctx.Done():
		stop()
		return ctx.Err()
	}
	return nil
}

func (a *account) Identity() gateway.Person {
	a.mu.Lock()
	defer a.mu.Unlock()
	return gateway.Person{ID: a.self, Name: strs.Filled(a.displayName, a.selfNpub), Aliases: []string{a.selfNpub}, Bot: true}
}

func (a *account) Close() error {
	a.stop()
	select {
	case <-a.done:
	case <-time.After(5 * time.Second):
	}
	a.keep()
	return nil
}

// lets reports whether person is permitted to interact in chat.
func (a *account) lets(chat gateway.Chat, person gateway.Person) bool {
	return a.link.Lets(chat, person)
}

// environ builds the child process environment for buzz CLI invocations, injecting relay/key/auth variables and real HOME.
func (a *account) environ() map[string]string {
	extra := map[string]string{"_ICEBATH_FORCE_BUZZ_RELAY_URL": a.relay, "_ICEBATH_FORCE_BUZZ_PRIVATE_KEY": a.key}
	if a.approval != "" {
		extra["_ICEBATH_FORCE_BUZZ_AUTH_TAG"] = a.approval
	}
	env := a.terminal.ChildEnv(a.link.Config, extra)
	if real := env["ICEBATH_REAL_HOME"]; real != "" {
		env["HOME"] = real
	}
	if a.approval == "" {
		delete(env, "BUZZ_AUTH_TAG")
	}
	return env
}

// execute runs the buzz CLI in a supervised process group with timeout and cancellation handling.
func (a *account) execute(ctx context.Context, args []string, input *string) (ran, error) {
	command := exec.Command(a.program, args...)
	command.Env = proc.Environ(a.environ())
	if input != nil {
		command.Stdin = strings.NewReader(*input)
	}
	var out, problems bytes.Buffer
	command.Stdout, command.Stderr = &out, &problems
	// Allow brief grace period for child processes to flush output after exit.
	command.WaitDelay = 2 * time.Second
	terminal.NewSession(command)
	proc.HideWindow(command)
	if err := command.Start(); err != nil {
		return ran{}, fmt.Errorf("failed to start buzz CLI: %w", err)
	}
	child := terminal.Watch(command)
	child.Own(a.terminal.Supervisor)
	defer child.Release()
	ended := make(chan int, 1)
	go func() {
		code, _ := child.Wait(0)
		ended <- code
	}()
	timer := time.NewTimer(programLimit)
	defer timer.Stop()
	select {
	case code := <-ended:
		return ran{code: code, out: strings.ToValidUTF8(out.String(), "�"), err: strings.ToValidUTF8(problems.String(), "�")}, nil
	case <-timer.C:
		child.KillTree()
		<-ended
		doing := strs.Filled(strings.Join(args[:min(len(args), 2)], " "), "program")
		said, _ := json.Marshal(map[string]string{"error": "timeout", "message": "buzz " + doing + " took longer than " + strs.Span(programLimit)})
		return ran{code: 124, err: string(said)}, nil
	case <-ctx.Done():
		child.KillTree()
		<-ended
		return ran{}, ctx.Err()
	}
}

// refusal represents a non-zero exit from the buzz CLI.
type refusal struct {
	said string
	// later indicates transient relay/timeout failures that may succeed on retry.
	later bool
}

func (r *refusal) Error() string { return r.said }

// failure extracts a structured error message from CLI stderr, redacting full paths with hide.
func failure(result ran, hide string) error {
	said := strings.TrimSpace(result.err)
	var told struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(said), &told) == nil && strings.TrimSpace(told.Message) != "" {
		said = strs.Filled(told.Error, "error") + ": " + strings.TrimSpace(told.Message)
	}
	if said == "" {
		said = fmt.Sprintf("buzz exited with code %d", result.code)
	}
	if hide != "" {
		said = strings.ReplaceAll(said, hide, filepath.Base(hide))
	}
	return &refusal{said: strings.TrimRight(said, ". \n"), later: result.code == 2 || result.code == 124}
}

// listed runs the buzz CLI and decodes its JSON array output.
func (a *account) listed(ctx context.Context, args ...string) ([]map[string]any, error) {
	result, err := a.run(ctx, args, nil)
	if err != nil {
		return nil, err
	}
	if result.code != 0 {
		return nil, failure(result, "")
	}
	var out []map[string]any
	if strings.TrimSpace(result.out) != "" && jsonDecoder([]byte(result.out)).Decode(&out) != nil {
		return nil, nil
	}
	return out, nil
}

// text converts a JSON field value to a string.
func text(value any) string {
	switch held := value.(type) {
	case nil:
		return ""
	case string:
		return held
	case json.Number:
		return held.String()
	}
	return fmt.Sprint(value)
}

// number converts a JSON field value to int64.
func number(value any) int64 {
	switch held := value.(type) {
	case json.Number:
		if n, err := held.Int64(); err == nil {
			return n
		}
		f, _ := held.Float64()
		return int64(f)
	case float64:
		return int64(held)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(held), 10, 64)
		return n
	}
	return 0
}

// cursors returns the path to the persisted channel cursor file.
func (a *account) cursors() string {
	return filepath.Join(a.link.Folder(), "cursors.json")
}

// restore loads persisted channel cursors if they match the active account and relay.
func (a *account) restore() map[string]*channel {
	out := map[string]*channel{}
	var kept marks
	raw, err := os.ReadFile(a.cursors())
	if err != nil || json.Unmarshal(raw, &kept) != nil || kept.Identity != a.self || kept.Relay != a.relay {
		return out
	}
	for id, state := range kept.Channels {
		if state != nil {
			state.Seen = state.Seen[max(len(state.Seen)-seenKept, 0):]
			out[id] = state
		}
	}
	return out
}

// keep persists channel cursors to disk.
func (a *account) keep() {
	a.mu.Lock()
	data, _ := json.MarshalIndent(marks{Identity: a.self, Relay: a.relay, Channels: a.watched}, "", "  ")
	a.mu.Unlock()
	if err := fsx.Write(a.cursors(), data, 0o600); err != nil {
		a.link.Log().Debug().Err(err).Msg("Failed to save Buzz cursors")
	}
}

// watch registers a channel for message tracking.
func (a *account) watch(id string, state *channel) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.watched[id] == nil {
		a.order = append(a.order, id)
	}
	a.watched[id] = state
}

// forget stops tracking a channel.
func (a *account) forget(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.watched, id)
	a.order = slices.DeleteFunc(a.order, func(other string) bool { return other == id })
}

// seed initializes a channel cursor from recent messages without replaying history.
func (a *account) seed(ctx context.Context, id string, direct bool) {
	state := &channel{Direct: direct}
	events, err := a.listed(ctx, "messages", "get", "--channel", id, "--limit", strconv.Itoa(fetchLimit))
	if err != nil {
		state.Last = time.Now().Unix()
		a.link.Log().Debug().Str("channel", id).Err(err).Msg("Failed to fetch initial Buzz channel history; starting from now")
	}
	for _, event := range events {
		if id := text(event["id"]); id != "" {
			state.saw(id)
			content, _ := event["content"].(string)
			state.remember(id, strings.ToLower(text(event["pubkey"])), content)
		}
		state.Last = max(state.Last, number(event["created_at"]))
		a.root(event)
	}
	a.watch(id, state)
	for _, event := range events {
		a.latch(id, state, event)
	}
}

// looksDirect reports whether channel metadata matches a Buzz DM channel.
func (a *account) looksDirect(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return strings.TrimSpace(a.titles[id]) == "DM" && a.about[id] == ""
}

// discover syncs DMs and newly joined channels from the relay.
func (a *account) discover(ctx context.Context, restored map[string]*channel, first bool) {
	take := func(id string) {
		a.mu.Lock()
		held := a.watched[id] != nil || a.restricted[id]
		a.mu.Unlock()
		if id == "" || held {
			return
		}
		if kept := restored[id]; kept != nil {
			kept.Direct = true
			a.watch(id, kept)
		} else if first {
			a.seed(ctx, id, true)
		} else {
			a.watch(id, &channel{Direct: true})
		}
		a.mu.Lock()
		a.titles[id] = strs.Filled(a.titles[id], "DM")
		a.mu.Unlock()
	}
	if chats, err := a.listed(ctx, "dms", "list"); err == nil {
		for _, one := range chats {
			take(text(one["dm_id"]))
		}
	}
	channels, err := a.listed(ctx, "channels", "list")
	if err != nil {
		return
	}
	for _, one := range channels {
		id := text(one["channel_id"])
		if id == "" {
			continue
		}
		a.mu.Lock()
		a.titles[id], a.about[id] = strs.Filled(text(one["name"]), id), strings.TrimSpace(text(one["description"]))
		state, refused := a.watched[id], a.restricted[id]
		a.mu.Unlock()
		switch {
		case refused:
		case a.looksDirect(id):
			if state != nil {
				a.mu.Lock()
				state.Direct = true
				a.mu.Unlock()
			} else {
				take(id)
			}
		case state == nil && !first && len(a.chosen) == 0:
			// Track newly joined channels starting from their current messages.
			a.seed(ctx, id, false)
			a.link.Log().Info().Str("channel", a.link.Hashed(id)).Msg("Subscribed to newly joined Buzz channel")
		}
	}
}

// poll periodically fetches new messages and discovers channels when WebSocket reception is inactive.
func (a *account) poll(ctx context.Context) {
	ticker := time.NewTicker(a.every)
	defer ticker.Stop()
	for round := 1; ; round++ {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if round%discoverEvery == 0 {
			a.discover(ctx, nil, false)
		}
		a.mu.Lock()
		order := slices.Clone(a.order)
		a.mu.Unlock()
		changed := false
		for _, id := range order {
			a.mu.Lock()
			state := a.watched[id]
			a.mu.Unlock()
			if state == nil {
				continue
			}
			args := []string{"messages", "get", "--channel", id, "--limit", strconv.Itoa(fetchLimit)}
			a.mu.Lock()
			if state.Last != 0 {
				args = append(args, "--since", strconv.FormatInt(state.Last, 10))
			}
			a.mu.Unlock()
			events, err := a.listed(ctx, args...)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				a.link.Log().Debug().Str("channel", id).Err(err).Msg("Failed to poll Buzz channel")
				continue
			}
			for _, event := range events {
				changed = a.heard(ctx, id, state, event) || changed
			}
		}
		if changed {
			a.keep()
		}
	}
}
