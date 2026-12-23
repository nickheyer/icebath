package wire

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"

	gatewaywire "github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Link timing.
const (
	// handshakeWait bounds the wait for the first descriptor, and answerWait the wait for one outbound result.
	handshakeWait = 30 * time.Second
	answerWait    = 30 * time.Second
	// teardownWait bounds each step of closing the socket, and drainGrace the wait for in-flight results before it.
	teardownWait = time.Second
	drainGrace   = 5 * time.Second
	// pingEvery is the keepalive interval; a socket silent for deadAfter is dead. The long deadline tolerates WAN latency spikes.
	pingEvery = 30 * time.Second
	deadAfter = pingEvery + 60*time.Second
	writeWait = 10 * time.Second
	// firstRedial and lastRedial bound the reconnect backoff.
	firstRedial = time.Second
	lastRedial  = 30 * time.Second
	// holdLongest caps how long a held redial waits for its release, so a suspend that never lands cannot strand the link offline.
	holdLongest = 60 * time.Second
)

// frameLimit bounds one connector message and a partial line still waiting for its newline, so a broken or hostile connector cannot
// grow the reader's memory without end.
const frameLimit = 16 << 20

// closeUnauthorized is the close code the connector sends when it refuses or revokes the link's credentials; expiredReason is the
// reason it attaches when the upgrade token merely expired, which is never a revocation.
const (
	closeUnauthorized = 4401
	expiredReason     = "expired"
)

// ErrRevoked reports that the connector revoked this agent's credentials after accepting them, which is how it opts an agent out.
var ErrRevoked = errors.New("The connector revoked this agent's credentials, so the connector link is disabled. Issue the agent a new secret to enable it again.")

// errClosed reports a transport that was closed.
var errClosed = errors.New("The connector link was closed.")

// MissingCredentials is returned instead of dialing when the connector requires per-gateway credentials and the link holds none.
// Only provisioning can change the connector's answer.
type MissingCredentials struct {
	// Why the last provisioning attempt failed, or "".
	Problem string
}

func (e *MissingCredentials) Error() string {
	text := "The connector requires credentials for this agent and none were issued yet."
	if problem := strings.TrimSpace(e.Problem); problem != "" {
		text += " The last request for them failed: " + strings.TrimSuffix(problem, ".") + "."
	}
	return text + " icebath keeps requesting them."
}

// Identity is one fronted chat app announced with a hello frame. The first identity is the default for frames that name no chat app.
type Identity struct {
	Platform, Bot string
}

// Command is one entry of the Discord command manifest declared on the Discord hello, which the connector reconciles against
// Discord's registration because it holds the bot token.
type Command struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Options     []CommandOption `json:"options,omitempty"`
}

