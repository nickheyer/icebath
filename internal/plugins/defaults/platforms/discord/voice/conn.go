package voice

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// stage tracks the progress of joining a voice call.
type stage int

const (
	apart stage = iota
	asked
	gotState
	gotServer
	gotBoth
	opened
	found
	joined
)

var stages = [...]string{"apart", "asked", "got session", "got server", "got both", "opened", "found", "joined"}

// identity holds the credentials sent in the voice gateway Identify/Resume payload.
type identity struct {
	token, session, server, user string
}

// ErrSlow indicates the voice channel join timed out waiting for Discord.
var ErrSlow = errors.New("timed out waiting to join Discord voice channel")

// readerKey marks contexts running inside conn.read so disconnect does not wait on itself.
type readerKey struct{ conn *conn }

// task represents a cancellable background goroutine.
type task struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func spawn(ctx context.Context, work func(context.Context)) *task {
	ctx, cancel := context.WithCancel(ctx)
	t := &task{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(t.done)
		work(ctx)
	}()
	return t
}

// backoff computes jittered exponential backoff delays, resetting after an idle period.
type backoff struct {
	tries int
	last  time.Time
}

func (b *backoff) delay() time.Duration {
	now := time.Now()
	if now.Sub(b.last) > (1<<11)*time.Second {
		b.tries = 0
	}
	b.last = now
	b.tries = min(b.tries+1, 10)
	return time.Duration(rand.Float64() * math.Pow(2, float64(b.tries)) * float64(time.Second))
}

// conn manages the voice gateway WebSocket, UDP transport, handshake state machine, and E2EE transitions.
type conn struct {
	call *Call
	mu   sync.Mutex
	// Optional callback invoked for each incoming voice gateway JSON frame.
	watch func(context.Context, frame)
	// Join/move timeout and reconnect behavior.
	timeout   time.Duration
	reconnect bool
	deaf      bool
	mute      bool

	token, session, endpoint, serverIP string
	server                             string
	ip                                 string
	port, serverPort                   int
	secret                             []byte
	ssrc                               uint32
	mode                               string
	socket                             *net.UDPConn
	ws                                 *socket

	e2ee Session
	// Active DAVE protocol version, pending transitions (transitionID -> version), downgrade state, and connected user IDs.
	daveVersion int
	pending     map[int]int
	downgraded  bool
	recognized  map[string]bool

	stage   stage
	changed chan struct{}
	// Tracks intentional leave requests and confirmed disconnects from Discord.
	leaving bool
	left    chan struct{}
	gone    bool
	live    chan struct{}

	reading    *task
	connecting *task
	reader     *reader
}

func newConn(call *Call) *conn {
	return &conn{call: call, timeout: 30 * time.Second, reconnect: true, pending: map[int]int{}, recognized: map[string]bool{},
		changed: make(chan struct{}), left: make(chan struct{}), live: make(chan struct{}), reader: newReader(call.log)}
}

func (c *conn) log() *zerolog.Logger { return c.call.log }

// advance transitions the connection to stage to and notifies waiters (caller holds c.mu).
func (c *conn) advance(to stage) {
	if to != c.stage {
		c.log().Debug().Str("to", stages[to]).Msg("Voice connection stage changed")
	}
	c.stage = to
	close(c.changed)
	c.changed = make(chan struct{})
	select {
	case <-c.live:
		if to != joined {
			c.live = make(chan struct{})
		}
	default:
		if to == joined {
			close(c.live)
		}
	}
}

func (c *conn) set(to stage) {
	c.mu.Lock()
	c.advance(to)
	c.mu.Unlock()
}

func (c *conn) at() stage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stage
}

func (c *conn) connected() bool { return c.at() == joined }

// waitFor blocks until the connection reaches one of stages or ctx is cancelled.
func (c *conn) waitFor(ctx context.Context, stages ...stage) error {
	for {
		c.mu.Lock()
		for _, s := range stages {
			if c.stage == s {
				c.mu.Unlock()
				return nil
			}
		}
		changed := c.changed
		c.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// wait blocks up to timeout until the call reaches joined and reports whether it is connected.
func (c *conn) wait(timeout time.Duration) bool {
	c.mu.Lock()
	live := c.live
	c.mu.Unlock()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-live:
	case <-timer.C:
	}
	return c.connected()
}

// address returns the WebSocket URL for the voice gateway.
func (c *conn) address() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return "wss://" + c.endpoint + "/?v=8"
}

