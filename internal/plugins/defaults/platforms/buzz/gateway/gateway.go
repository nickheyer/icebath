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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/packages"
	buzzconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/buzz/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kinds of event that are messages, that mark a message with an emoji, that take back an event of its author's, and that tell of a
// channel joined or left
const (
	chatKind       = 9
	reactionKind   = 7
	deletionKind   = 5
	membershipKind = 44100
)

// Kinds of event that carry what people write: chat messages, and the posts of forums with their comments
var messageKinds = []int{chatKind, 45001, 45003}

// Kinds of event a channel is asked for: what people write, the marks they set and what they take back
var heardKinds = append(slices.Clone(messageKinds), reactionKind, deletionKind)

// How many messages are asked for at once, how long one run of the buzz program may take, and how many rounds of asking pass between two
// looks for new chats
const (
	fetchLimit    = 50
	programLimit  = 30 * time.Second
	discoverEvery = 5
)

// seenKept is how many of a channel's message ids are remembered as heard, with each message's author and full text for the messages
// that answer it. rootsKept is how many messages have their thread remembered for the answers that go into it.
const (
	seenKept  = 500
	rootsKept = 512
)

// messageLimit is the most characters icebath puts in one Buzz message. The host splits a longer reply into several messages.
const messageLimit = 4096

// What the agent is told of writing in Buzz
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

// What is known of one message: who wrote it and how it starts, for a later message that answers it
type known struct {
	Author  string `json:"author"`
	Snippet string `json:"snippet"`
}

// A channel or a chat with one person the account hears in
type channel struct {
	Direct bool `json:"direct"`
	// When the newest message heard there was written, in seconds since 1970, and the ids of the last messages heard
	Last int64    `json:"last_ts"`
	Seen []string `json:"seen"`
	// What is known of the last messages there, by id
	meta  map[string]known
	order []string
	// The last marks people set there, by the id of the event that set each, so one taken back is told as taken off
	reactions map[string]reacted
	reacting  []string
}

// A mark someone set on a message, and who set it
type reacted struct {
	author   string
	reaction gateway.Reaction
}

// Keeps a mark someone set, the oldest let go of past the most kept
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

// Whether the message was heard there before, kept as heard from now
func (c *channel) saw(id string) bool {
	if slices.Contains(c.Seen, id) {
		return true
	}
	if c.Seen = append(c.Seen, id); len(c.Seen) > seenKept {
		c.Seen = c.Seen[len(c.Seen)-seenKept:]
	}
	return false
}

// Keeps who wrote the message and how it starts, for the messages that answer it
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

// What the file of where the channels were left off holds: the account and the relay it is of, and each channel by its id
type marks struct {
	Identity string              `json:"identity"`
	Relay    string              `json:"relay"`
	Channels map[string]*channel `json:"channels"`
}

// What a user was last found to be called, and when
type label struct {
	name string
	at   time.Time
}

// The people of a channel by their keys, as the relay last listed them, and when
type roster struct {
	keys []string
	at   time.Time
}

// What the buzz program said: how it ended and what it wrote
type ran struct {
	code     int
	out, err string
}

// A profile's account in a Buzz community
type account struct {
	link *gateway.Link
	// The host of the profile's commands, whose environment the buzz program runs in
	terminal *terminal.Terminal
	// The relay, the buzz program, and the key and the owner's approval the account signs in with
	relay, program, key, approval string
	// Channels the profile names, how often the relay is asked, and how the account hears
	chosen    []string
	every     time.Duration
	transport string
	// Hosts files may come from, by where each is reached, and the people who get a mark for a message rather than an answer
	hosts     map[string]bool
	reactOnly map[string]bool
	// Runs the buzz program
	run func(ctx context.Context, args []string, input *string) (ran, error)

	mu sync.Mutex
	// Who the account is: its public key, the same written as an npub, and what it is called
	self, selfNpub, displayName string
	// The channels heard in, in the order they were taken up, and those the relay refused to tell of
	watched    map[string]*channel
	order      []string
	restricted map[string]bool
	// What each channel is called and says of itself, as the relay lists it, and what each person is called
	titles map[string]string
	about  map[string]string
	people map[string]label
	// The people of each channel, kept a while for the names a message calls
	rosters map[string]roster
	// What files people sent are checked against once fetched, by their address, oldest first
	digests     map[string]string
	digestOrder []string
	// The first message of the thread each message is in, by the message
	roots     map[string]string
	rootOrder []string
	// When the account last looked for channels it joined, which the relay is asked of from then on
	joined int64
	// Ends the hearing, which closes done once it ended
	stop context.CancelFunc
	done chan struct{}
}

