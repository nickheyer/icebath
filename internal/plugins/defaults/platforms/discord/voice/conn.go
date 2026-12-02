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

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// How far the joining of a call got
type stage int

const (
	// The bot is in no call
	apart stage = iota
	// Discord was told the bot joins a channel
	asked
	// Discord said which session the bot has there
	gotState
	// Discord said which voice server takes the call
	gotServer
	// Both were said, so the voice gateway can be opened
	gotBoth
	// The voice gateway is open
	opened
	// The voice server said under which address it sees the bot
	found
	// The secret of the call arrived, so sound flows
	joined
)

var stages = [...]string{"apart", "asked", "got the session", "got the server", "got both", "opened", "found", "joined"}

// What the bot tells the voice gateway of itself
type identity struct {
	token, session, server, user string
}

// A join Discord did not answer in time
var ErrSlow = errors.New("Discord did not let the bot into the voice channel in time")

// Marks the context of what reads the voice gateway of a call, which waits for nothing it would have to answer itself
type readerKey struct{ conn *conn }

// Something a call does in the background, and what ends it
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

// Waits longer each time it is asked, up to some seventeen minutes, and from the start again once it was left alone for long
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

// The connection of one call: what Discord said of it, the voice gateway and the UDP socket, and the keys of its end to end encryption
type conn struct {
	call *Call
	mu   sync.Mutex
	// Told every frame of the voice gateway after it was taken, such as by what listens to the call
	watch func(context.Context, frame)
	// How long a join may take, and whether a call that fell is joined again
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
	// Version of the end to end encryption the call is on, the versions transitions that wait move it to, and whether it fell to none
	daveVersion int
	pending     map[int]int
	downgraded  bool
	recognized  map[string]bool

	stage   stage
	changed chan struct{}
	// The bot is leaving, so Discord saying it left is no surprise; and Discord said it left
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

// Moves the join on, waking whoever waits for a stage. Called with the connection held
func (c *conn) advance(to stage) {
	if to != c.stage {
		c.log().Debug().Str("to", stages[to]).Msg("The voice connection moved on")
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

// Waits until the join is at one of the stages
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

// Waits so long for sound to flow, and says whether it does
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

// Address of the voice gateway of the call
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

// The secret of the call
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

// Whether the bot's frames can be encrypted from end to end: the call is on a version of the protocol and its group stands
func (c *conn) encrypts() bool {
	c.mu.Lock()
	version, keys := c.daveVersion, c.e2ee
	c.mu.Unlock()
	return version != 0 && keys != nil && keys.Ready()
}

// Takes the people Discord says are in the call, whose keys the group may hold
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

// Lets go of someone who left the call
func (c *conn) forget(user string) {
	c.mu.Lock()
	delete(c.recognized, user)
	keys := c.e2ee
	c.mu.Unlock()
	if keys != nil {
		keys.Forget(user)
	}
}

// Opens the keys of the call for the version it is on, or starts them over, and tells the group of the bot's own; on no version the
// keys are let go and frames pass as they are for a while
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
				return fmt.Errorf("the call is encrypted from end to end, and its keys could not be opened: %w", err)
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

// Says a change of the keys could not be taken, and starts the group over
func (c *conn) recover(transition int) error {
	if ws := c.gateway(); ws != nil {
		if err := ws.send(map[string]any{"op": opInvalidCommit, "d": map[string]any{"transition_id": transition}}); err != nil {
			return err
		}
	}
	return c.restart()
}

// Carries out a transition that was readied: the call is on its version from now on
func (c *conn) execute(transition int) {
	c.mu.Lock()
	version, ok := c.pending[transition]
	if !ok {
		c.mu.Unlock()
		c.log().Warn().Int("transition", transition).Msg("Discord carried out a change of the call's keys that was never readied")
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

// Discord said where the bot is: this moves a join on, follows a move to another channel, and ends the call once the bot is in none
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
			c.log().Debug().Msg("The bot was taken out of the voice channel")
			c.disconnect(ctx, true, true, false)
		}
		return
	}
	c.mu.Lock()
	c.session = session
	// The bot is in a channel, so whatever said it left before holds no more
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
		// The bot was moved while it joined, so the join starts over in the channel it was moved to
		c.call.moved(channel)
		c.soften(gotState)
		deaf, mute := c.flags()
		c.connect(ctx, c.reconnects(), c.patience(), deaf, mute, false)
	}
}

// Discord said which voice server takes the call: this moves a join on, and has a call that stands move to the server
func (c *conn) serverUpdate(ctx context.Context, token, server, endpoint string) {
	c.mu.Lock()
	oldToken, oldServer, oldEndpoint := c.token, c.server, c.endpoint
	c.token, c.server = token, server
	if token == "" || endpoint == "" {
		c.mu.Unlock()
		c.log().Warn().Msg("Discord has no voice server for the call yet, which is waited for")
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

// Whether the bot hears nothing and says nothing in the call, as it joined
func (c *conn) flags() (deaf, mute bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deaf, c.mute
}

// Starts joining, in place of a join or a reading under way, and waits for it when asked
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

// One join: given up softly when it is cancelled, and the call left when it took too long or failed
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
		c.log().Warn().Err(err).Msg("The voice channel could not be joined")
		c.disconnect(context.Background(), true, true, false)
	}
	return err
}

// The handshake within its time, then the reading of the voice gateway for as long as the call stands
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

// Up to five handshakes: a voice gateway that closes is tried again after a wait that grows, where calls are joined again
func (c *conn) shake(ctx context.Context, reconnect, deaf, mute bool) error {
	for try := range 5 {
		// The join counts as asked for before Discord is told, as its answer may come before the telling returns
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
		c.log().Warn().Err(err).Dur("in", wait).Msg("The voice gateway closed while the bot joined, which is tried again")
		c.disconnect(context.Background(), true, false, false)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return ErrSlow
}

// Opens the voice gateway, from the last frame the one before it saw. A session that is taken up again stays where the join got to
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

// Takes the session up again on a new socket after the voice server fell and came back: the call keeps its secret and its socket for
// sound, and the server sends what the bot missed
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

// Reads the voice gateway until the voice server said where it sees the bot and the secret of the call arrived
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

// One read of the voice gateway that ends with the context too, the socket closed under a read that would wait past it
func (c *conn) pollWithin(ctx context.Context, ws *socket) error {
	// The socket closes as the context ends only while the read waits on it: a handshake ends its context right after its last read,
	// and the socket it shook hands on is read on for as long as the call stands
	stop := context.AfterFunc(ctx, func() { ws.conn.Close() })
	err := ws.poll(ctx)
	stop()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Lets go of the UDP socket for the one the next handshake opens. Called with the connection held
func (c *conn) renew() {
	if c.socket != nil {
		c.socket.Close()
		c.socket = nil
	}
	c.reader.use(nil)
	c.reader.resume(false)
}

// Opens the UDP socket to the voice server the session began with
func (c *conn) open() error {
	c.mu.Lock()
	ip, port := c.serverIP, c.serverPort
	c.mu.Unlock()
	// Dialed as every connection of icebath is, over IPv4 as Discord's voice servers speak it
	dialed, err := httpx.Dial(context.Background(), "udp4", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	socket, ok := dialed.(*net.UDPConn)
	if !ok {
		dialed.Close()
		return fmt.Errorf("The voice server %s:%d did not give a UDP socket.", ip, port)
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

// Sends one packet to the voice server
func (c *conn) write(packet []byte) error {
	c.mu.Lock()
	socket := c.socket
	c.mu.Unlock()
	if socket == nil {
		return errors.New("the call has no socket to the voice server now")
	}
	_, err := socket.Write(packet)
	return err
}

// Leaves the call: the voice gateway and the socket close, and with cleanup the call is over for good. Waits for Discord to say the
// bot left when asked, unless what asks is what reads the voice gateway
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
			c.log().Debug().Msg("Discord never said the bot left the voice channel")
		case <-ctx.Done():
		}
		timer.Stop()
	}
	if cleanup {
		c.call.cleanup()
	}
}

// Closes the voice gateway and the socket while the bot stays in the channel, ready for another handshake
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

// Tells Discord the bot leaves voice in the server, which Discord then says back. That answer is expected before Discord is told, as
// it may come before the telling returns
func (c *conn) leave() {
	c.mu.Lock()
	c.advance(apart)
	c.leaving = true
	if c.gone {
		c.left, c.gone = make(chan struct{}), false
	}
	c.mu.Unlock()
	if err := c.call.main.Voice(c.call.server, "", false, false); err != nil {
		c.log().Debug().Err(err).Msg("Discord could not be told the bot leaves the voice channel")
		c.mu.Lock()
		c.leaving = false
		c.mu.Unlock()
	}
}

// Moves to another channel of the server, the join back where it was when the move takes too long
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
	// The move counts as asked for before Discord is told, as its answer may come before the telling returns
	c.set(asked)
	if err := c.call.main.Voice(c.call.server, channel, mute, deaf); err != nil {
		c.log().Warn().Err(err).Msg("Discord could not be told the bot moves to another voice channel")
		back()
		return
	}
	bounded, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := c.waitFor(bounded, joined); err != nil {
		c.log().Warn().Str("channel", channel).Msg("The bot could not move to another voice channel in time")
		back()
	}
}

// Reads the voice gateway for as long as the call stands. A gateway that closes is taken up again, joined again or left, by the code it
// closed with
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
			c.log().Warn().Err(err).Msg("The voice gateway could not be read, so the call is left")
			c.disconnect(ctx, true, true, false)
			return
		}
		if isShut {
			switch shut.code {
			case 1000:
				// Closed in the usual way: by the bot as it left, which has nothing more to do here, or by Discord, which ends the call
				if c.at() != apart {
					c.disconnect(ctx, true, true, false)
				}
				return
			case 4014, 4022:
				// The bot was taken out of the channel, or the call moves to another voice server
				c.mu.Lock()
				gone := c.gone
				c.mu.Unlock()
				if gone {
					c.disconnect(ctx, true, true, false)
					return
				}
				again, err := c.rejoin(ctx)
				if err != nil {
					c.log().Warn().Err(err).Msg("The call could not move to another voice server, so it is left")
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
				c.log().Warn().Msg("Discord says the bot joins voice channels too often, so the call is left")
				if c.at() != apart {
					c.disconnect(ctx, true, true, false)
				}
				return
			case 4015:
				// The voice server fell and came back, so the session is taken up where it was, and joined anew when that fails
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
		// The call is joined again, after a wait that grows for as long as Discord does not answer in time
		for {
			pause := wait.delay()
			c.log().Warn().Dur("in", pause.Round(time.Millisecond)).Err(err).Msg("The voice gateway fell, and the call is joined again")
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
				c.log().Warn().Err(err).Msg("The call could not be joined again, so it is left")
				c.disconnect(ctx, true, true, false)
				return
			}
		}
	}
}

// Waits for the voice server the call moves to and shakes hands with it, the gateway of the one before closed either way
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
