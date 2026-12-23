package gateway

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/wire"
)

// generic is the identity announced when no chat app is configured: the connector picks the chat app, and chats are namespaced by the
// chat app each event names.
const generic = "relay"

// Bounds on per-connection memory.
const (
	seenKept     = 512
	answeredKept = 256
	draftsKept   = 512
	threadsKept  = 256
	recentKept   = 1024
	routesKept   = 4096
	contextKept  = 256
)

// idleWait bounds the wait for the connector to acknowledge going idle at disconnect, leaving the rest of the disconnect budget for
// draining in-flight results. dormantWait bounds the same wait before a machine suspend, which has no such budget.
const (
	idleWait    = 2 * time.Second
	dormantWait = 10 * time.Second
)

// platformName matches a chat app name used as a chat ID namespace.
var platformName = lazyRegexp(`^[a-z][a-z0-9_-]{0,31}$`)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// chatID returns the namespaced chat ID for a chat app's own chat ID. One link can front several chat apps whose IDs may collide, so
// every chat ID carries its chat app ("discord/123").
func chatID(platform, raw string) string {
	if platform == "" || platform == generic {
		return raw
	}
	return platform + "/" + raw
}

// address parses a delivery target: "app/chat" or "app/chat:thread", where a bare chat belongs to the first fronted chat app. A Matrix
// room ID carries its server after a colon ("!room:example.org"), so a Matrix target names a thread only after a second colon.
func address(text string) gateway.Chat {
	text = strings.TrimSpace(text)
	head, rest, scoped := strings.Cut(text, "/")
	if !scoped || !platformName().MatchString(head) {
		head, rest = "", text
	}
	chat := gateway.Chat{ID: chatID(head, rest)}
	if head == "matrix" && strings.Count(rest, ":") < 2 {
		return chat
	}
	if at := strings.LastIndex(rest, ":"); at > 0 && at < len(rest)-1 {
		chat.ID, chat.Thread = chatID(head, rest[:at]), rest[at+1:]
	}
	return chat
}

// learned is the egress routing a chat taught the link inbound. The connector resolves the owning tenant of an outbound frame from
// its scope and author, so the link echoes what it saw.
type learned struct {
	Platform string `json:"platform,omitempty"`
	Scope    string `json:"scope,omitempty"`
	// Author of the latest message; for a direct chat the sole discriminator, otherwise the fallback when the scope has no route.
	User string `json:"user,omitempty"`
	Kind string `json:"kind,omitempty"`
	// Agent profile the connector routed the chat to, echoed so its next forward for the chat reaches the same agent.
	Profile string `json:"profile,omitempty"`
	// Latest inbound message ID, the anchor for status frames that carry no anchor of their own.
	Last string `json:"-"`
}

// conn is a live connector link for one profile.
type conn struct {
	link        *gateway.Link
	apps        *Apps
	state       *profile
	settings    settings
	credentials wire.Credentials
	transport   *wire.Transport
	media       *wire.MediaClient
	// Marks every prompt ID this process mints, so a sibling agent that receives the same fanned-out press stays quiet.
	nonce string

	ctx    context.Context
	cancel context.CancelFunc
	group  sync.WaitGroup

	mu sync.Mutex
	// Egress routing by namespaced chat ID, and the latest inbound message per chat app chat ID (for connector interrupts).
	routes *fifo[string, learned]
	recent *fifo[string, gateway.Message]
	// Inbound replay identities already delivered.
	seen *fifo[string, struct{}]
	// Ordered inbound work by chat.
	lanes map[string][]func()
	// Interactive prompts waiting for a press, numbered prompts waiting for a typed number by chat and thread, and the chats of
	// prompts already settled here.
	prompts  map[string]*prompt
	typed    map[string]*prompt
	answered *fifo[string, gateway.Chat]
	// Native draft streams by chat and thread, the streams already sealed, the chats whose late draft was already logged, and the
	// draft counter.
	streams   *fifo[string, *draft]
	sealed    *fifo[string, sealing]
	swallowed *fifo[string, struct{}]
	drafted   int64
	// Open task cards by chat and thread.
	cards *fifo[string, string]
	// Threads the connector's auto-thread policy created, by namespaced chat ID and thread, with the name it gave each.
	threads *fifo[string, string]
	// Threads a reply will be auto-threaded into that do not exist yet.
	prospective *fifo[string, struct{}]
	// Surrounding channel messages the connector attached to the latest event of each chat.
	context *fifo[string, []gateway.Message]
	// Commands the gateway publishes, for the Slack parent command.
	commands []gateway.Command
	closed   bool
}