// CommandOption is a Discord application command option.
type CommandOption struct {
	// Discord option type; 3 is a string.
	Type        int    `json:"type"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

// Handler receives what the connector pushes down the socket. Its methods run on the socket reader, which also delivers every
// outbound result, so they must hand work off and return without waiting on an outbound request.
type Handler interface {
	// Inbound takes one delivered event. taken is called once: with nil when the event was handed off for good (the frame is then
	// acknowledged so a buffered replay advances), or with an error to leave it unacknowledged for redelivery.
	Inbound(event Event, taken func(error))
	// Forwarded takes one passthrough request, acknowledged the same way.
	Forwarded(forward Forward, taken func(error))
	// Interrupted asks to stop the reply running in the session the connector names, in chatID.
	Interrupted(session, chatID string)
	// Dropped reports that the link stopped for good: its credentials were revoked, or a redial needs credentials first.
	Dropped(err error)
}

// Refusals remembers dial URLs whose connector refused an upgrade that carried no credentials. That answer is definitive until
// credentials exist, so the link stops dialing those URLs without them instead of being refused again on every attempt.
type Refusals struct {
	mu   sync.Mutex
	urls map[string]bool
}

// Has reports whether the connector at dial URL address refused an uncredentialed upgrade.
func (r *Refusals) Has(address string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.urls[address]
}

// Forget allows uncredentialed dials to the connector at address again.
func (r *Refusals) Forget(address string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.urls, DialURL(address))
}

// add records a refusal.
func (r *Refusals) add(address string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.urls == nil {
		r.urls = map[string]bool{}
	}
	r.urls[address] = true
}

// Options configure a Transport.
type Options struct {
	// Connector URL in any form DialURL accepts.
	URL string
	// Fronted chat apps, announced in order; empty announces the generic "relay" identity.
	Identities  []Identity
	Credentials Credentials
	// Proxy and CA environment the socket dials through.
	Env      httpx.Env
	Handler  Handler
	Refusals *Refusals
	// Discord command manifest to declare, or nil.
	Manifest []Command
	// Problem returns why the last provisioning attempt failed, for the missing-credentials error.
	Problem func() string
	Log     *zerolog.Logger
}

// waiter resolves once with the first descriptor of a dial, or with the error that ended the wait.
type waiter struct {
	done       chan struct{}
	descriptor Descriptor
	err        error
}

// settle resolves w unless it already resolved. Callers hold the transport lock.
func (w *waiter) settle(descriptor Descriptor, err error) {
	select {
	case <-w.done:
	default:
		w.descriptor, w.err = descriptor, err
		close(w.done)
	}
}

// settled reports whether w resolved. Callers hold the transport lock.
func (w *waiter) settled() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// pending is one outbound request waiting for its result.
type pending struct {
	op string
	// Dial generation the frame went out on.
	generation int
	done       chan Result
	settled    chan struct{}
	once       sync.Once
}

// settle delivers result once.
func (p *pending) settle(result Result) {
	p.once.Do(func() {
		p.done <- result
		close(p.settled)
	})
}

// Transport is the link's WebSocket to the connector. The link dials out and speaks newline-delimited JSON frames: hello, outbound,
// going_idle and inbound_ack go to the connector; descriptor, inbound, outbound_result, interrupt_inbound, going_idle_ack and
// passthrough_forward come back. Each outbound request waits for the result frame naming its request ID, delivered by the reader.
//
// After an unexpected close the transport redials with backoff and announces itself again, which also makes the connector replay
// what it buffered for this agent. A 4401 close after a successful handshake earns one immediate redial with a fresh token, since an
// expired token draws the same close as a revoked secret; a 4401 against the fresh token is a revocation, and the transport stops.
type Transport struct {
	url         string
	identities  []Identity
	credentials Credentials
	env         httpx.Env
	handler     Handler
	refusals    *Refusals
	problem     func() string
	log         *zerolog.Logger

	// Transport lifetime: canceled on Close to stop redials and keepalives.
	ctx    context.Context
	cancel context.CancelFunc
	group  sync.WaitGroup
	// writing serializes frame writes, since the socket takes one writer at a time.
	writing sync.Mutex

	mu       sync.Mutex
	ws       *websocket.Conn
	manifest []Command
	// Dial generation, the first descriptor of this generation (the default for chats of unknown platform), and one per platform.
	generation  int
	first       *Descriptor
	descriptors map[string]Descriptor
	ready       *waiter
	pending     map[string]*pending
	idle        chan bool
	closing     bool
	// handshook is set once any descriptor arrived: a later 4401 means revocation rather than a cold-start race.
	handshook bool
	revoked   bool
	// retrying marks that a provisional 4401 earned a fresh-token redial; retried is the generation that redial opened.
	retrying bool
	retried  int
	// bare reports that the dial in flight carried no credentials.
	bare bool
	// Running redial loops; at most one dialer runs at a time.
	dialers int
	// wait is the backoff the next redial loop starts from. It grows while sockets die young, so a connector that accepts every dial
	// and drops it at once is not redialed every second, and resets once a socket stays up.
	wait time.Duration
	// dormant marks a socket closed on purpose for a suspend; the redial it arms waits for the wake.
	dormant bool
	// hold, while not nil, parks redials until it is closed or holdLongest passes.
	hold chan struct{}
}

// New returns an unconnected transport.
func New(o Options) *Transport {
	identities := o.Identities
	if len(identities) == 0 {
		identities = []Identity{{Platform: "relay"}}
	}
	log := o.Log
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}
	problem := o.Problem
	if problem == nil {
		problem = func() string { return "" }
	}
	refusals := o.Refusals
	if refusals == nil {
		refusals = &Refusals{}
	}
	t := &Transport{url: DialURL(o.URL), identities: identities, credentials: o.Credentials, env: o.Env, handler: o.Handler, refusals: refusals,
		problem: problem, log: log, manifest: o.Manifest, descriptors: map[string]Descriptor{}, pending: map[string]*pending{}}
	t.ctx, t.cancel = context.WithCancel(context.Background())
	return t
}

// Connect dials the connector and announces every fronted identity. Handshake then waits for the first descriptor.
func (t *Transport) Connect(ctx context.Context) error {
	_, err := t.dial(ctx)
	return err
}

// Handshake waits for the first descriptor the connector sends, which governs chats whose platform is unknown.
func (t *Transport) Handshake(ctx context.Context) (Descriptor, error) {
	t.mu.Lock()
	if t.first != nil {
		defer t.mu.Unlock()
		return *t.first, nil
	}
	ready := t.ready
	t.mu.Unlock()
	if ready == nil {
		return Descriptor{}, errors.New("The connector link was not dialed before its handshake.")
	}
	timer := time.NewTimer(handshakeWait)
	defer timer.Stop()
	select {
	case <-ready.done:
		t.mu.Lock()
		defer t.mu.Unlock()
		return ready.descriptor, ready.err
	case <-timer.C:
		return Descriptor{}, errors.New("The connector did not describe its chat apps within 30 seconds.")
	case <-ctx.Done():
		return Descriptor{}, ctx.Err()
	}
}

// dial opens a socket, starts its reader and keepalive, and sends the hellos. It returns the socket it installed.
func (t *Transport) dial(ctx context.Context) (*websocket.Conn, error) {
	header := http.Header{}
	bare := !t.credentials.Ready()
	if !bare {
		header.Set("Authorization", "Bearer "+t.credentials.Bearer())
	}
	t.mu.Lock()
	if t.closing {
		t.mu.Unlock()
		return nil, errClosed
	}
	if bare && !t.handshook && t.refusals.Has(t.url) {
		defer t.mu.Unlock()
		return nil, t.missing()
	}
	t.bare = bare
	// A handshake still waiting on an earlier dial whose socket dropped before the descriptor waits on this one instead.
	if t.ready == nil || t.ready.settled() {
		t.ready = &waiter{done: make(chan struct{})}
	}
	t.generation++
	generation := t.generation
	// A reconnected connector sends one descriptor per hello again, so descriptors never outlive their socket.
	t.first, t.descriptors = nil, map[string]Descriptor{}
	t.mu.Unlock()

	ws, err := gatewaywire.Dial(ctx, t.env, t.url, header)
	if err != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.refused(err) {
			return nil, t.missing()
		}
		return nil, err
	}
	t.mu.Lock()
	if t.closing {
		t.mu.Unlock()
		ws.Close()
		return nil, errClosed
	}
	// The upgrade was accepted, so a pending fresh-token redial reached an auth outcome on this generation. A dial that failed for
	// any other reason leaves the mark for the dial that does.
	if t.retrying {
		t.retried, t.retrying = generation, false
	}
	t.ws, t.dormant = ws, false
	manifest := t.manifest
	t.mu.Unlock()

	ws.SetReadLimit(frameLimit)
	ws.SetReadDeadline(time.Now().Add(deadAfter))
	ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(deadAfter)) })
	gone := make(chan struct{})
	t.group.Add(2)
	go t.read(ws, generation, time.Now(), gone)
	go t.keep(ws, gone)
	for _, identity := range t.identities {
		if err := t.write(ws, t.hello(identity, manifest)); err != nil {
			// The connector may close an uncredentialed socket before the hello lands: either this write sees the 4401, or the reader
			// saw it first and already dropped the socket.
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.refused(err) || t.refusedBare() {
				return nil, t.missing()
			}
			return nil, err
		}
	}
	select {
	case <-gone:
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.refusedBare() {
			return nil, t.missing()
		}
		return nil, errors.New("The connector closed the link while it was announcing its chat apps.")
	default:
	}
	return ws, nil
}

// hello returns the hello frame for identity, carrying the command manifest on the Discord hello. The manifest only keeps Discord's
// registration in sync; a connector that predates it ignores it, and registration failures never affect the handshake.
func (t *Transport) hello(identity Identity, manifest []Command) any {
	frame := struct {
		Type     string    `json:"type"`
		Platform string    `json:"platform"`
		Bot      string    `json:"botId"`
		Manifest []Command `json:"command_manifest,omitempty"`
	}{Type: "hello", Platform: identity.Platform, Bot: identity.Bot}
	if identity.Platform == "discord" {
		frame.Manifest = manifest
	}
	return frame
}

// refusedBare reports whether this uncredentialed dial, before any handshake, targets a URL the connector refused that way. Callers
// hold the lock.
func (t *Transport) refusedBare() bool {
	return !t.handshook && t.bare && t.refusals.Has(t.url)
}

// refused reports, and remembers, a 4401 answer to an upgrade that carried no credentials. A connector that already accepted an
// uncredentialed upgrade does not require credentials, so its later 4401 belongs to the revocation path. Callers hold the lock.
func (t *Transport) refused(err error) bool {
	if t.handshook || !t.bare {
		return false
	}
	if code, _ := closeOf(err); code != closeUnauthorized {
		return false
	}
	t.refusals.add(t.url)
	return true
}

// missing returns the missing-credentials error and resolves a handshake still waiting with it. Callers hold the lock.
func (t *Transport) missing() error {
	err := &MissingCredentials{Problem: t.problem()}
	if t.ready != nil {
		t.ready.settle(Descriptor{}, err)
	}
	return err
}

// write sends one frame as a newline-terminated JSON text message on ws.
func (t *Transport) write(ws *websocket.Conn, frame any) error {
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	t.writing.Lock()
	defer t.writing.Unlock()
	ws.SetWriteDeadline(time.Now().Add(writeWait))
	return ws.WriteMessage(websocket.TextMessage, append(data, '\n'))
}

// send writes frame on the current socket.
func (t *Transport) send(frame any) error {
	t.mu.Lock()
	ws := t.ws
	t.mu.Unlock()
	if ws == nil {
		return errors.New("The connector link is not connected.")
	}
	return t.write(ws, frame)
}

// keep pings ws until it closes, so a dead link is noticed within deadAfter.
func (t *Transport) keep(ws *websocket.Conn, gone chan struct{}) {
	defer t.group.Done()
	ticker := time.NewTicker(pingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-gone:
			return
		case <-t.ctx.Done():
			return
		case <-ticker.C:
			if ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)) != nil {
				return
			}
		}
	}
}

// read pumps frames from ws until it closes, then settles what waited on it and decides whether and how to redial. since is when the
// socket was installed.
func (t *Transport) read(ws *websocket.Conn, generation int, since time.Time, gone chan struct{}) {
	defer t.group.Done()
	defer close(gone)
	var err error
	var partial []byte
	for {
		_, data, failed := ws.ReadMessage()
		if failed != nil {
			err = failed
			break
		}
		ws.SetReadDeadline(time.Now().Add(deadAfter))
		if len(partial)+len(data) > frameLimit {
			err = errors.New("The connector sent a frame longer than the link accepts.")
			ws.Close()
			break
		}
		partial = append(partial, data...)
		for {
			at := bytes.IndexByte(partial, '\n')
			if at < 0 {
				break
			}
			line := bytes.TrimSpace(partial[:at])
			partial = partial[at+1:]
			if len(line) > 0 {
				t.frame(line)
			}
		}
	}
	t.mu.Lock()
	closing := t.closing
	// A connector that requires credentials refused an upgrade that carried none: no dialer is armed, since every redial would be
	// refused the same way until provisioning lands.
	required := t.refused(err)
	code, reason := closeOf(err)
	retry, revoked := false, false
	switch {
	case code == closeUnauthorized && t.handshook && reason == expiredReason:
		if !closing {
			t.log.Warn().Msg("The connector closed the link because its upgrade token expired; reconnecting")
		}
	case code == closeUnauthorized && t.handshook && generation == t.retried:
		t.revoked, revoked = true, true
		if !closing {
			t.log.Warn().Msg("The connector refused a freshly minted upgrade token, so the agent's credentials are revoked; not reconnecting")
		}
	case code == closeUnauthorized && t.handshook && !closing:
		retry, t.retrying = true, true
		t.log.Warn().Msg("The connector closed the link as unauthorized after a handshake; redialing once with a fresh upgrade token")
	case required && !closing:
		t.log.Warn().Msg((&MissingCredentials{Problem: t.problem()}).Error())
	case t.dormant && !closing:
		t.log.Info().Msg("Closed the connector link for a suspend; it redials on wake and the connector replays what it buffered")
	case !closing:
		t.log.Warn().Err(err).Msg("The connector link dropped")
	}
	// Report not connected for the whole outage, so no send registers a request nothing can answer.
	if t.ws == ws && !closing {
		t.ws = nil
	}
	if t.dormant || time.Since(since) >= lastRedial {
		t.wait = firstRedial
	} else {
		t.wait = min(max(t.wait*2, firstRedial), lastRedial)
	}
	var lost []*pending
	for id, p := range t.pending {
		if p.generation <= generation {
			lost = append(lost, p)
			delete(t.pending, id)
		}
	}
	switch {
	case closing || t.dialers > 0 || required:
	case retry:
		t.dialers++
		t.group.Add(1)
		go t.redialFresh()
	case !t.revoked:
		t.dialers++
		t.group.Add(1)
		go t.redial()
	}
	if required {
		t.missing()
	}
	t.mu.Unlock()
	// The reader is the only thing that resolves requests, so every waiter is failed now rather than at its timeout. A media send
	// may have been posted before the socket died, so its result is unconfirmed rather than failed.
	for _, p := range lost {
		p.settle(Result{Error: "relay transport connection lost", Ambiguous: p.op == OpMedia})
	}
	if revoked && !closing {
		t.handler.Dropped(ErrRevoked)
	}
}

// frame dispatches one connector frame.
func (t *Transport) frame(line []byte) {
	o := parse(line)
	if o == nil {
		t.log.Warn().Msg("Skipped a malformed connector frame")
		return
	}
	switch o.text("type") {
	case "descriptor":
		descriptor := readDescriptor(o.object("descriptor"))
		t.mu.Lock()
		if descriptor.Platform != "" {
			t.descriptors[descriptor.Platform] = descriptor
		}
		// The first descriptor of a dial is the default for chats of unknown platform; later ones never replace it.
		if t.first == nil {
			first := descriptor
			t.first = &first
		}
		t.handshook = true
		if t.ready != nil {
			t.ready.settle(descriptor, nil)
		}
		t.mu.Unlock()
	case "inbound":
		t.handler.Inbound(readEvent(o.object("event")), t.taken(o.text("bufferId")))
	case "passthrough_forward":
		t.handler.Forwarded(readForward(o.object("forward")), t.taken(o.text("bufferId")))
	case "interrupt_inbound":
		t.handler.Interrupted(o.text("session_key"), o.text("chat_id"))
	case "outbound_result":
		result := readResult(o.object("result"))
		t.mu.Lock()
		if p, ok := t.pending[o.text("requestId")]; ok {
			p.settle(result)
		}
		t.mu.Unlock()
	case "going_idle_ack":
		t.mu.Lock()
		if t.idle != nil {
			t.idle <- true
			t.idle = nil
		}
		t.mu.Unlock()
	}
}

// taken returns the hand-off callback for a delivered frame: once the handler took it, a buffered replay is acknowledged so the
// connector advances its buffer and never redelivers it; a failed hand-off leaves it unacknowledged for redelivery.
func (t *Transport) taken(buffer string) func(error) {
	var once sync.Once
	return func(err error) {
		once.Do(func() {
			if err != nil {
				t.log.Error().Err(err).Msg("Connector delivery was not handed off and stays unacknowledged for redelivery")
				return
			}
			if buffer == "" {
				return
			}
			frame := struct {
				Type   string `json:"type"`
				Buffer string `json:"bufferId"`
			}{Type: "inbound_ack", Buffer: buffer}
			if err := t.send(frame); err != nil {
				t.log.Debug().Err(err).Str("buffer", buffer).Msg("Could not acknowledge a buffered connector delivery")
			}
		})
	}
}

// redial reconnects with capped exponential backoff until a dial succeeds or the transport closes. A held redial waits for its
// release first.
func (t *Transport) redial() {
	defer t.group.Done()
	t.mu.Lock()
	wait := max(t.wait, firstRedial)
	t.mu.Unlock()
	for {
		timer := time.NewTimer(wait)
		select {
		case <-t.ctx.Done():
			timer.Stop()
			t.idleDialer()
			return
		case <-timer.C:
		}
		if !t.held() {
			t.idleDialer()
			return
		}
		ws, err := t.dial(t.ctx)
		if err == nil {
			if ended, live, dropped := t.finished(ws); ended {
				switch {
				case live:
					t.log.Info().Msg("Reconnected to the connector")
				case dropped != nil:
					t.handler.Dropped(dropped)
				}
				return
			}
			wait = min(wait*2, lastRedial)
			continue
		}
		var missing *MissingCredentials
		switch {
		case t.ctx.Err() != nil:
			t.idleDialer()
			return
		case errors.As(err, &missing):
			// Nothing can be dialed until provisioning lands; the link reconnects from fresh credentials then.
			t.idleDialer()
			t.handler.Dropped(err)
			return
		case t.latch(err):
			t.idleDialer()
			t.handler.Dropped(ErrRevoked)
			return
		}
		t.log.Warn().Err(err).Dur("again", min(wait*2, lastRedial)).Msg("Could not reconnect to the connector")
		wait = min(wait*2, lastRedial)
	}
}

// redialFresh is the one immediate redial after a provisional 4401. It skips the backoff because the likely cause is an upgrade
// token that aged past its life, and every dial mints a fresh one. A 4401 against the fresh token latches revocation; any other
// failure hands off to the backoff loop, as an unexpected close would.
func (t *Transport) redialFresh() {
	defer t.group.Done()
	ws, err := t.dial(t.ctx)
	if err == nil {
		ended, live, dropped := t.finished(ws)
		switch {
		case live:
			t.log.Info().Msg("Reconnected to the connector with a fresh upgrade token")
		case dropped != nil:
			t.handler.Dropped(dropped)
		}
		if !ended {
			t.group.Add(1)
			go t.redial()
		}
		return
	}
	if t.ctx.Err() != nil {
		t.idleDialer()
		return
	}
	if t.latch(err) {
		t.idleDialer()
		t.handler.Dropped(ErrRevoked)
		return
	}
	t.log.Warn().Err(err).Msg("The fresh-token redial to the connector failed")
	t.group.Add(1)
	go t.redial()
}

// finished ends a dialer after a successful dial and reports whether it ended, whether the socket it installed is still the live one,
// and the error the dialer reports as the link dropping. A socket that already died keeps the dialer going, since that socket's reader
// saw this dialer running and armed nothing, unless that reader found the credentials revoked, which it reported, or the connector
// refusing this uncredentialed dial, which the dialer reports as missing credentials: no redial can succeed either way. The check
// shares the lock the reader decides under.
func (t *Transport) finished(ws *websocket.Conn) (bool, bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	live := t.ws == ws
	switch {
	case live || t.closing || t.revoked:
		t.dialers--
		return true, live, nil
	case t.refusedBare():
		t.dialers--
		return true, false, t.missing()
	}
	return false, false, nil
}

// idleDialer records that a dialer stopped.
func (t *Transport) idleDialer() {
	t.mu.Lock()
	t.dialers--
	t.mu.Unlock()
}

// latch judges a dial failure while a fresh-token redial is pending. A 4401 at the upgrade surfaces as the dial error: with reason
// "expired" the token merely aged and nothing latches; any other reason is the second strike and latches revocation.
func (t *Transport) latch(err error) bool {
	code, reason := closeOf(err)
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.retrying || code != closeUnauthorized {
		return false
	}
	t.retrying = false
	if reason == expiredReason {
		return false
	}
	t.revoked = true
	t.log.Warn().Msg("The connector refused the fresh-token redial as unauthorized, so the agent's credentials are revoked; not reconnecting")
	return true
}

// closeOf returns the close code and reason an error carries. An HTTP 401 at the upgrade is read as the unauthorized close.
func closeOf(err error) (int, string) {
	var closed *websocket.CloseError
	if errors.As(err, &closed) {
		return closed.Code, closed.Text
	}
	var answer *gatewaywire.Error
	if errors.As(err, &answer) && answer.Status == http.StatusUnauthorized {
		return closeUnauthorized, strings.TrimSpace(answer.Body)
	}
	return 0, ""
}

// Request sends one outbound op and waits for its result. platform tags the chat app the op targets, with its matching bot ID, so
// the connector validates it against the identities it accumulated; empty uses the connector's session default. A frame that went
// out without an answer returns an unconfirmed result, since the connector may have applied it.
func (t *Transport) Request(ctx context.Context, action Action, platform string) Result {
	t.mu.Lock()
	if t.closing {
		t.mu.Unlock()
		return failure("relay transport closed")
	}
	ws := t.ws
	if ws == nil {
		t.mu.Unlock()
		return failure("relay transport not connected")
	}
	id := token()
	p := &pending{op: action.Op, generation: t.generation, done: make(chan Result, 1), settled: make(chan struct{})}
	t.pending[id] = p
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.pending, id)
		t.mu.Unlock()
	}()
	frame := struct {
		Type      string `json:"type"`
		RequestID string `json:"requestId"`
		Action    Action `json:"action"`
		Platform  string `json:"platform,omitempty"`
		Bot       string `json:"botId,omitempty"`
	}{Type: "outbound", RequestID: id, Action: action, Platform: platform, Bot: t.Bot(platform)}
	if err := t.write(ws, frame); err != nil {
		return failure("relay send failed: " + err.Error())
	}
	timer := time.NewTimer(answerWait)
	defer timer.Stop()
	select {
	case result := <-p.done:
		return result
	case <-timer.C:
		return unconfirmed("relay outbound timed out")
	case <-ctx.Done():
		return unconfirmed("relay outbound abandoned: " + ctx.Err().Error())
	}
}

// ChatInfo asks the connector for a chat's name and kind, defaulting to the ID and "dm".
func (t *Transport) ChatInfo(ctx context.Context, chatID, platform string) (name, kind string) {
	result := t.Request(ctx, Action{Op: OpChatInfo, ChatID: chatID}, platform)
	return firstOf(result.ChatName, chatID), firstOf(result.ChatType, "dm")
}

// GoIdle asks the connector to buffer inbound for this agent instead of delivering it live, and waits up to wait for its
// acknowledgement. The reader keeps serving until then, so an event landing during the switch is delivered rather than lost.
func (t *Transport) GoIdle(wait time.Duration) bool {
	t.mu.Lock()
	ws := t.ws
	if ws == nil || t.closing {
		t.mu.Unlock()
		return false
	}
	ack := make(chan bool, 1)
	t.idle = ack
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		if t.idle == ack {
			t.idle = nil
		}
		t.mu.Unlock()
	}()
	if t.write(ws, struct {
		Type string `json:"type"`
	}{Type: "going_idle"}) != nil {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case acked := <-ack:
		return acked
	case <-timer.C:
		return false
	}
}

// GoDormant quiets the link for a machine suspend. It asks the connector to buffer what arrives for this agent and, once the
// connector acknowledged within wait, closes the socket without closing the transport: the redial that the close arms runs on wake
// (parked by HoldRedial until the suspend lands or fails), and its handshake makes the connector replay the buffer. Without the
// acknowledgement nothing is buffered, so the socket stays open and serving, and it reports false.
func (t *Transport) GoDormant(wait time.Duration) bool {
	if !t.GoIdle(wait) {
		return false
	}
	t.mu.Lock()
	if t.closing {
		t.mu.Unlock()
		return false
	}
	// Marked before the close, so the redial the close arms takes the dormant path.
	t.dormant = true
	ws := t.ws
	t.mu.Unlock()
	if ws != nil {
		ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(teardownWait))
		ws.Close()
	}
	return true
}

// HoldRedial parks redials until ReleaseRedial or holdLongest. A socket closed for a suspend must not be redialed before the suspend
// lands, since the new handshake ends the buffering the suspend depends on.
func (t *Transport) HoldRedial() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.hold == nil {
		t.hold = make(chan struct{})
	}
}

// ReleaseRedial lets parked redials dial again, for a suspend that did not land.
func (t *Transport) ReleaseRedial() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.release(t.hold)
}

// release ends hold when it is still the current one. Callers hold the lock.
func (t *Transport) release(hold chan struct{}) {
	if hold != nil && t.hold == hold {
		close(hold)
		t.hold = nil
	}
}

// held waits while redials are held, at most holdLongest, after which the hold is dropped. It reports false when the transport
// closed meanwhile.
func (t *Transport) held() bool {
	t.mu.Lock()
	hold := t.hold
	t.mu.Unlock()
	if hold == nil {
		return true
	}
	timer := time.NewTimer(holdLongest)
	defer timer.Stop()
	select {
	case <-hold:
		return true
	case <-t.ctx.Done():
		return false
	case <-timer.C:
	}
	t.log.Info().Msg("A suspend did not land while redials were held; reconnecting to the connector")
	t.mu.Lock()
	t.release(hold)
	t.mu.Unlock()
	return true
}

// SetManifest replaces the Discord command manifest, announcing it on the live socket when it changed.
func (t *Transport) SetManifest(manifest []Command) {
	t.mu.Lock()
	same := slices.EqualFunc(t.manifest, manifest, func(a, b Command) bool {
		return a.Name == b.Name && a.Description == b.Description && slices.Equal(a.Options, b.Options)
	}) && (t.manifest == nil) == (manifest == nil)
	t.manifest = manifest
	ws, ready := t.ws, t.handshook
	t.mu.Unlock()
	if same || ws == nil || !ready {
		return
	}
	for _, identity := range t.identities {
		if identity.Platform != "discord" {
			continue
		}
		if err := t.write(ws, t.hello(identity, manifest)); err != nil {
			t.log.Debug().Err(err).Msg("Could not announce the Discord command manifest to the connector")
		}
	}
}

// Close drains in-flight requests within budget, then closes the socket and stops every redial. Requests still waiting fail.
func (t *Transport) Close(budget time.Duration) error {
	t.mu.Lock()
	if t.closing {
		t.mu.Unlock()
		return nil
	}
	t.closing = true
	var waiting []chan struct{}
	for _, p := range t.pending {
		waiting = append(waiting, p.settled)
	}
	ws := t.ws
	t.mu.Unlock()
	// A trailing frame, typically the final edit of a reply, may still be waiting for its result: failing it at once loses a message
	// the connector was about to apply. The grace leaves room for the teardown steps inside the caller's budget.
	if grace := min(drainGrace, budget-3*teardownWait-500*time.Millisecond); grace > 0 && len(waiting) > 0 {
		deadline := time.NewTimer(grace)
	drain:
		for _, settled := range waiting {
			select {
			case <-settled:
			case <-deadline.C:
				break drain
			}
		}
		deadline.Stop()
	}
	t.cancel()
	if ws != nil {
		ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(teardownWait))
		ws.Close()
	}
	stopped := make(chan struct{})
	go func() {
		t.group.Wait()
		close(stopped)
	}()
	timer := time.NewTimer(3 * teardownWait)
	select {
	case <-stopped:
	case <-timer.C:
	}
	timer.Stop()
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, p := range t.pending {
		p.settle(unconfirmed("relay send failed: relay transport closed"))
		delete(t.pending, id)
	}
	if t.idle != nil {
		t.idle <- false
		t.idle = nil
	}
	if t.ready != nil {
		t.ready.settle(Descriptor{}, errClosed)
	}
	t.ws = nil
	return nil
}

// Descriptor returns the descriptor negotiated for platform on the live socket.
func (t *Transport) Descriptor(platform string) (Descriptor, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	descriptor, ok := t.descriptors[platform]
	return descriptor, ok
}

// Descriptors returns every descriptor negotiated on the live socket, in identity order.
func (t *Transport) Descriptors() []Descriptor {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []Descriptor
	for _, identity := range t.identities {
		if descriptor, ok := t.descriptors[identity.Platform]; ok {
			out = append(out, descriptor)
		}
	}
	for platform, descriptor := range t.descriptors {
		if !slices.ContainsFunc(t.identities, func(identity Identity) bool { return identity.Platform == platform }) {
			out = append(out, descriptor)
		}
	}
	return out
}

// Primary returns the first descriptor of the live socket.
func (t *Transport) Primary() (Descriptor, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.first == nil {
		return Descriptor{}, false
	}
	return *t.first, true
}

// Connected reports whether a socket is open and handshook.
func (t *Transport) Connected() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ws != nil && t.first != nil
}

// Revoked reports whether the connector revoked the link's credentials.
func (t *Transport) Revoked() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.revoked
}

// Identities returns the fronted identities in announcement order.
func (t *Transport) Identities() []Identity {
	return slices.Clone(t.identities)
}

// Fronts reports whether the link announced platform, the ownership signal for scheduled deliveries.
func (t *Transport) Fronts(platform string) bool {
	return platform != "" && slices.ContainsFunc(t.identities, func(identity Identity) bool { return identity.Platform == platform })
}

// Bot returns the bot ID announced for platform, or "" when the link does not front it.
func (t *Transport) Bot(platform string) string {
	if platform == "" {
		return ""
	}
	for _, identity := range t.identities {
		if identity.Platform == platform {
			return identity.Bot
		}
	}
	return ""
}

// token returns a random request ID.
func token() string {
	var raw [16]byte
	rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}
