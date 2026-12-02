package voice

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// What the frames of Discord's voice gateway, version 8, say, those of the end to end encryption among them
const (
	opIdentify           = 0
	opSelectProtocol     = 1
	opReady              = 2
	opHeartbeat          = 3
	opSessionDescription = 4
	opSpeaking           = 5
	opHeartbeatAck       = 6
	opResume             = 7
	opHello              = 8
	opResumed            = 9
	opClientsConnect     = 11
	opClientDisconnect   = 13
	opPrepareTransition  = 21
	opExecuteTransition  = 22
	opTransitionReady    = 23
	opPrepareEpoch       = 24
	opExternalSender     = 25
	opKeyPackage         = 26
	opProposals          = 27
	opCommitWelcome      = 28
	opAnnounceCommit     = 29
	opWelcome            = 30
	opInvalidCommit      = 31
)

// Whether the bot says it speaks
const (
	silent   = 0
	speaking = 1
)

// How long a read of the voice gateway waits for a frame, and how long Discord may leave a heartbeat unanswered
const (
	readWait      = 30 * time.Second
	heartbeatWait = 60 * time.Second
)

// One frame of the voice gateway that is JSON
type frame struct {
	Op  int            `json:"op"`
	D   map[string]any `json:"d"`
	Seq *int           `json:"seq,omitempty"`
}

// The voice gateway closed, by either side, with a code
type closed struct{ code int }

func (e *closed) Error() string {
	return fmt.Sprintf("Discord's voice gateway closed with code %d", e.code)
}

// A read of the voice gateway that saw no frame in time
var errQuiet = errors.New("Discord's voice gateway sent nothing for half a minute")

// The websocket of one session with the voice gateway
type socket struct {
	conn    *websocket.Conn
	state   *conn
	writing sync.Mutex
	mu      sync.Mutex
	beat    *beat
	code    int
	secret  []byte
	seen    int
	// The server took the session up again where the socket before this one left it
	resumed bool
}

// A dialer of voice gateways with the proxy and the authorities of the bot's own gateway
func dialer(base *websocket.Dialer) *websocket.Dialer {
	d := &websocket.Dialer{HandshakeTimeout: 45 * time.Second, EnableCompression: true, NetDialContext: httpx.Dial}
	if base != nil {
		d.Proxy, d.TLSClientConfig = base.Proxy, base.TLSClientConfig
		if base.NetDialContext != nil {
			d.NetDialContext = base.NetDialContext
		}
		if base.HandshakeTimeout > 0 {
			d.HandshakeTimeout = base.HandshakeTimeout
		}
	}
	return d
}

// Opens the voice gateway of the call and says who the bot is, or takes the session up again from the last frame it saw
func dial(ctx context.Context, state *conn, resume bool, seen int) (*socket, error) {
	opened, _, err := dialer(state.call.dialer).DialContext(ctx, state.address(), nil)
	if err != nil {
		return nil, err
	}
	ws := &socket{conn: opened, state: state, seen: seen}
	if resume {
		err = ws.resume()
	} else {
		err = ws.identify()
	}
	if err != nil {
		opened.Close()
		return nil, err
	}
	return ws, nil
}

func (ws *socket) send(data any) error {
	ws.writing.Lock()
	defer ws.writing.Unlock()
	return ws.conn.WriteJSON(data)
}

// Sends a frame of bytes: what it says, then what it carries
func (ws *socket) sendBytes(op int, data []byte) error {
	ws.writing.Lock()
	defer ws.writing.Unlock()
	return ws.conn.WriteMessage(websocket.BinaryMessage, append([]byte{byte(op)}, data...))
}

// Number of the last frame the server sent
func (ws *socket) last() int {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.seen
}

// The secret of the call as this session was told it, nil until then
func (ws *socket) key() []byte {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.secret
}

// Whether the server took the session up again on this socket
func (ws *socket) again() bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.resumed
}