// open builds an unstarted connection.
func open(link *gateway.Link, apps *Apps, state *profile, s settings, credentials wire.Credentials) *conn {
	var nonce [3]byte
	rand.Read(nonce[:])
	// Draft IDs key the connector's sealed-stream records, which outlive this connection and this process, so the counter starts
	// at a random 49-bit value (inside a JavaScript number) rather than at zero, where a reused ID would be dropped as a late frame.
	var seed [8]byte
	rand.Read(seed[:])
	c := &conn{link: link, apps: apps, state: state, settings: s, credentials: credentials, nonce: hex.EncodeToString(nonce[:]),
		drafted: int64(binary.BigEndian.Uint64(seed[:]) >> 15), routes: newFifo[string, learned](routesKept),
		recent: newFifo[string, gateway.Message](recentKept), seen: newFifo[string, struct{}](seenKept), lanes: map[string][]func(){},
		prompts: map[string]*prompt{}, typed: map[string]*prompt{}, answered: newFifo[string, gateway.Chat](answeredKept),
		streams: newFifo[string, *draft](draftsKept), sealed: newFifo[string, sealing](draftsKept),
		swallowed: newFifo[string, struct{}](draftsKept), cards: newFifo[string, string](draftsKept),
		threads: newFifo[string, string](threadsKept), prospective: newFifo[string, struct{}](threadsKept),
		context: newFifo[string, []gateway.Message](contextKept)}
	c.ctx, c.cancel = context.WithCancel(link.Context())
	for _, key := range state.memory.routing() {
		if route, ok := state.memory.route(key); ok {
			c.routes.put(key, route)
		}
	}
	c.media = wire.NewMediaClient(wire.NewConnector(s.dial, link.Env()), credentials, link.Log())
	c.transport = wire.New(wire.Options{URL: s.dial, Identities: s.identities, Credentials: credentials, Env: link.Env(), Handler: c,
		Refusals: &apps.refusals, Manifest: state.memory.declared(), Problem: func() string { return apps.problem(state) }, Log: link.Log()})
	return c
}

// start dials the connector and waits for the handshake.
func (c *conn) start(ctx context.Context) error {
	if err := c.transport.Connect(ctx); err != nil {
		return failedOpen(err)
	}
	primary, err := c.transport.Handshake(ctx)
	if err != nil {
		return failedOpen(err)
	}
	c.link.Log().Info().Str("platform", primary.Platform).Str("label", primary.Label).Int("limit", primary.Limit).
		Strs("ops", primary.Ops).Msg("Connector handshake completed")
	return nil
}

// failedOpen turns a dial or handshake failure into the problem the chat app status shows.
func failedOpen(err error) error {
	var missing *wire.MissingCredentials
	if errors.As(err, &missing) || errors.Is(err, wire.ErrRevoked) {
		return err
	}
	return fmt.Errorf("Could not connect to the connector: %s.", strings.TrimSuffix(err.Error(), "."))
}

// Close asks the connector to buffer what arrives while the link is away, then drains in-flight results and closes the socket
// within the disconnect budget.
func (c *conn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	c.apps.leave(c.state, c)
	budget := c.link.Config.GetDuration(gatewayconfig.DisconnectTimeout)
	if budget <= 0 {
		budget = 5 * time.Second
	}
	began := time.Now()
	c.transport.GoIdle(min(idleWait, budget/2))
	err := c.transport.Close(budget - time.Since(began))
	c.cancel()
	stopped := make(chan struct{})
	go func() {
		c.group.Wait()
		close(stopped)
	}()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-stopped:
	case <-timer.C:
	}
	return err
}