func (c *conn) identity() identity {
	c.mu.Lock()
	defer c.mu.Unlock()
	return identity{token: c.token, session: c.session, server: c.server, user: c.call.self}
}

func (c *conn) source() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ssrc
}

func (c *conn) setMode(mode string) {
	c.mu.Lock()
	c.mode = mode
	c.mu.Unlock()
}

func (c *conn) setSecret(key []byte) {
	c.mu.Lock()
	c.secret = key
	c.mu.Unlock()
}

// held returns the current transport secret key.
func (c *conn) held() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.secret
}

func (c *conn) setServer(ssrc uint32, port int, ip string) {
	c.mu.Lock()
	c.ssrc, c.serverPort, c.serverIP = ssrc, port, ip
	c.mu.Unlock()
}

func (c *conn) setOwn(ip string, port int) {
	c.mu.Lock()
	c.ip, c.port = ip, port
	c.mu.Unlock()
}

func (c *conn) watcher() func(context.Context, frame) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.watch
}

func (c *conn) gateway() *socket {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ws
}

func (c *conn) keys() Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.e2ee
}

func (c *conn) setVersion(version int) {
	c.mu.Lock()
	c.daveVersion = version
	c.mu.Unlock()
}

func (c *conn) version() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.daveVersion
}

func (c *conn) pend(transition, version int) {
	c.mu.Lock()
	c.pending[transition] = version
	c.mu.Unlock()
}

// encrypts reports whether E2EE is active and its session keys are ready.
func (c *conn) encrypts() bool {
	c.mu.Lock()
	version, keys := c.daveVersion, c.e2ee
	c.mu.Unlock()
	return version != 0 && keys != nil && keys.Ready()
}

// recognize registers user IDs as participants in the E2EE group.
func (c *conn) recognize(users []string) {
	c.mu.Lock()
	for _, user := range users {
		c.recognized[user] = true
	}
	keys := c.e2ee
	c.mu.Unlock()
	if keys != nil {
		keys.Recognize(users)
	}
}

// forget removes a disconnected user from the E2EE group.
func (c *conn) forget(user string) {
	c.mu.Lock()
	delete(c.recognized, user)
	keys := c.e2ee
	c.mu.Unlock()
	if keys != nil {
		keys.Forget(user)
	}
}

// restart initializes or resets the E2EE session for the active DAVE protocol version and sends the bot's key package.
// When version is 0, E2EE is reset and unencrypted passthrough is enabled temporarily.
func (c *conn) restart() error {
	c.mu.Lock()
	version, keys, ws := c.daveVersion, c.e2ee, c.ws
	c.mu.Unlock()
	if version > 0 {
		channel := c.call.Channel()
		if keys != nil {
			keys.Restart(version, c.call.self, channel)
		} else {
			opened, err := c.call.e2ee.Open(version, c.call.self, channel)
			if err != nil {
				return fmt.Errorf("failed to open end-to-end encryption session: %w", err)
			}
			keys = opened
			c.mu.Lock()
			c.e2ee = keys
			var users []string
			for user := range c.recognized {
				users = append(users, user)
			}
			c.mu.Unlock()
			keys.Recognize(users)
		}
		if ws != nil {
			return ws.sendBytes(opKeyPackage, keys.KeyPackage())
		}
		return nil
	}
	if keys != nil {
		keys.Reset()
		keys.Passthrough(true, 10)
	}
	return nil
}

// recover reports an invalid E2EE commit to the voice gateway and restarts the key session.
func (c *conn) recover(transition int) error {
	if ws := c.gateway(); ws != nil {
		if err := ws.send(map[string]any{"op": opInvalidCommit, "d": map[string]any{"transition_id": transition}}); err != nil {
			return err
		}
	}
	return c.restart()
}