func (ws *socket) resume() error {
	id := ws.state.identity()
	return ws.send(map[string]any{"op": opResume, "d": map[string]any{"token": id.token, "server_id": id.server, "session_id": id.session,
		"seq_ack": ws.last()}})
}

func (ws *socket) identify() error {
	id := ws.state.identity()
	return ws.send(map[string]any{"op": opIdentify, "d": map[string]any{"server_id": id.server, "user_id": id.user, "session_id": id.session,
		"token": id.token, "max_dave_protocol_version": ws.state.call.e2ee.Version()}})
}

func (ws *socket) protocol(ip string, port int, mode string) error {
	return ws.send(map[string]any{"op": opSelectProtocol, "d": map[string]any{"protocol": "udp",
		"data": map[string]any{"address": ip, "port": port, "mode": mode}}})
}

// Says whether the bot speaks
func (ws *socket) speak(state int) error {
	return ws.send(map[string]any{"op": opSpeaking, "d": map[string]any{"speaking": state, "delay": 0, "ssrc": ws.state.source()}})
}

func (ws *socket) ready(transition int) error {
	return ws.send(map[string]any{"op": opTransitionReady, "d": map[string]any{"transition_id": transition}})
}

// The whole number a field of a frame holds, written as a number or as text
func number(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(x, 10, 64)
		return n, err == nil
	case int:
		return int64(x), true
	case int64:
		return x, true
	}
	return 0, false
}

// The id a field of a frame holds, as text
func snowflake(v any) (string, bool) {
	if text, ok := v.(string); ok && text != "" {
		return text, true
	}
	if n, ok := number(v); ok {
		return strconv.FormatInt(n, 10), true
	}
	return "", false
}

// Takes one JSON frame, then hands it to whoever watches the frames of the call
func (ws *socket) took(ctx context.Context, f frame) error {
	state, data := ws.state, f.D
	if f.Seq != nil {
		ws.mu.Lock()
		ws.seen = *f.Seq
		ws.mu.Unlock()
	}
	field := func(key string) (int, error) {
		n, ok := number(data[key])
		if !ok {
			return 0, fmt.Errorf("a frame of Discord's voice gateway has no %s", key)
		}
		return int(n), nil
	}
	switch {
	case f.Op == opReady:
		if err := ws.began(ctx, data); err != nil {
			return err
		}
	case f.Op == opHeartbeatAck:
		ws.mu.Lock()
		beat := ws.beat
		ws.mu.Unlock()
		if beat != nil {
			beat.answered()
		}
	case f.Op == opResumed:
		// A session taken up again goes on under the secret it had
		ws.mu.Lock()
		ws.secret, ws.resumed = state.held(), true
		ws.mu.Unlock()
	case f.Op == opSessionDescription:
		mode, _ := data["mode"].(string)
		state.setMode(mode)
		if err := ws.keyed(data); err != nil {
			return err
		}
		version, err := field("dave_protocol_version")
		if err != nil {
			return err
		}
		state.setVersion(version)
		if version > 0 {
			if err := state.restart(); err != nil {
				return err
			}
		}
	case f.Op == opHello:
		every, err := field("heartbeat_interval")
		if err != nil {
			return err
		}
		beat := newBeat(ws, min(time.Duration(every)*time.Millisecond, 5*time.Second))
		ws.mu.Lock()
		ws.beat = beat
		ws.mu.Unlock()
		go beat.run()
	case f.Op == opClientsConnect:
		var ids []string
		raw, _ := data["user_ids"].([]any)
		for _, v := range raw {
			if id, ok := snowflake(v); ok {
				ids = append(ids, id)
			}
		}
		state.recognize(ids)
	case f.Op == opClientDisconnect:
		if id, ok := snowflake(data["user_id"]); ok {
			state.forget(id)
		}
	case f.Op == opPrepareTransition, f.Op == opExecuteTransition, f.Op == opPrepareEpoch:
		// A call that began with no end to end encryption takes these too, as they move it onto the protocol
		if err := ws.transition(f.Op, data, field); err != nil {
			return err
		}
	}
	if watch := state.watcher(); watch != nil {
		watch(ctx, f)
	}
	return nil
}