// Dropped reports a link that stopped for good to the gateway, which closes it and reconnects on its own schedule. A revocation is
// remembered, so the reconnect reports it without dialing until the credentials change.
func (c *conn) Dropped(err error) {
	if errors.Is(err, wire.ErrRevoked) {
		c.apps.revoke(c.state, c.credentials)
		c.link.Log().Warn().Msg("The connector revoked this agent's credentials; the connector link is disabled")
	}
	var missing *wire.MissingCredentials
	if errors.As(err, &missing) && c.settings.provider.URL != "" {
		// The connector answers the same until provisioning succeeds, so the reconnect waits until provisioning is due.
		c.apps.mu.Lock()
		next := c.state.next
		c.apps.mu.Unlock()
		err = &gateway.Later{Err: err, Until: next}
	}
	// The gateway closes the connection while handling the loss, which waits on the reader this runs on, so it runs apart.
	go c.link.Lost(err)
}

// Identity implements gateway.Identified, so two profiles cannot run one connector identity at once.
func (c *conn) Identity() gateway.Person {
	return gateway.Person{ID: c.credentials.ID, Name: c.settings.display}
}

// target is where an outbound frame goes.
type target struct {
	chat gateway.Chat
	// Chat app, its own chat ID the frame addresses, and the thread it posts into.
	platform, raw, thread string
	// prospective marks a thread the connector's auto-thread policy has not created yet: frames go to the parent, anchored on the
	// message the thread will hang from.
	prospective bool
	descriptor  wire.Descriptor
	route       learned
}

// split returns the chat app and its own chat ID for a namespaced chat ID. A bare ID belongs to the first fronted chat app.
func (c *conn) split(id string) (string, string) {
	if head, rest, ok := strings.Cut(id, "/"); ok && platformName().MatchString(head) {
		return head, rest
	}
	if primary := c.settings.identities[0].Platform; primary != generic {
		return primary, id
	}
	return "", id
}

// target resolves chat to the frame destination. Discord threads are channels of their own, so a frame for a Discord thread
// addresses the thread; elsewhere it addresses the chat and names the thread in metadata. A thread the connector has not created yet
// is addressed through its parent, where the reply creates it.
func (c *conn) target(chat gateway.Chat) (target, error) {
	platform, raw := c.split(chat.ID)
	if platform != "" && c.settings.identities[0].Platform != generic && !c.transport.Fronts(platform) {
		return target{}, gateway.Refuse(fmt.Errorf("The connector does not carry %s for this agent, so nothing was sent to %s.", platform, chat.ID))
	}
	t := target{chat: chat, platform: platform, raw: raw, thread: chat.Thread}
	c.mu.Lock()
	t.route, _ = c.routes.get(chat.ID)
	pending := c.prospective.has(key(chat))
	c.mu.Unlock()
	switch {
	case pending:
		t.thread, t.prospective = "", true
	case platform == "discord" && chat.Thread != "":
		t.raw = chat.Thread
	}
	t.descriptor = c.descriptor(platform)
	return t, nil
}

// descriptor returns the descriptor governing a chat app: its own when negotiated, else the first one, else the placeholder.
func (c *conn) descriptor(platform string) wire.Descriptor {
	if descriptor, ok := c.transport.Descriptor(platform); ok && platform != "" {
		return descriptor
	}
	if primary, ok := c.transport.Primary(); ok {
		return primary
	}
	return wire.Placeholder(platform)
}

// metadata returns the metadata of a frame for t: the tenant discriminators learned inbound and the thread it posts into.
func (c *conn) metadata(t target) *wire.Metadata {
	return &wire.Metadata{ScopeID: t.route.Scope, UserID: t.route.User, Profile: t.route.Profile, ThreadID: t.thread}
}

// request sends one op for t.
func (c *conn) request(ctx context.Context, t target, action wire.Action) wire.Result {
	action.ChatID = t.raw
	result := c.transport.Request(ctx, action, t.platform)
	if result.Declined() {
		c.link.Log().Warn().Str("op", action.Op).Str("chat", t.chat.ID).Str("error", result.Refusal()).Msg("The connector declined this destination")
	}
	return result
}

