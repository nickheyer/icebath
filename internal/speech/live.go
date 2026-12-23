package speech

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// LiveRate is the sample rate (16 kHz) expected by live transcription sessions.
const LiveRate = 16000

// FinishTimeout is the maximum seconds to wait for a final transcript after audio ends.
const FinishTimeout = 20.0

// finishTimeout is the deadline derived from FinishTimeout.
var finishTimeout = time.Duration(FinishTimeout * float64(time.Second))

// Resampler resamples s16le mono PCM across chunk boundaries, averaging integer ratios and linearly interpolating others.
type Resampler struct {
	mu       sync.Mutex
	from, to int
	at       float64
	carry    []int16
}

func NewResampler(from, to int) *Resampler { return &Resampler{from: from, to: to} }

func samples(pcm []byte) []int16 {
	out := make([]int16, len(pcm)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(pcm[2*i:]))
	}
	return out
}

// PCMBytes encodes int16 samples as little-endian PCM bytes.
func PCMBytes(in []int16) []byte {
	out := make([]byte, 2*len(in))
	for i, v := range in {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(v))
	}
	return out
}

// Resample converts a PCM chunk to the target rate, carrying leftover samples across calls.
func (r *Resampler) Resample(pcm []byte) []byte {
	if r.from <= 0 || r.to <= 0 || r.from == r.to || len(pcm) == 0 {
		return pcm
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	data := append(r.carry, samples(pcm[:len(pcm)-len(pcm)%2])...)
	if r.from%r.to == 0 {
		step := r.from / r.to
		usable := len(data) - len(data)%step
		out := make([]int16, 0, usable/step)
		for i := 0; i < usable; i += step {
			sum := 0
			for _, v := range data[i : i+step] {
				sum += int(v)
			}
			q := sum / step
			if sum%step < 0 {
				q--
			}
			out = append(out, int16(q))
		}
		r.carry = append([]int16(nil), data[usable:]...)
		return PCMBytes(out)
	}
	ratio := float64(r.from) / float64(r.to)
	position, last := r.at, len(data)-1
	var out []int16
	for position < float64(last) {
		i := int(position)
		fraction := position - float64(i)
		out = append(out, int16(float64(data[i])+float64(int(data[i+1])-int(data[i]))*fraction))
		position += ratio
	}
	keep := int(position)
	r.carry = append([]int16(nil), data[min(keep, len(data)):]...)
	r.at = position - float64(keep)
	return PCMBytes(out)
}

// Wire implements a provider's WebSocket live-transcription protocol.
type Wire interface {
	Open(socket *Socket) error
	Ready() bool
	Send(socket *Socket, chunk []byte) error
	// End signals end-of-audio and optionally returns an immediate final Transcript (such as when no audio was sent).
	End(socket *Socket) (*Transcript, error)
	// Event processes a server JSON event and returns a non-nil Transcript when the session finishes.
	Event(session *Session, event map[string]any) (*Transcript, error)
}

// Socket wraps a WebSocket connection with a background reader channel so event waits can time out.
type Socket struct {
	conn     *websocket.Conn
	messages chan message
}

type message struct {
	binary bool
	data   []byte
	err    error
}

func (s *Socket) Text(text string) error {
	return s.conn.WriteMessage(websocket.TextMessage, []byte(text))
}

func (s *Socket) JSON(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.conn.WriteMessage(websocket.TextMessage, data)
}

func (s *Socket) Binary(data []byte) error { return s.conn.WriteMessage(websocket.BinaryMessage, data) }

// Session manages a WebSocket live transcription worker streaming 16 kHz PCM and emitting partial updates.
type Session struct {
	provider string
	partial  func(string)
	url      string
	headers  http.Header
	// Profile environment used to resolve proxy and root CA configuration.
	env      httpx.Env
	wire     Wire
	ctx      context.Context
	cancel   context.CancelFunc
	audio    chan []byte
	ended    chan struct{}
	endOnce  sync.Once
	done     chan struct{}
	mu       sync.Mutex
	result   Transcript
	finished bool
	last     string
	resample *Resampler
	backlog  [][]byte
}

// Socketed starts a WebSocket live transcription session on an independent context, resampling from rate if needed.
func Socketed(ctx context.Context, env httpx.Env, provider, url string, headers http.Header, rate int, wire Wire, partial func(string)) *Session {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	if env == nil {
		env = func(string) string { return "" }
	}
	s := &Session{provider: provider, partial: partial, url: url, headers: headers, env: env, wire: wire, ctx: ctx, cancel: cancel,
		audio: make(chan []byte, 4096), ended: make(chan struct{}), done: make(chan struct{})}
	if rate > 0 && rate != LiveRate {
		s.resample = NewResampler(rate, LiveRate)
	}
	go s.run()
	return s
}

func (s *Session) Provider() string { return s.provider }

// Push queues PCM audio until the session finishes.
func (s *Session) Push(pcm []byte) {
	if len(pcm) == 0 || s.closed() {
		return
	}
	if s.resample != nil {
		pcm = s.resample.Resample(pcm)
	}
	select {
	case s.audio <- append([]byte(nil), pcm...):
	case <-s.done:
	}
}

func (s *Session) closed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *Session) end() { s.endOnce.Do(func() { close(s.ended) }) }