// Takes the frames that move the end to end encryption of the call from one set of keys or one protocol to the next
func (ws *socket) transition(op int, data map[string]any, field func(string) (int, error)) error {
	state := ws.state
	switch op {
	case opPrepareTransition:
		id, err := field("transition_id")
		if err != nil {
			return err
		}
		version, err := field("protocol_version")
		if err != nil {
			return err
		}
		state.pend(id, version)
		if session := state.keys(); session != nil {
			session.Prepare(id, version)
		}
		if id == 0 {
			state.execute(id)
			return nil
		}
		if session := state.keys(); version == 0 && session != nil {
			session.Passthrough(true, 120)
		}
		return ws.ready(id)
	case opExecuteTransition:
		id, err := field("transition_id")
		if err != nil {
			return err
		}
		state.execute(id)
	case opPrepareEpoch:
		epoch, err := field("epoch")
		if err != nil {
			return err
		}
		if epoch == 1 {
			version, err := field("protocol_version")
			if err != nil {
				return err
			}
			state.setVersion(version)
			return state.restart()
		}
	}
	return nil
}

// Takes one frame of bytes, which are those of the key exchange of the end to end encryption
func (ws *socket) tookBytes(data []byte) error {
	if len(data) < 3 {
		return errors.New("a frame of Discord's voice gateway is too short to read")
	}
	ws.mu.Lock()
	ws.seen = int(binary.BigEndian.Uint16(data))
	ws.mu.Unlock()
	op := int(data[2])
	state := ws.state
	session := state.keys()
	if session == nil {
		return nil
	}
	switch op {
	case opExternalSender:
		session.ExternalSender(data[3:])
	case opProposals:
		if len(data) < 4 {
			return errors.New("a frame of proposals of Discord's voice gateway is too short to read")
		}
		if commit := session.Proposals(data[3:]); len(commit) > 0 {
			if err := ws.sendBytes(opCommitWelcome, commit); err != nil {
				return err
			}
		}
	case opAnnounceCommit, opWelcome:
		if len(data) < 5 {
			return errors.New("a frame of keys of Discord's voice gateway is too short to read")
		}
		id := int(binary.BigEndian.Uint16(data[3:]))
		var err error
		if op == opWelcome {
			err = session.Welcome(data[5:])
		} else {
			err = session.Commit(data[5:])
		}
		if err != nil {
			return state.recover(id)
		}
		session.Prepare(id, state.version())
		if id != 0 {
			state.pend(id, state.version())
			if err := ws.ready(id); err != nil {
				return err
			}
		}
	}
	return nil
}

// Takes what the session begins with: the bot's source number and the voice server's address. Then asks that server which address it
// sees the bot under, and picks how the transport is encrypted
func (ws *socket) began(ctx context.Context, data map[string]any) error {
	state := ws.state
	source, ok := number(data["ssrc"])
	if !ok {
		return errors.New("Discord's voice gateway began a session without a source number")
	}
	port, ok := number(data["port"])
	if !ok {
		return errors.New("Discord's voice gateway began a session without a port")
	}
	ip, _ := data["ip"].(string)
	state.setServer(uint32(source), int(port), ip)
	if err := state.open(); err != nil {
		return err
	}
	own, at, err := ws.discover(ctx)
	if err != nil {
		return err
	}
	state.setOwn(own, at)
	var offered []string
	raw, _ := data["modes"].([]any)
	for _, m := range raw {
		if mode, ok := m.(string); ok {
			offered = append(offered, mode)
		}
	}
	mode, err := pick(offered)
	if err != nil {
		return err
	}
	return ws.protocol(own, at, mode)
}

