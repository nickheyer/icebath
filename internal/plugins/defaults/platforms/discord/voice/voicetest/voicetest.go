// Package voicetest provides a mock Discord voice gateway and UDP media server with a stub codec for tests.
package voicetest

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Default transport encryption mode and bot SSRC offered by the mock server.
const (
	Mode = "aead_aes256_gcm_rtpsize"
	Own  = 7
)

// Patience is the default timeout for voice test assertions.
const Patience = 10 * time.Second

// Server simulates a Discord voice gateway and UDP media server for a single call.
type Server struct {
	t    testing.TB
	http *httptest.Server
	udp  *net.UDPConn
	// Transport AEAD secret key and advertised DAVE protocol version.
	Secret []byte
	Dave   int
	aead   cipher.AEAD

	mu sync.Mutex
	ws *websocket.Conn
	// Learned bot UDP source address after IP discovery.
	client *net.UDPAddr
	// Identify and Resume payloads received across sessions.
	opened []map[string]any
	seq    int

	frames  chan Frame
	binary  chan []byte
	packets chan []byte
}

// Frame represents a JSON frame sent by the bot over the voice gateway.
type Frame struct {
	Op int
	D  map[string]any
}

// Start launches a mock voice server and registers cleanup with t.
func Start(t testing.TB) *Server {
	t.Helper()
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{t: t, udp: udp, Secret: make([]byte, 32), frames: make(chan Frame, 256), binary: make(chan []byte, 64),
		packets: make(chan []byte, 4096)}
	for i := range s.Secret {
		s.Secret[i] = byte(i + 1)
	}
	block, err := aes.NewCipher(s.Secret)
	if err != nil {
		t.Fatal(err)
	}
	if s.aead, err = cipher.NewGCM(block); err != nil {
		t.Fatal(err)
	}
	s.http = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	go s.sound()
	t.Cleanup(func() {
		s.mu.Lock()
		ws := s.ws
		s.mu.Unlock()
		if ws != nil {
			ws.Close()
		}
		s.http.Close()
		udp.Close()
	})
	return s
}

// Endpoint returns the host:port address for the mock voice gateway.
func (s *Server) Endpoint() string { return s.http.Listener.Addr().String() }

// Dialer returns a WebSocket dialer configured to trust the mock server's TLS certificate.
func (s *Server) Dialer() *websocket.Dialer {
	return &websocket.Dialer{TLSClientConfig: s.http.Client().Transport.(*http.Transport).TLSClientConfig, HandshakeTimeout: Patience}
}

// serve handles one voice gateway WebSocket session.
func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	s.mu.Lock()
	s.ws = ws
	s.mu.Unlock()
	port := s.udp.LocalAddr().(*net.UDPAddr).Port
	for {
		kind, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		if kind == websocket.BinaryMessage {
			s.binary <- data
			continue
		}
		var f Frame
		if json.Unmarshal(data, &f) != nil {
			continue
		}
		switch f.Op {
		case 0, 7:
			s.mu.Lock()
			s.opened = append(s.opened, f.D)
			s.mu.Unlock()
			s.Send(8, map[string]any{"heartbeat_interval": 200})
			if f.Op == 7 {
				s.Send(9, map[string]any{})
				continue
			}
			s.Send(2, map[string]any{"ssrc": Own, "ip": "127.0.0.1", "port": port, "modes": []string{"xsalsa20_poly1305", Mode}})
		case 1:
			key := make([]int, len(s.Secret))
			for i, b := range s.Secret {
				key[i] = int(b)
			}
			s.Send(4, map[string]any{"mode": Mode, "secret_key": key, "dave_protocol_version": s.Dave})
		case 3:
			s.Send(6, map[string]any{"t": f.D["t"]})
		default:
			s.frames <- f
		}
	}
}

// Opened waits for and returns the Identify or Resume payload for the 0-indexed session.
func (s *Server) Opened(session int) map[string]any {
	s.t.Helper()
	for deadline := time.Now().Add(Patience); ; time.Sleep(10 * time.Millisecond) {
		s.mu.Lock()
		if len(s.opened) > session {
			defer s.mu.Unlock()
			return s.opened[session]
		}
		s.mu.Unlock()
		if time.Now().After(deadline) {
			s.t.Fatalf("timed out waiting for session %d to open", session)
		}
	}
}

// Send delivers a sequenced JSON frame to the connected bot.
func (s *Server) Send(op int, d any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ws == nil {
		return
	}
	s.seq++
	s.ws.WriteJSON(map[string]any{"op": op, "d": d, "seq": s.seq})
}

// SendBytes delivers a sequenced binary frame to the connected bot.
func (s *Server) SendBytes(op byte, payload []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ws == nil {
		return
	}
	s.seq++
	frame := binary.BigEndian.AppendUint16(nil, uint16(s.seq))
	s.ws.WriteMessage(websocket.BinaryMessage, append(append(frame, op), payload...))
}

// Hang closes the active voice WebSocket with close code.
func (s *Server) Hang(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ws != nil {
		s.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(time.Second))
		s.ws.Close()
		s.ws = nil
	}
}