// execute applies a previously prepared E2EE protocol transition.
func (c *conn) execute(transition int) {
	c.mu.Lock()
	version, ok := c.pending[transition]
	if !ok {
		c.mu.Unlock()
		c.log().Warn().Int("transition", transition).Msg("Discord executed an unprepared E2EE key transition")
		return
	}
	delete(c.pending, transition)
	old := c.daveVersion
	c.daveVersion = version
	keys := c.e2ee
	upgraded := false
	if old != version && version == 0 {
		c.downgraded = true
	} else if transition > 0 && c.downgraded {
		c.downgraded, upgraded = false, true
	}
	c.mu.Unlock()
	if keys != nil {
		keys.Execute(transition)
		if upgraded {
			keys.Passthrough(true, 10)
		}
	}
}

// stateUpdate handles VOICE_STATE_UPDATE events for the bot, tracking channel moves and disconnects.
func (c *conn) stateUpdate(ctx context.Context, channel, session string) {
	if channel == "" {
		c.mu.Lock()
		if !c.gone {
			c.gone = true
			close(c.left)
		}
		leaving := c.leaving
		c.leaving = false
		c.mu.Unlock()
		if !leaving {
			c.log().Debug().Msg("Bot was disconnected from voice channel")
			c.disconnect(ctx, true, true, false)
		}
		return
	}
	c.mu.Lock()
	c.session = session
	// Reset disconnect state now that the bot is in a channel.
	if c.gone {
		c.left, c.gone = make(chan struct{}), false
	}
	at := c.stage
	switch at {
	case asked:
		c.advance(gotState)
		c.mu.Unlock()
		c.call.moved(channel)
		return
	case gotServer:
		c.advance(gotBoth)
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	switch {
	case at == joined:
		c.call.moved(channel)
	case at == apart:
	case channel != c.call.Channel():
		// Restart the join in the new channel if moved while connecting.
		c.call.moved(channel)
		c.soften(gotState)
		deaf, mute := c.flags()
		c.connect(ctx, c.reconnects(), c.patience(), deaf, mute, false)
	}
}

// serverUpdate handles VOICE_SERVER_UPDATE events, advancing the handshake or migrating to a new voice server.
func (c *conn) serverUpdate(ctx context.Context, token, server, endpoint string) {
	c.mu.Lock()
	oldToken, oldServer, oldEndpoint := c.token, c.server, c.endpoint
	c.token, c.server = token, server
	if token == "" || endpoint == "" {
		c.mu.Unlock()
		c.log().Warn().Msg("Discord sent empty voice server info, waiting for valid endpoint")
		return
	}
	c.endpoint = strings.TrimPrefix(endpoint, "wss://")
	at := c.stage
	switch at {
	case asked, gotState:
		c.serverIP = ""
		c.renew()
		if at == asked {
			c.advance(gotServer)
		} else {
			c.advance(gotBoth)
		}
		c.mu.Unlock()
		return
	case joined:
		ws := c.ws
		c.mu.Unlock()
		if ws != nil {
			ws.close(4014)
		}
		c.set(gotServer)
		return
	case apart:
		c.mu.Unlock()
		return
	}
	same := oldToken == c.token && oldServer == c.server && oldEndpoint == c.endpoint
	c.mu.Unlock()
	if same {
		return
	}
	c.soften(gotServer)
	deaf, mute := c.flags()
	c.connect(ctx, c.reconnects(), c.patience(), deaf, mute, false)
	c.mu.Lock()
	c.renew()
	c.mu.Unlock()
}

func (c *conn) reconnects() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reconnect
}

func (c *conn) patience() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.timeout
}

// flags returns the deaf and mute settings for the connection.
func (c *conn) flags() (deaf, mute bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deaf, c.mute
}

// connect cancels any in-flight join or read loop and starts a new connection attempt.
func (c *conn) connect(ctx context.Context, reconnect bool, timeout time.Duration, deaf, mute, wait bool) error {
	c.mu.Lock()
	connecting, reading := c.connecting, c.reading
	c.connecting, c.reading = nil, nil
	c.timeout, c.reconnect, c.deaf, c.mute = timeout, reconnect, deaf, mute
	c.mu.Unlock()
	if connecting != nil {
		connecting.cancel()
	}
	if reading != nil {
		reading.cancel()
	}
	result := make(chan error, 1)
	work := spawn(c.call.ctx, func(ctx context.Context) { result <- c.attempt(ctx, reconnect, timeout, deaf, mute) })
	c.mu.Lock()
	c.connecting = work
	c.mu.Unlock()
	if !wait {
		return nil
	}
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		work.cancel()
		return ctx.Err()
	}
}