// Sends the address check and waits for the voice server to answer it
func (ws *socket) discover(ctx context.Context) (string, int, error) {
	state := ws.state
	got := make(chan []byte, 1)
	id := state.reader.listen(func(data []byte) {
		if len(data) == 74 && data[1] == 0x02 {
			select {
			case got <- data:
			default:
			}
		}
	})
	defer state.reader.unlisten(id)
	if err := state.write(discovery(state.source())); err != nil {
		return "", 0, err
	}
	select {
	case reply := <-got:
		return discovered(reply)
	case <-ctx.Done():
		return "", 0, ctx.Err()
	}
}

// Keeps the secret of the call, and says the bot is not speaking
func (ws *socket) keyed(data map[string]any) error {
	raw, ok := data["secret_key"].([]any)
	if !ok {
		return errors.New("Discord's voice gateway described a session without a secret")
	}
	key := make([]byte, len(raw))
	for i, v := range raw {
		n, _ := number(v)
		key[i] = byte(n)
	}
	ws.mu.Lock()
	ws.secret = key
	ws.mu.Unlock()
	ws.state.setSecret(key)
	return ws.speak(silent)
}

// Reads and takes one frame. A socket that closed, or failed, says so with the code it closed with
func (ws *socket) poll(ctx context.Context) error {
	ws.conn.SetReadDeadline(time.Now().Add(readWait))
	kind, data, err := ws.conn.ReadMessage()
	if err != nil {
		ws.mu.Lock()
		code := ws.code
		ws.mu.Unlock()
		if code == 0 {
			if failure, ok := errors.AsType[*websocket.CloseError](err); ok {
				code = failure.Code
			} else if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
				return errQuiet
			} else {
				code = websocket.CloseAbnormalClosure
			}
		}
		return &closed{code: code}
	}
	switch kind {
	case websocket.TextMessage:
		var f frame
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		if err := decoder.Decode(&f); err != nil {
			return err
		}
		return ws.took(ctx, f)
	case websocket.BinaryMessage:
		return ws.tookBytes(data)
	}
	return nil
}

// Ends the heartbeat and closes the socket with a code
func (ws *socket) close(code int) error {
	ws.mu.Lock()
	beat := ws.beat
	ws.code = code
	ws.mu.Unlock()
	if beat != nil {
		beat.stop()
	}
	ws.writing.Lock()
	ws.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(5*time.Second))
	ws.writing.Unlock()
	return ws.conn.Close()
}

// The heartbeat of one session, which closes the socket once Discord stopped answering it
type beat struct {
	ws    *socket
	every time.Duration
	ended chan struct{}
	once  sync.Once
	mu    sync.Mutex
	heard time.Time
}

func newBeat(ws *socket, every time.Duration) *beat {
	return &beat{ws: ws, every: max(every, 100*time.Millisecond), ended: make(chan struct{}), heard: time.Now()}
}

// Sends a heartbeat every so often until stopped, or until none was answered for too long
func (b *beat) run() {
	tick := time.NewTicker(b.every)
	defer tick.Stop()
	for {
		select {
		case <-b.ended:
			return
		case <-tick.C:
		}
		b.mu.Lock()
		quiet := time.Since(b.heard) > heartbeatWait
		b.mu.Unlock()
		if quiet {
			b.ws.state.log().Warn().Msg("Discord's voice gateway stopped answering, so the session is closed and opened again")
			b.ws.close(4000)
			b.stop()
			return
		}
		if err := b.ws.send(map[string]any{"op": opHeartbeat, "d": map[string]any{"t": time.Now().UnixMilli(), "seq_ack": b.ws.last()}}); err != nil {
			b.stop()
			return
		}
	}
}

func (b *beat) stop() { b.once.Do(func() { close(b.ended) }) }

// An answered heartbeat is the last sign of life
func (b *beat) answered() {
	b.mu.Lock()
	b.heard = time.Now()
	b.mu.Unlock()
}