// Frame waits for and returns the next JSON frame sent by the bot with opcode op.
func (s *Server) Frame(op int) Frame {
	s.t.Helper()
	deadline := time.After(Patience)
	for {
		select {
		case f := <-s.frames:
			if f.Op == op {
				return f
			}
		case <-deadline:
			s.t.Fatalf("timed out waiting for gateway frame op %d", op)
		}
	}
}

// Bytes waits for and returns the next binary frame sent by the bot as (opcode, payload).
func (s *Server) Bytes() (byte, []byte) {
	s.t.Helper()
	select {
	case data := <-s.binary:
		if len(data) == 0 {
			s.t.Fatal("bot sent an empty binary frame")
		}
		return data[0], data[1:]
	case <-time.After(Patience):
		s.t.Fatal("timed out waiting for binary frame from bot")
	}
	return 0, nil
}

func nonce(count []byte) []byte {
	out := make([]byte, 12)
	copy(out, count)
	return out
}

// sound handles UDP IP discovery and decrypts incoming bot RTP audio packets.
func (s *Server) sound() {
	buf := make([]byte, 4096)
	for {
		n, from, err := s.udp.ReadFromUDP(buf)
		if err != nil {
			return
		}
		data := append([]byte(nil), buf[:n]...)
		switch {
		case n == 74 && binary.BigEndian.Uint16(data) == 1:
			s.mu.Lock()
			s.client = from
			s.mu.Unlock()
			reply := make([]byte, 74)
			binary.BigEndian.PutUint16(reply, 2)
			binary.BigEndian.PutUint16(reply[2:], 70)
			copy(reply[4:8], data[4:8])
			copy(reply[8:], from.IP.String())
			binary.BigEndian.PutUint16(reply[72:], uint16(from.Port))
			s.udp.WriteToUDP(reply, from)
		case n > 16 && data[0] == 0x80 && data[1] == 0x78:
			sound, err := s.aead.Open(nil, nonce(data[n-4:]), data[12:n-4], data[:12])
			if err != nil {
				s.t.Errorf("failed to decrypt bot audio packet: %v", err)
				continue
			}
			select {
			case s.packets <- append(data[:12:12], sound...):
			default:
			}
		}
	}
}

// Played waits for and returns the next count decrypted audio packets sent by the bot.
func (s *Server) Played(count int) [][]byte {
	s.t.Helper()
	out := make([][]byte, 0, count)
	deadline := time.After(Patience)
	for len(out) < count {
		select {
		case packet := <-s.packets:
			out = append(out, packet)
		case <-deadline:
			s.t.Fatalf("received %d audio packets, want %d", len(out), count)
		}
	}
	return out
}

// Quiet reports whether the bot sends no audio packets during length.
func (s *Server) Quiet(length time.Duration) bool {
	for {
		select {
		case <-s.packets:
		default:
			select {
			case <-s.packets:
				return false
			case <-time.After(length):
				return true
			}
		}
	}
}

// Say simulates a user speaking in the call by announcing ssrc (if user is non-empty) and sending encrypted RTP frames.
func (s *Server) Say(ssrc uint32, user string, frames ...[]byte) {
	s.t.Helper()
	if user != "" {
		s.Send(5, map[string]any{"speaking": 1, "ssrc": ssrc, "user_id": user})
		// Allow WebSocket speaking notification to arrive before UDP packets.
		time.Sleep(100 * time.Millisecond)
	}
	s.mu.Lock()
	client := s.client
	s.mu.Unlock()
	if client == nil {
		s.t.Fatal("bot has not completed UDP IP discovery")
	}
	for i, frame := range frames {
		header := make([]byte, 12)
		header[0], header[1] = 0x80, 0x78
		binary.BigEndian.PutUint16(header[2:], uint16(i))
		binary.BigEndian.PutUint32(header[4:], uint32(i*960))
		binary.BigEndian.PutUint32(header[8:], ssrc)
		count := binary.BigEndian.AppendUint32(nil, uint32(i))
		packet := s.aead.Seal(append([]byte(nil), header...), nonce(count), frame, header)
		s.udp.WriteToUDP(append(packet, count...), client)
	}
}

// Codec is a library-free stub codec that encodes each frame as a marker plus its first sample and decodes by repeating that sample.
type Codec struct{}

func (Codec) Encode(pcm []byte) ([]byte, error) {
	if len(pcm) < 2 {
		return []byte{'o', 0, 0}, nil
	}
	return []byte{'o', pcm[0], pcm[1]}, nil
}

func (Codec) Decode(packet []byte) ([]byte, error) {
	if len(packet) < 3 || packet[0] != 'o' {
		return nil, strconv.ErrSyntax
	}
	out := make([]byte, 3840)
	for i := 0; i < len(out); i += 2 {
		out[i], out[i+1] = packet[1], packet[2]
	}
	return out, nil
}

// Packed returns a stub-encoded frame representing constant sample values.
func Packed(sample int16) []byte {
	return []byte{'o', byte(sample), byte(uint16(sample) >> 8)}
}