// fault turns a failed result into an error. A refusal of the destination is permanent, so it is never retried or sent another way.
func fault(what string, result wire.Result) error {
	switch {
	case result.Success:
		return nil
	case result.Declined():
		return gateway.Decline(fmt.Errorf("The connector refused this destination: %s.", strings.TrimSuffix(result.Refusal(), ".")))
	case result.Ambiguous:
		return fmt.Errorf("The connector did not confirm the %s, so it may or may not have arrived: %s.", what, strings.TrimSuffix(result.Error, "."))
	case lostChat(result.Error):
		// The fronted chat app lost the whole chat for good, so scheduled deliveries stop trying it until it is reached again.
		return gateway.RefuseGone(fmt.Errorf("The connector could not deliver the %s: %s.", what, strings.TrimSuffix(result.Error, ".")))
	}
	return fmt.Errorf("The connector could not deliver the %s: %s.", what, strings.TrimSuffix(cmp.Or(result.Error, "it gave no reason"), "."))
}

// The connector passes on the words of the chat app it fronts. Some say the bot lost the whole chat for good (it was blocked or removed,
// the person deactivated, posting forbidden); a chat that was not found is lost too, unless what was missing is a message, topic or
// thread inside it.
var (
	forbiddenMarks = []string{"forbidden", "bot was blocked", "blocked by the user", "user is deactivated", "not enough rights",
		"have no rights", "not a member"}
	partMarks = []string{"message to edit not found", "message to reply not found", "thread not found", "topic_deleted", "message_id_invalid"}
)

// lostChat reports whether said, a fronted chat app's failure, proves the bot lost the whole chat for good.
func lostChat(said string) bool {
	said = strings.ToLower(said)
	has := func(marks []string) bool {
		return slices.ContainsFunc(marks, func(mark string) bool { return strings.Contains(said, mark) })
	}
	return has(forbiddenMarks) || strings.Contains(said, "chat not found") && !has(partMarks)
}

// key identifies a chat and thread.
func key(chat gateway.Chat) string {
	return chat.ID + "\x00" + chat.Thread
}

// Describe implements gateway.Describer.
func (c *conn) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	t, err := c.target(gateway.Chat{ID: id})
	if err != nil {
		return gateway.Chat{}, err
	}
	if !t.descriptor.Supports(wire.OpChatInfo) {
		return gateway.Chat{ID: id, Title: t.raw, Kind: gateway.Direct}, nil
	}
	name, kind := c.transport.ChatInfo(ctx, t.raw, t.platform)
	return gateway.Chat{ID: id, Title: name, Kind: kinded(kind)}, nil
}

// Fetch implements gateway.Fetcher for connector re-hosts, which need the agent's bearer. A re-host the connector moved off its own
// origin, and any other address, is fetched the way the gateway fetches a public URL: without the bearer and behind its
// private-network guard.
func (c *conn) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	address := cmp.Or(file.ID, file.URL)
	if c.media.Rehosted(address) {
		body, err := c.media.Open(ctx, address)
		var moved *wire.Moved
		if !errors.As(err, &moved) {
			return body, err
		}
		address = moved.URL
	}
	body, _, err := c.link.Open(ctx, gateway.File{URL: address, Name: file.Name, MIME: file.MIME, Kind: file.Kind})
	return body, err
}

// Fits implements gateway.Fitted with the descriptor negotiated for the chat's own chat app: one link fronts chat apps whose limits,
// length units and native controls differ, so each chat is measured and offered choices by its own.
func (c *conn) Fits(chat gateway.Chat) (gateway.Fit, bool) {
	platform, _ := c.split(chat.ID)
	descriptor := c.descriptor(platform)
	return gateway.Fit{Limit: descriptor.Limit, Measure: descriptor.Measure, Buttons: descriptor.Supports(wire.OpPrompt)}, true
}

// Holding implements gateway.Holder: events the connector delivered are still waiting in their chat lanes.
func (c *conn) Holding() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.lanes) > 0
}

// GoDormant quiets the link for a machine suspend: the connector buffers what arrives for this agent and the socket closes while the
// link stays up, so the redial on wake makes the connector replay the buffer. It reports false, leaving the link connected and
// serving, when the connector did not acknowledge within ctx's deadline or dormantWait.
func (c *conn) GoDormant(ctx context.Context) bool {
	wait := dormantWait
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline))
	}
	return wait > 0 && c.transport.GoDormant(wait)
}