// Where a host is reached, as the lists of hosts files may come from hold it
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

// How the buzz program is found and run
var (
	locate = (*account).find
	invoke = (*account).execute
)

// The buzz program: the one the settings name, otherwise the one on the PATH the profile's commands get, otherwise the one in the bin
// folder of the user's home. Empty when there is none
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

// The key and the owner's approval of the credentials the buzz program keeps: those of the file named, otherwise those of the first file of
// the program's own folder in the user's home that holds a key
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

// The key and the owner's approval one file of credentials holds, as the buzz program writes such files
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

func connect(ctx context.Context, link *gateway.Link, host *terminal.Terminal) (gateway.Connection, error) {
	cfg := link.Config
	a := &account{link: link, terminal: host, relay: strings.TrimSpace(cfg.GetString(buzzconfig.RelayURL)),
		key: strings.TrimSpace(cfg.GetString(buzzconfig.PrivateKey)), approval: strings.TrimSpace(cfg.GetString(buzzconfig.AuthTag)),
		every: cfg.GetDuration(buzzconfig.PollInterval), transport: cfg.GetString(buzzconfig.Transport),
		hosts: map[string]bool{}, reactOnly: map[string]bool{}, watched: map[string]*channel{}, restricted: map[string]bool{},
		titles: map[string]string{}, about: map[string]string{}, people: map[string]label{}, rosters: map[string]roster{},
		digests: map[string]string{}, roots: map[string]string{}, done: make(chan struct{})}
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
	// Without a key of its own the profile signs in with the credentials the buzz program keeps, and a file named gives what is not set
	if file := cfg.GetString(buzzconfig.Credentials); a.key == "" || strings.TrimSpace(file) != "" && a.approval == "" {
		key, approval := credentials(file)
		a.key, a.approval = strs.Filled(a.key, key), strs.Filled(a.approval, approval)
	}
	if a.program == "" {
		return nil, errors.New("The buzz program is not on this computer. Install it from https://github.com/block/buzz, or say where it is in " +
			"/settings buzz.")
	}
	if a.key == "" {
		return nil, errors.New("Buzz needs a private key to sign in. Set Private key in /settings buzz.")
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
	// Files an earlier connection fetched or sent and did not get to let go of go now
	for _, folder := range []string{"incoming", "outgoing"} {
		os.RemoveAll(filepath.Join(link.Folder(), folder))
	}
	if err := a.start(ctx); err != nil {
		return nil, err
	}
	return a, nil
}

// Signs the account in and starts hearing: who it is, the channels it hears in, where each was left off, and then the connection to the
// relay or the asking
func (a *account) start(ctx context.Context) error {
	who, err := a.listed(ctx, "users", "get")
	if err != nil {
		return fmt.Errorf("Buzz could not say who the account is at %s: %w.", a.relay, err)
	}
	if len(who) == 0 || text(who[0]["pubkey"]) == "" {
		return errors.New("Buzz has no account for this key. Check that the key is a community member.")
	}
	a.self = strings.ToLower(text(who[0]["pubkey"]))
	a.selfNpub, a.displayName = npub(a.self), strings.TrimSpace(text(who[0]["display_name"]))
	channels, err := a.listed(ctx, "channels", "list")
	if err != nil {
		return fmt.Errorf("Buzz could not list the account's channels: %w.", err)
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
	// The connection to the relay has a while to sign in. Without one the account asks every so often, unless the profile wants the
	// connection alone
	select {
	case err := <-ready:
		if err != nil && a.transport == buzzconfig.TransportSocket {
			stop()
			return fmt.Errorf("Buzz could not keep a connection open to the relay: %w.", err)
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

// Whether the profile lets the user talk to the agent in the chat, as the host of the chat apps says. false with no host to ask
func (a *account) lets(chat gateway.Chat, person gateway.Person) bool {
	return a.link.Lets(chat, person)
}

// Environment of the buzz program: the profile's as its commands get it, the home folder the user's own so the program finds what it
// keeps there, and the relay and what the account signs in with, each forced through, as no command of the profile gets a variable of
// Buzz's own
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

// Runs the buzz program with the arguments, what it reads handed to it when there is any. It runs in a group of its own that dies with
// icebath, and its whole tree is ended once it runs out of time or the context ends
func (a *account) execute(ctx context.Context, args []string, input *string) (ran, error) {
	command := exec.Command(a.program, args...)
	command.Env = proc.Environ(a.environ())
	if input != nil {
		command.Stdin = strings.NewReader(*input)
	}
	var out, problems bytes.Buffer
	command.Stdout, command.Stderr = &out, &problems
	// What a child of the program left running still writes is let go of a while after the program ended
	command.WaitDelay = 2 * time.Second
	terminal.NewSession(command)
	proc.HideWindow(command)
	if err := command.Start(); err != nil {
		return ran{}, fmt.Errorf("the buzz program could not be run: %w", err)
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

// The buzz program ended with a failure
type refusal struct {
	said string
	// The relay could not be reached, so the same thing may work later
	later bool
}

func (r *refusal) Error() string { return r.said }

// Why the buzz program failed, as it says so itself, the path given named by the name of its file alone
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
		said = fmt.Sprintf("the buzz program ended with code %d", result.code)
	}
	if hide != "" {
		said = strings.ReplaceAll(said, hide, filepath.Base(hide))
	}
	return &refusal{said: strings.TrimRight(said, ". \n"), later: result.code == 2 || result.code == 124}
}

// Runs the buzz program and reads the list it prints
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

// A value the buzz program or the relay wrote, as text. Empty for none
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

// A value the buzz program or the relay wrote, as a whole number. Zero for one that is no number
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

// File the account keeps where it left off in each channel in
func (a *account) cursors() string {
	return filepath.Join(a.link.Folder(), "cursors.json")
}

// Where each channel was left off when the account last heard there, none when the file is of another account or another relay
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

// Keeps where each channel is left off, so what is written while icebath does not run is heard once it does
func (a *account) keep() {
	a.mu.Lock()
	data, _ := json.MarshalIndent(marks{Identity: a.self, Relay: a.relay, Channels: a.watched}, "", "  ")
	a.mu.Unlock()
	if err := fsx.Write(a.cursors(), data, 0o600); err != nil {
		a.link.Log().Debug().Err(err).Msg("Where Buzz was left off could not be kept")
	}
}

// Hears in the channel from now on, from where it was left off
func (a *account) watch(id string, state *channel) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.watched[id] == nil {
		a.order = append(a.order, id)
	}
	a.watched[id] = state
}

// Hears in the channel no more
func (a *account) forget(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.watched, id)
	a.order = slices.DeleteFunc(a.order, func(other string) bool { return other == id })
}

// Takes up a channel from now: what was written there before counts as heard, and is known for the messages that answer it. A channel
// that could not be read is heard in from now
func (a *account) seed(ctx context.Context, id string, direct bool) {
	state := &channel{Direct: direct}
	events, err := a.listed(ctx, "messages", "get", "--channel", id, "--limit", strconv.Itoa(fetchLimit))
	if err != nil {
		state.Last = time.Now().Unix()
		a.link.Log().Debug().Str("channel", id).Err(err).Msg("A Buzz channel could not be read, so it is heard in from now")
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

// Whether the relay lists the channel the way it lists a chat with one person
func (a *account) looksDirect(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return strings.TrimSpace(a.titles[id]) == "DM" && a.about[id] == ""
}

// Looks for chats with one person and channels the account was added to since it last looked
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
			// A channel the account joined since is heard in from now
			a.seed(ctx, id, false)
			a.link.Log().Info().Str("channel", id).Msg("Buzz hears in a channel the account joined")
		}
	}
}

// Asks the relay for new messages every so often, until the hearing ends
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
				a.link.Log().Debug().Str("channel", id).Err(err).Msg("A Buzz channel could not be asked for its messages")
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