func (s *Session) inputEnded() bool {
	select {
	case <-s.ended:
		return true
	default:
		return false
	}
}

// Finish ends the audio stream and waits up to timeout seconds for the final transcript.
func (s *Session) Finish(timeout float64) Transcript {
	s.end()
	select {
	case <-s.done:
	case <-time.After(time.Duration(timeout * float64(time.Second))):
		s.Cancel()
		return s.failure("live transcription timed out")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result
}

// Cancel aborts the worker and marks the session cancelled.
func (s *Session) Cancel() {
	s.settle(s.failure("cancelled"))
	s.cancel()
}

func (s *Session) failure(message string) Transcript {
	return Transcript{Error: message, Provider: s.provider}
}

// Partial records an updated partial transcript and invokes the callback if changed.
func (s *Session) Partial(text string) {
	text = strings.TrimSpace(text)
	s.mu.Lock()
	changed := text != "" && text != s.last
	if changed {
		s.last = text
	}
	s.mu.Unlock()
	if changed && s.partial != nil {
		s.partial(text)
	}
}

// settle records the first final outcome and wakes Finish.
func (s *Session) settle(result Transcript) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return
	}
	s.result, s.finished = result, true
	close(s.done)
}

// Heard constructs a successful Transcript for the session.
func (s *Session) Heard(text string) *Transcript {
	return &Transcript{Success: true, Text: strings.TrimSpace(text), Provider: s.provider}
}

// Refused constructs an error Transcript reported by the service.
func (s *Session) Refused(message string) *Transcript {
	failure := s.failure(message)
	return &failure
}

// run dials the socket, runs the event loop, and finalizes the outcome.
func (s *Session) run() {
	result, err := s.socket()
	if err != nil {
		log.Warn().Msgf("Live STT (%s) failed: %s", s.provider, err)
		s.settle(s.failure(fmt.Sprintf("live transcription failed: %s", err)))
		return
	}
	s.settle(result)
}