// attempt runs a single connection attempt, disconnecting on fatal errors or timeout.
func (c *conn) attempt(ctx context.Context, reconnect bool, timeout time.Duration, deaf, mute bool) error {
	err := c.once(ctx, reconnect, timeout, deaf, mute)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		c.soften(gotBoth)
	case errors.Is(err, context.DeadlineExceeded):
		c.disconnect(context.Background(), true, true, false)
		err = ErrSlow
	default:
		c.log().Warn().Err(err).Msg("Failed to join voice channel")
		c.disconnect(context.Background(), true, true, false)
	}
	return err
}

// once performs the handshake within timeout and starts the background gateway reader.
func (c *conn) once(ctx context.Context, reconnect bool, timeout time.Duration, deaf, mute bool) error {
	bounded, cancel := context.WithTimeout(ctx, timeout)
	err := c.shake(bounded, reconnect, deaf, mute)
	cancel()
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return context.DeadlineExceeded
		}
		return err
	}
	c.mu.Lock()
	if c.reading == nil {
		c.reading = spawn(c.call.ctx, func(ctx context.Context) { c.read(context.WithValue(ctx, readerKey{c}, true), reconnect) })
	}
	c.mu.Unlock()
	return nil
}

// shake retries the voice handshake up to 5 times if the gateway closes mid-handshake.
func (c *conn) shake(ctx context.Context, reconnect, deaf, mute bool) error {
	for try := range 5 {
		// Transition to asked before calling Voice() because Discord may emit state/server events synchronously.
		c.mu.Lock()
		if c.stage == apart {
			c.advance(asked)
		}
		c.mu.Unlock()
		if err := c.call.main.Voice(c.call.server, c.call.Channel(), mute, deaf); err != nil {
			return err
		}
		if err := c.waitFor(ctx, gotBoth); err != nil {
			return err
		}
		err := c.dial(ctx, false)
		if err == nil {
			err = c.handshake(ctx)
		}
		if err == nil {
			return nil
		}
		if _, shut := errors.AsType[*closed](err); !shut {
			return err
		}
		if !reconnect {
			c.disconnect(context.Background(), true, true, false)
			return err
		}
		wait := time.Duration(1+try*2) * time.Second
		c.log().Warn().Err(err).Dur("in", wait).Msg("Voice gateway closed during join; retrying")
		c.disconnect(context.Background(), true, false, false)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return ErrSlow
}

// dial opens or resumes the voice gateway WebSocket connection.
func (c *conn) dial(ctx context.Context, resume bool) error {
	seen := -1
	if before := c.gateway(); before != nil {
		seen = before.last()
	}
	ws, err := dial(ctx, c, resume, seen)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.ws = ws
	if !resume {
		c.advance(opened)
	}
	c.mu.Unlock()
	return nil
}

// resume resumes an existing voice gateway session on a new WebSocket connection.
func (c *conn) resume(ctx context.Context) error {
	bounded, cancel := context.WithTimeout(ctx, c.patience())
	defer cancel()
	if err := c.dial(bounded, true); err != nil {
		return err
	}
	ws := c.gateway()
	for !ws.again() {
		if err := c.pollWithin(bounded, ws); err != nil {
			return err
		}
	}
	return nil
}

// handshake waits for IP discovery and the transport secret key from the voice gateway.
func (c *conn) handshake(ctx context.Context) error {
	ws := c.gateway()
	for {
		c.mu.Lock()
		ip := c.ip
		c.mu.Unlock()
		if ip != "" {
			break
		}
		if err := c.pollWithin(ctx, ws); err != nil {
			return err
		}
	}
	c.set(found)
	for ws.key() == nil {
		if err := c.pollWithin(ctx, ws); err != nil {
			return err
		}
	}
	c.set(joined)
	return nil
}

// pollWithin polls ws once, closing the WebSocket if ctx is cancelled during the read.
func (c *conn) pollWithin(ctx context.Context, ws *socket) error {
	// Cancel closing only affects blocked reads. Once handshake returns, ws stays open for the lifetime of the call.
	stop := context.AfterFunc(ctx, func() { ws.conn.Close() })
	err := ws.poll(ctx)
	stop()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// renew closes the current UDP socket before a new handshake (caller holds c.mu).
func (c *conn) renew() {
	if c.socket != nil {
		c.socket.Close()
		c.socket = nil
	}
	c.reader.use(nil)
	c.reader.resume(false)
}

// open dials the UDP socket to the voice server.
func (c *conn) open() error {
	c.mu.Lock()
	ip, port := c.serverIP, c.serverPort
	c.mu.Unlock()
	// Discord voice servers require IPv4 UDP.
	dialed, err := httpx.Dial(context.Background(), "udp4", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	socket, ok := dialed.(*net.UDPConn)
	if !ok {
		dialed.Close()
		return fmt.Errorf("voice server %s:%d did not return a UDP socket", ip, port)
	}
	c.mu.Lock()
	if c.socket != nil {
		c.socket.Close()
	}
	c.socket = socket
	c.mu.Unlock()
	c.reader.use(socket)
	c.reader.resume(false)
	return nil
}

// write sends a packet over the active UDP socket.
func (c *conn) write(packet []byte) error {
	c.mu.Lock()
	socket := c.socket
	c.mu.Unlock()
	if socket == nil {
		return errors.New("voice call has no active UDP socket")
	}
	_, err := socket.Write(packet)
	return err
}

// disconnect closes the voice gateway and UDP socket, optionally waiting for Discord's leave confirmation and cleaning up the call.
func (c *conn) disconnect(ctx context.Context, force, cleanup, wait bool) {
	if !force && !c.connected() {
		return
	}
	c.leave()
	if ws := c.gateway(); ws != nil {
		ws.close(1000)
	}
	c.set(apart)
	c.reader.pause()
	if cleanup {
		c.reader.stop()
		c.call.Stop()
	}
	c.mu.Lock()
	select {
	case <-c.live:
	default:
		close(c.live)
	}
	c.live = make(chan struct{})
	if c.socket != nil {
		c.socket.Close()
		c.socket = nil
	}
	c.ip, c.port = "", 0
	left, timeout := c.left, c.timeout
	c.mu.Unlock()
	if wait && ctx.Value(readerKey{c}) == nil {
		timer := time.NewTimer(timeout)
		select {
		case <-left:
		case <-timer.C:
			c.log().Debug().Msg("Timed out waiting for Discord voice leave confirmation")
		case <-ctx.Done():
		}
		timer.Stop()
	}
	if cleanup {
		c.call.cleanup()
	}
}

// soften closes the voice gateway and UDP socket while keeping the bot in the channel for a re-handshake.
func (c *conn) soften(with stage) {
	c.mu.Lock()
	reading, ws := c.reading, c.ws
	c.reading = nil
	c.mu.Unlock()
	if reading != nil {
		reading.cancel()
	}
	if ws != nil {
		ws.close(1000)
	}
	c.mu.Lock()
	c.advance(with)
	if c.socket != nil {
		c.socket.Close()
		c.socket = nil
	}
	c.ip, c.port = "", 0
	c.mu.Unlock()
	c.reader.pause()
}

// leave sends a voice-state leave update to Discord, priming leaving before the call so synchronous events are handled cleanly.
func (c *conn) leave() {
	c.mu.Lock()
	c.advance(apart)
	c.leaving = true
	if c.gone {
		c.left, c.gone = make(chan struct{}), false
	}
	c.mu.Unlock()
	if err := c.call.main.Voice(c.call.server, "", false, false); err != nil {
		c.log().Debug().Err(err).Msg("Failed to send voice channel leave to Discord")
		c.mu.Lock()
		c.leaving = false
		c.mu.Unlock()
	}
}

// move switches to another voice channel in the guild, restoring the previous stage if the move times out.
func (c *conn) move(ctx context.Context, channel string, timeout time.Duration) {
	if channel == "" {
		c.disconnect(ctx, true, true, true)
		return
	}
	if channel == c.call.Channel() {
		return
	}
	before := c.at()
	deaf, mute := c.flags()
	back := func() {
		c.mu.Lock()
		if c.stage == asked {
			c.advance(before)
		}
		c.mu.Unlock()
	}
	// Set stage to asked before calling Voice() because Discord may emit events before it returns.
	c.set(asked)
	if err := c.call.main.Voice(c.call.server, channel, mute, deaf); err != nil {
		c.log().Warn().Err(err).Msg("Failed to send voice channel move to Discord")
		back()
		return
	}
	bounded, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := c.waitFor(bounded, joined); err != nil {
		c.log().Warn().Str("channel", channel).Msg("Timed out moving to voice channel")
		back()
	}
}

// read loops on the voice gateway, handling server migrations, session resumes, and reconnects until the call ends.
func (c *conn) read(ctx context.Context, reconnect bool) {
	wait := &backoff{last: time.Now()}
	for {
		ws := c.gateway()
		err := ws.poll(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			continue
		}
		shut, isShut := errors.AsType[*closed](err)
		if !isShut && !errors.Is(err, errQuiet) {
			c.log().Warn().Err(err).Msg("Voice gateway read error, leaving call")
			c.disconnect(ctx, true, true, false)
			return
		}
		if isShut {
			switch shut.code {
			case 1000:
				// Normal close: either initiated by the bot on leave or closed by Discord to end the call.
				if c.at() != apart {
					c.disconnect(ctx, true, true, false)
				}
				return
			case 4014, 4022:
				// Bot was kicked/disconnected or moved to another voice server.
				c.mu.Lock()
				gone := c.gone
				c.mu.Unlock()
				if gone {
					c.disconnect(ctx, true, true, false)
					return
				}
				again, err := c.rejoin(ctx)
				if err != nil {
					c.log().Warn().Err(err).Msg("Failed to migrate to new voice server, leaving call")
					c.disconnect(ctx, true, true, false)
					return
				}
				if !again {
					if c.at() != apart {
						c.disconnect(ctx, true, true, false)
					}
					return
				}
				continue
			case 4021:
				c.log().Warn().Msg("Discord voice connection rate-limited, leaving call")
				if c.at() != apart {
					c.disconnect(ctx, true, true, false)
				}
				return
			case 4015:
				// Voice server restarted, so try resuming the session and fall back to full reconnect on failure.
				if c.resume(ctx) == nil {
					continue
				}
				if ctx.Err() != nil {
					return
				}
			}
		}
		if !reconnect {
			c.disconnect(ctx, true, true, false)
			return
		}
		// Reconnect with exponential backoff until the handshake succeeds or a non-timeout error occurs.
		for {
			pause := wait.delay()
			c.log().Warn().Dur("in", pause.Round(time.Millisecond)).Err(err).Msg("Voice gateway disconnected; reconnecting")
			select {
			case <-time.After(pause):
			case <-ctx.Done():
				return
			}
			c.disconnect(ctx, true, false, false)
			deaf, mute := c.flags()
			if err = c.once(ctx, reconnect, c.patience(), deaf, mute); err == nil {
				break
			}
			if ctx.Err() != nil {
				return
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				c.log().Warn().Err(err).Msg("Failed to reconnect voice call; leaving")
				c.disconnect(ctx, true, true, false)
				return
			}
		}
	}
}

// rejoin waits for a voice server migration and completes the handshake with the new gateway, closing the old one.
func (c *conn) rejoin(ctx context.Context) (bool, error) {
	bounded, cancel := context.WithTimeout(ctx, c.patience())
	err := c.waitFor(bounded, gotServer, gotBoth, apart)
	cancel()
	if err != nil || c.at() == apart {
		return false, nil
	}
	before := c.gateway()
	defer func() {
		if before != nil {
			before.close(1000)
		}
	}()
	err = c.dial(ctx, false)
	if err == nil {
		err = c.handshake(ctx)
	}
	if _, shut := errors.AsType[*closed](err); err == nil || shut || errors.Is(err, errQuiet) || ctx.Err() != nil {
		return err == nil, nil
	}
	return false, err
}
