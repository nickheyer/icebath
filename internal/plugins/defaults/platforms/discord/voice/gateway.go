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

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Discord voice gateway v8 opcodes (including DAVE E2EE opcodes).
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

// Speaking state flags.
const (
	silent   = 0
	speaking = 1
)

// WebSocket read deadline and heartbeat ack timeout.
const (
	readWait      = 30 * time.Second
	heartbeatWait = 60 * time.Second
)

// frame represents a JSON voice gateway message.
type frame struct {
	Op  int            `json:"op"`
	D   map[string]any `json:"d"`
	Seq *int           `json:"seq,omitempty"`
}

// closed represents a WebSocket close event with its status code.
type closed struct{ code int }

func (e *closed) Error() string {
	return fmt.Sprintf("Discord voice gateway closed with code %d", e.code)
}

// errQuiet indicates no voice gateway frame arrived before the read deadline.
var errQuiet = errors.New("Discord voice gateway read timed out")

// socket wraps a single Discord voice gateway WebSocket session.
type socket struct {
	conn    *websocket.Conn
	state   *conn
	writing sync.Mutex
	mu      sync.Mutex
	beat    *beat
	code    int
	secret  []byte
	seen    int
	// True after the server confirms session resumption.
	resumed bool
}

// dialer builds a WebSocket dialer inheriting proxy and TLS settings from the main gateway dialer.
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

// dial connects to the voice gateway WebSocket and sends Identify or Resume.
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

// sendBytes sends a binary DAVE opcode frame.
func (ws *socket) sendBytes(op int, data []byte) error {
	ws.writing.Lock()
	defer ws.writing.Unlock()
	return ws.conn.WriteMessage(websocket.BinaryMessage, append([]byte{byte(op)}, data...))
}

// last returns the highest sequence number received on this socket.
func (ws *socket) last() int {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.seen
}

// key returns the transport secret key received on this session, or nil.
func (ws *socket) key() []byte {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.secret
}

// again reports whether the session was resumed.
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

// speak sends an opSpeaking update.
func (ws *socket) speak(state int) error {
	return ws.send(map[string]any{"op": opSpeaking, "d": map[string]any{"speaking": state, "delay": 0, "ssrc": ws.state.source()}})
}

func (ws *socket) ready(transition int) error {
	return ws.send(map[string]any{"op": opTransitionReady, "d": map[string]any{"transition_id": transition}})
}

// number parses an integer from a JSON number or string field.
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

// snowflake parses a Discord ID from a string or integer field.
func snowflake(v any) (string, bool) {
	if text, ok := v.(string); ok && text != "" {
		return text, true
	}
	if n, ok := number(v); ok {
		return strconv.FormatInt(n, 10), true
	}
	return "", false
}

// took processes an incoming JSON voice gateway frame and notifies any registered watcher.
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
			return 0, fmt.Errorf("voice gateway frame missing %s", key)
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
		// Resumed sessions keep the existing transport secret key.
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
		old := ws.beat
		ws.beat = beat
		ws.mu.Unlock()
		if old != nil {
			old.stop()
		}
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
		// Handle DAVE transition opcodes even on calls starting unencrypted so they can upgrade.
		if err := ws.transition(f.Op, data, field); err != nil {
			return err
		}
	}
	if watch := state.watcher(); watch != nil {
		watch(ctx, f)
	}
	return nil
}

// transition handles DAVE E2EE protocol transition and epoch opcodes.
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

// tookBytes processes an incoming binary DAVE E2EE gateway frame.
func (ws *socket) tookBytes(data []byte) error {
	if len(data) < 3 {
		return errors.New("voice gateway binary frame too short")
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
			return errors.New("voice gateway proposals frame too short")
		}
		if commit := session.Proposals(data[3:]); len(commit) > 0 {
			if err := ws.sendBytes(opCommitWelcome, commit); err != nil {
				return err
			}
		}
	case opAnnounceCommit, opWelcome:
		if len(data) < 5 {
			return errors.New("voice gateway key frame too short")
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

// began handles opReady by opening the UDP socket, discovering our external IP, and selecting a transport encryption mode.
func (ws *socket) began(ctx context.Context, data map[string]any) error {
	state := ws.state
	source, ok := number(data["ssrc"])
	if !ok {
		return errors.New("Discord voice gateway Ready payload missing SSRC")
	}
	port, ok := number(data["port"])
	if !ok {
		return errors.New("Discord voice gateway Ready payload missing port")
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

// discover sends a UDP IP discovery packet and waits for the voice server's response.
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

// keyed stores the transport secret key from opSessionDescription and sends an initial silent speaking state.
func (ws *socket) keyed(data map[string]any) error {
	raw, ok := data["secret_key"].([]any)
	if !ok {
		return errors.New("Discord voice gateway Session Description missing secret_key")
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

// poll reads and dispatches one voice gateway frame, returning *closed or errQuiet on failure.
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

// close stops the heartbeat loop and closes the WebSocket with code.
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

// beat manages periodic voice gateway heartbeats and closes the socket if acks stall.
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

// run sends heartbeats on b.every until stopped or until heartbeatWait elapses without an ack.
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
			b.ws.state.log().Warn().Msg("Discord voice gateway heartbeat timed out, reconnecting")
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

// answered records receipt of an opHeartbeatAck.
func (b *beat) answered() {
	b.mu.Lock()
	b.heard = time.Now()
	b.mu.Unlock()
}