func (s *Session) socket() (Transcript, error) {
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: httpx.Proxy(s.env), TLSClientConfig: &tls.Config{RootCAs: httpx.Roots(s.env)},
		NetDialContext: httpx.Dial}
	conn, resp, err := dialer.DialContext(s.ctx, s.url, s.headers)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err != nil {
		// A service that answered the handshake with an HTTP error is reported by that status, and a refusal of who the request is
		// from carries the wire's advice on which key to set.
		if resp != nil && resp.StatusCode >= 300 {
			err = &StatusError{Status: resp.StatusCode, Reason: http.StatusText(resp.StatusCode), URL: redactedURL(s.url)}
			if adviser, ok := s.wire.(interface{ KeyAdvice() string }); ok {
				err = Unkeyed(err, adviser.KeyAdvice())
			}
		}
		return Transcript{}, err
	}
	socket := &Socket{conn: conn, messages: make(chan message, 64)}
	stopped := make(chan struct{})
	go func() {
		for {
			kind, data, err := conn.ReadMessage()
			select {
			case socket.messages <- message{binary: kind == websocket.BinaryMessage, data: data, err: err}:
			case <-stopped:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	defer func() {
		close(stopped)
		go func() {
			conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
			conn.Close()
		}()
	}()
	return s.loop(socket)
}

// loop runs the WebSocket send/receive loop until completion or FinishTimeout after audio ends.
func (s *Session) loop(socket *Socket) (Transcript, error) {
	if err := s.wire.Open(socket); err != nil {
		return Transcript{}, err
	}
	limit := finishTimeout
	audio := s.audio
	ended := s.ended
	var (
		inputEnded bool
		sentEnd    bool
		timer      *time.Timer
		timeoutCh  <-chan time.Time
	)
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	armTimer := func() {
		if timer == nil {
			timer = time.NewTimer(limit)
			timeoutCh = timer.C
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(limit)
	}
	sendChunk := func(chunk []byte) error {
		if !s.wire.Ready() {
			s.backlog = append(s.backlog, chunk)
			return nil
		}
		return s.wire.Send(socket, chunk)
	}
	flushBacklog := func() error {
		if len(s.backlog) == 0 || !s.wire.Ready() {
			return nil
		}
		for _, chunk := range s.backlog {
			if err := s.wire.Send(socket, chunk); err != nil {
				return err
			}
		}
		s.backlog = nil
		return nil
	}
	drainAudio := func() error {
		for {
			select {
			case chunk := <-s.audio:
				if err := sendChunk(chunk); err != nil {
					return err
				}
			default:
				return nil
			}
		}
	}
	tryEnd := func() (*Transcript, error) {
		if !inputEnded || sentEnd || !s.wire.Ready() {
			return nil, nil
		}
		if err := drainAudio(); err != nil {
			return nil, err
		}
		if err := flushBacklog(); err != nil {
			return nil, err
		}
		final, err := s.wire.End(socket)
		if err != nil {
			return nil, err
		}
		sentEnd = true
		audio = nil
		armTimer()
		return final, nil
	}
	for {
		select {
		case <-s.done:
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.result, nil
		case <-s.ctx.Done():
			return s.failure("cancelled"), nil
		case chunk := <-audio:
			if err := sendChunk(chunk); err != nil {
				return Transcript{}, err
			}
		case <-ended:
			ended = nil
			inputEnded = true
			if err := drainAudio(); err != nil {
				return Transcript{}, err
			}
			armTimer()
			final, err := tryEnd()
			if err != nil {
				return Transcript{}, err
			}
			if final != nil {
				return *final, nil
			}
		case m := <-socket.messages:
			if m.err != nil {
				return Transcript{}, m.err
			}
			if m.binary {
				continue
			}
			var event map[string]any
			if err := json.Unmarshal(m.data, &event); err != nil {
				return Transcript{}, fmt.Errorf("transcription stream event is not a JSON object: %w", err)
			}
			result, err := s.wire.Event(s, event)
			if err != nil {
				return Transcript{}, err
			}
			if result != nil {
				return *result, nil
			}
			if err := flushBacklog(); err != nil {
				return Transcript{}, err
			}
			final, err := tryEnd()
			if err != nil {
				return Transcript{}, err
			}
			if final != nil {
				return *final, nil
			}
		case <-timeoutCh:
			if !sentEnd {
				return s.failure("provider never became ready"), nil
			}
			return s.failure("provider never finalized the transcript"), nil
		}
	}
}

// Field extracts a string representation of key from event, returning empty for missing, nil, or false.
func Field(event map[string]any, key string) string {
	if text, ok := event[key].(string); ok {
		return text
	}
	if value, ok := event[key]; ok && value != nil {
		if b, isBool := value.(bool); isBool && !b {
			return ""
		}
		return fmt.Sprint(value)
	}
	return ""
}

// Flag reports whether boolean field key in event is true.
func Flag(event map[string]any, key string) bool {
	on, _ := event[key].(bool)
	return on
}

// SocketURL converts an HTTP(S) base URL into a WS(S) URL with path suffix and optional query.
func SocketURL(base, suffix, query string) string {
	base = strings.TrimRight(base, "/")
	switch {
	case strings.HasPrefix(base, "https://"):
		base = "wss://" + strings.TrimPrefix(base, "https://")
	case strings.HasPrefix(base, "http://"):
		base = "ws://" + strings.TrimPrefix(base, "http://")
	}
	address := base + suffix
	if query != "" {
		address += "?" + query
	}
	return address
}