// HoldRedial parks the link's redials until ReleaseRedial, or a minute at most, so the socket GoDormant closed is not redialed before
// the suspend lands. The transport always takes the hold.
func (c *conn) HoldRedial() bool {
	c.transport.HoldRedial()
	return true
}

// ReleaseRedial lets the link redial again, for a suspend that did not land.
func (c *conn) ReleaseRedial() bool {
	c.transport.ReleaseRedial()
	return true
}

// Wakes reports whether the connector has a wake address to visit when a message waits for this agent while its machine sleeps; without
// one, the idle self-suspend keeps the machine awake rather than leaving the buffered messages with nobody to wake it (gateway.Woken).
func (c *conn) Wakes() bool {
	return c.settings.wake != ""
}

// provisioning keeps asking the connector for credentials while the link runs without them, at the provisioning pace, and
// reconnects the link once they are issued so it authenticates with them and declares its relevance policy.
func (c *conn) provisioning() {
	for {
		c.apps.mu.Lock()
		next := c.state.next
		c.apps.mu.Unlock()
		timer := time.NewTimer(max(time.Until(next), time.Second))
		select {
		case <-c.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		issued := c.apps.credentials(c.ctx, c.link, c.settings, c.state)
		if c.ctx.Err() != nil {
			return
		}
		if issued.Ready() {
			c.link.Log().Info().Msg("Connector credentials were issued; reconnecting the link to use them")
			// The gateway closes this connection while handling the loss, which waits on this goroutine, so it runs apart.
			go c.link.Lost(errors.New("The connector issued credentials for this agent, so the link reconnects to use them."))
			return
		}
	}
}

// History implements gateway.Historian with the surrounding channel messages the connector attached to the chat's latest event. They
// are reference only: the connector already decided the addressed message was relevant.
func (c *conn) History(_ context.Context, chat gateway.Chat, limit int, _ string) ([]gateway.Message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	found, _ := c.context.get(key(chat))
	if limit > 0 && len(found) > limit {
		found = found[len(found)-limit:]
	}
	return append([]gateway.Message(nil), found...), nil
}

// Menu implements gateway.Menu. The connector holds the Discord bot token, so the link declares the command set on its Discord hello
// and the connector reconciles Discord's registration; commands still arrive as forwarded interactions.
func (c *conn) Menu(_ context.Context, commands []gateway.Command) error {
	c.mu.Lock()
	c.commands = commands
	c.mu.Unlock()
	declared := manifest(commands)
	c.state.memory.declare(declared)
	c.transport.SetManifest(declared)
	return nil
}

// declare sends the relevance policy of every fronted chat app to the connector, which applies it before delivery so excluded
// messages never wake this agent. It is declared on every connect as a full replacement; a failure leaves the connector's previous
// policy in place and never blocks the link.
func (c *conn) declare() {
	connector := wire.NewConnector(c.settings.dial, c.link.Env())
	fronted := c.settings.fronted()
	for _, platform := range fronted {
		policy := relevance(c.link.Config, platform, len(fronted))
		if policy == nil {
			continue
		}
		status, err := connector.Policy(c.ctx, c.credentials.Bearer(), *policy)
		switch {
		case err != nil:
			c.link.Log().Warn().Str("platform", platform).Err(err).Msg("Could not declare the relevance policy to the connector")
		case status/100 == 2:
			c.link.Log().Info().Str("platform", platform).Bool("require_address", policy.RequireAddress).Int("free_scopes", len(policy.FreeScopes)).
				Bool("allow_bots", policy.AllowBots).Msg("Declared the relevance policy to the connector")
		default:
			c.link.Log().Warn().Str("platform", platform).Int("status", status).
				Msg("The connector did not accept the relevance policy and keeps its previous one")
		}
	}
}

// kinded maps a connector chat type to a gateway chat kind.
func kinded(kind string) string {
	switch kind {
	case "dm", "":
		return gateway.Direct
	case "channel":
		return gateway.Channel
	}
	return gateway.Group
}
