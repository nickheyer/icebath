package service

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/xai/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Limits for live xAI speech.
const (
	openTimeout    = 10 * time.Second
	receiveTimeout = 60 * time.Second
	pingInterval   = 20 * time.Second
	pingTimeout    = 20 * time.Second
	closeTimeout   = 10 * time.Second
	messageLimit   = 1 << 20
	sentenceCap    = 16 << 20
	// Chunks read ahead of the player
	queued = 64
	// maxRedirects is the redirect limit when opening a socket.
	maxRedirects = 10
)

// stream opens a sentence's speech in 24 kHz PCM from xAI's speech socket: the text is sent, then each audio.delta is read until
// audio.done, ahead of the player on its own goroutine.
func stream(ctx context.Context, job *speech.Job, text string) (*speech.PCM, error) {
	return &speech.PCM{Rate: config.DefaultRate, Chunks: func(yield func([]byte, error) bool) {
		queue, stop, failure := make(chan []byte, queued), make(chan struct{}), make(chan error, 1)
		go func() {
			defer close(queue)
			failure <- pump(ctx, job, text, queue, stop)
		}()
		defer close(stop)
		for pcm := range queue {
			if !yield(pcm, nil) {
				return
			}
		}
		if err := <-failure; err != nil {
			yield(nil, err)
		}
	}}, nil
}

// streamVoice returns the voice for streamed speech: the setting's voice, otherwise the first voice in xAI's listing, otherwise an empty
// voice, so xAI uses its default voice.
func streamVoice(ctx context.Context, job *speech.Job) string {
	if voice := job.Text(config.VoiceID, ""); voice != "" {
		return voice
	}
	rows, _ := job.Rows(ctx, voices(job), false)
	if row, ok := speech.First(rows, nil); ok {
		return row.ID
	}
	return ""
}

// pump sends the sentence and queues every decoded audio.delta until audio.done, an error event, or the sentence's byte limit.
func pump(ctx context.Context, job *speech.Job, text string, queue chan<- []byte, stop <-chan struct{}) error {
	bearer, ok := job.XAI(true)
	if !ok || bearer.Key == "" {
		return errors.New("No xAI credentials for streaming TTS")
	}
	address := job.Text(config.StreamingURL, config.DefaultStreaming)
	separator := "?"
	if strings.Contains(address, "?") {
		separator = "&"
	}
	query := url.Values{"language": {job.Text(config.TTSLanguage, config.DefaultLanguage)}, "codec": {"pcm"},
		"sample_rate": {strconv.Itoa(config.DefaultRate)}}
	if voice := streamVoice(ctx, job); voice != "" {
		query.Set("voice", voice)
	}
	address += separator + query.Encode()
	conn, err := connect(ctx, job.Config.Getenv, address, http.Header{"Authorization": {"Bearer " + bearer.Key}, "User-Agent": {speech.Agent}})
	if err != nil {
		return err
	}
	conn.SetReadLimit(messageLimit)
	pongs, done := make(chan struct{}, 1), make(chan struct{})
	var failed atomic.Bool
	peerClosed := false
	conn.SetPongHandler(func(string) error {
		select {
		case pongs <- struct{}{}:
		default:
		}
		return nil
	})
	go keepalive(conn, pongs, done, &failed)
	defer func() {
		close(done)
		closeGracefully(conn, peerClosed)
	}()
	for _, frame := range []map[string]any{{"type": "text.delta", "delta": text}, {"type": "text.done"}} {
		if err := conn.WriteJSON(frame); err != nil {
			peerClosed = true
			conn.SetReadDeadline(time.Now().Add(closeTimeout))
			var read error
			for read == nil {
				_, _, read = conn.NextReader()
			}
			closed, _ := closedText(read, failed.Load())
			return errors.New(closed)
		}
	}
	total := 0
	for {
		conn.SetReadDeadline(time.Now().Add(receiveTimeout))
		kind, data, err := conn.ReadMessage()
		if errors.Is(err, websocket.ErrReadLimit) {
			peerClosed = true
			return errors.New("xAI WS closed mid-stream: sent " + closeFrame(websocket.CloseMessageTooBig, "") + ", and no close frame was received")
		}
		if err != nil {
			_, closing := errors.AsType[*websocket.CloseError](err)
			if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() && !closing && !failed.Load() {
				return fmt.Errorf("xAI streaming TTS: no audio for %ds", int(receiveTimeout.Seconds()))
			}
			peerClosed = true
			closed, clean := closedText(err, failed.Load())
			if clean {
				return nil
			}
			return errors.New("xAI WS closed mid-stream: " + closed)
		}
		if kind != websocket.TextMessage {
			continue
		}
		if reason, bad := invalidUTF8(data); bad {
			peerClosed = true
			conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInvalidFramePayloadData, reason), time.Now().Add(time.Second))
			return errors.New("xAI WS closed mid-stream: sent " + closeFrame(websocket.CloseInvalidFramePayloadData, reason) + ", and no close frame was received")
		}
		var decoded any
		if json.Unmarshal(data, &decoded) != nil {
			continue
		}
		event, isObject := decoded.(map[string]any)
		if !isObject {
			return fmt.Errorf("TTS stream event is %s instead of a mapping with a type", speech.Kind(decoded))
		}
		switch event["type"] {
		case "audio.delta":
			delta := event["delta"]
			if !speech.Held(delta) {
				continue
			}
			encoded, isText := delta.(string)
			if !isText {
				return fmt.Errorf("audio payload is %s instead of base64 text", speech.Kind(delta))
			}
			pcm, err := speech.Base64(encoded)
			if err != nil {
				return err
			}
			if total += len(pcm); total > sentenceCap {
				log.Warn().Msgf("xAI streaming TTS exceeded %d bytes for one sentence, so the upstream is closed", sentenceCap)
				return nil
			}
			select {
			case queue <- pcm:
			case <-stop:
				return nil
			}
		case "audio.done":
			return nil
		case "error":
			detail := event["message"]
			if !speech.Held(detail) {
				detail = event["error"]
			}
			if !speech.Held(detail) {
				detail = event
			}
			return errors.New("xAI streaming TTS error: " + speech.Text(detail))
		}
	}
}

// closeMeanings maps close codes to the meanings shown in a closed socket's frames.
var closeMeanings = map[int]string{
	1000: "OK", 1001: "going away", 1002: "protocol error", 1003: "unsupported data", 1005: "no status received [internal]",
	1006: "abnormal closure [internal]", 1007: "invalid frame payload data", 1008: "policy violation", 1009: "message too big",
	1010: "mandatory extension", 1011: "internal error", 1012: "service restart", 1013: "try again later", 1014: "bad gateway",
	1015: "TLS handshake failure [internal]",
}

// Close frame as text: its code, what the code means and its reason
func closeFrame(code int, reason string) string {
	meaning := closeMeanings[code]
	switch {
	case code >= 3000 && code < 4000:
		meaning = "registered"
	case code >= 4000 && code < 5000:
		meaning = "private use"
	}
	text := strconv.Itoa(code)
	if meaning != "" {
		text += " (" + meaning + ")"
	}
	if reason != "" {
		text += " " + reason
	}
	return text
}

// Websocket address, refused when it is not one
func socketAddress(raw string) (*url.URL, error) {
	invalid := func(why string) error { return fmt.Errorf("%s isn't a valid URI: %s", raw, why) }
	parsed, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(parsed.Scheme, "ws") && !strings.EqualFold(parsed.Scheme, "wss") {
		return nil, invalid("scheme isn't ws or wss")
	}
	if parsed.Hostname() == "" {
		return nil, invalid("hostname isn't provided")
	}
	if parsed.Fragment != "" {
		return nil, invalid("fragment identifier is meaningless")
	}
	return parsed, nil
}

// connect opens the socket within ten seconds through the environment's proxy and certificate authorities, and follows redirects that stay
// on a secure address. Every redirect goes through httpx.Redirect, the one redirect rule of every client with a credential: once the chain
// leaves the first address's origin, that hop and every later one keep only the portable headers, so the xAI key never reaches another
// origin, and the next address loses each credential query parameter of the first address that it repeats.
func connect(ctx context.Context, env httpx.Env, address string, headers http.Header) (*websocket.Conn, error) {
	dialing, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	dialer := websocket.Dialer{Proxy: httpx.Proxy(env), TLSClientConfig: &tls.Config{RootCAs: httpx.Roots(env)}, NetDialContext: httpx.Dial}
	// The handshakes dialed so far, in the form the redirect rule reads
	var hops []*http.Request
	for range maxRedirects {
		current, err := socketAddress(address)
		if err != nil {
			return nil, err
		}
		hops = append(hops, &http.Request{URL: handshake(current)})
		conn, response, err := dialer.DialContext(dialing, address, headers)
		if err == nil {
			return conn, nil
		}
		if ne, ok := errors.AsType[net.Error](err); errors.Is(err, context.DeadlineExceeded) || ok && ne.Timeout() {
			return nil, errors.New("timed out during opening handshake")
		}
		if response == nil || !errors.Is(err, websocket.ErrBadHandshake) {
			return nil, err
		}
		status := response.StatusCode
		locations, moved := response.Header["Location"]
		response.Body.Close()
		if !moved || status != 300 && status != 301 && status != 302 && status != 303 && status != 307 && status != 308 {
			return nil, fmt.Errorf("server rejected WebSocket connection: HTTP %d", status)
		}
		location := strings.Join(locations, ", ")
		next, err := url.Parse(location)
		if err != nil {
			return nil, fmt.Errorf("%s isn't a valid URI: scheme isn't ws or wss", location)
		}
		target := current.ResolveReference(next)
		if _, err := socketAddress(target.String()); err != nil {
			return nil, err
		}
		if strings.EqualFold(current.Scheme, "wss") && !strings.EqualFold(target.Scheme, "wss") {
			return nil, fmt.Errorf("cannot follow redirect to non-secure URI %s", target)
		}
		if len(hops) == maxRedirects {
			break
		}
		hop := &http.Request{URL: handshake(target), Header: headers.Clone()}
		if err := httpx.Redirect(hop, hops); err != nil {
			return nil, err
		}
		hop.URL.Scheme = target.Scheme
		address, headers = hop.URL.String(), hop.Header
	}
	return nil, fmt.Errorf("more than %d redirects", maxRedirects)
}

// handshake returns a copy of a ws or wss address with the http or https scheme its opening handshake goes on, the form whose origin the
// redirect rule reads, so a ws address has the default port 80 and a wss address the default port 443, as the dialer has them
func handshake(address *url.URL) *url.URL {
	copied := *address
	switch strings.ToLower(copied.Scheme) {
	case "ws":
		copied.Scheme = "http"
	case "wss":
		copied.Scheme = "https"
	}
	return &copied
}

// keepalive pings every twenty seconds, and fails the socket with 1011 when a pong does not arrive in time.
func keepalive(conn *websocket.Conn, pongs <-chan struct{}, done <-chan struct{}, failed *atomic.Bool) {
	for {
		select {
		case <-done:
			return
		case <-time.After(pingInterval):
		}
		select {
		case <-pongs:
		default:
		}
		if conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(pingTimeout)) != nil {
			return
		}
		select {
		case <-done:
			return
		case <-pongs:
		case <-time.After(pingTimeout):
			failed.Store(true)
			conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "keepalive ping timeout"), time.Now().Add(time.Second))
			conn.Close()
			return
		}
	}
}

// closedText returns the reason that a socket read failed, and reports whether the service closed the socket cleanly.
func closedText(err error, failed bool) (string, bool) {
	closed, isClose := errors.AsType[*websocket.CloseError](err)
	switch {
	case failed:
		return "sent " + closeFrame(websocket.CloseInternalServerErr, "keepalive ping timeout") + ", and no close frame was received", false
	case isClose && closed.Code != websocket.CloseAbnormalClosure:
		frame := closeFrame(closed.Code, closed.Text)
		clean := closed.Code == websocket.CloseNormalClosure || closed.Code == websocket.CloseGoingAway || closed.Code == websocket.CloseNoStatusReceived
		return "received " + frame + ", then sent " + frame, clean
	}
	return "no close frame received or sent", false
}

// Sends the close frame, waits up to ten seconds for the service to answer it, then drops the connection
func closeGracefully(conn *websocket.Conn, peerClosed bool) {
	if !peerClosed {
		if conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(closeTimeout)) == nil {
			conn.SetReadDeadline(time.Now().Add(closeTimeout))
			for {
				if _, _, err := conn.NextReader(); err != nil {
					break
				}
			}
		}
	}
	conn.Close()
}

// invalidUTF8 returns the reason and position for text that is not UTF-8, in a decoder's wording. It is false for valid text.
func invalidUTF8(data []byte) (string, bool) {
	for i := 0; i < len(data); {
		r, size := utf8.DecodeRune(data[i:])
		if r != utf8.RuneError || size > 1 {
			i += size
			continue
		}
		return fmt.Sprintf("%s at position %d", utf8Failure(data[i:]), i), true
	}
	return "", false
}

// utf8Failure returns the failure for a bad byte's sequence: an invalid start byte, a continuation byte out of range, or a cut sequence.
func utf8Failure(seq []byte) string {
	lead := seq[0]
	var need int
	low, high := byte(0x80), byte(0xBF)
	switch {
	case lead >= 0xC2 && lead <= 0xDF:
		need = 2
	case lead >= 0xE0 && lead <= 0xEF:
		need = 3
		if lead == 0xE0 {
			low = 0xA0
		} else if lead == 0xED {
			high = 0x9F
		}
	case lead >= 0xF0 && lead <= 0xF4:
		need = 4
		if lead == 0xF0 {
			low = 0x90
		} else if lead == 0xF4 {
			high = 0x8F
		}
	default:
		return "invalid start byte"
	}
	for j := 1; j < need; j++ {
		if j >= len(seq) {
			return "unexpected end of data"
		}
		if seq[j] < low || seq[j] > high {
			return "invalid continuation byte"
		}
		low, high = 0x80, 0xBF
	}
	return "invalid continuation byte"
}

// Live transcription through xAI's speech socket with interim results. None without XAI_API_KEY
func live(ctx context.Context, job *speech.Job, hints speech.Hints, partial func(string)) (speech.Live, error) {
	key := job.Getenv(config.KeyEnv)
	if key == "" {
		return nil, nil
	}
	query := url.Values{"sample_rate": {strconv.Itoa(speech.LiveRate)}, "encoding": {"pcm"}, "interim_results": {"true"}}
	if hints.Model != "" {
		query.Set("model", hints.Model)
	}
	if hints.Language != "" {
		query.Set("language", hints.Language)
	}
	address := speech.SocketURL(job.Text(config.STTBaseURL, config.DefaultBase), "/stt", query.Encode())
	return speech.Socketed(ctx, job.Config.Getenv, config.Name, address, http.Header{"Authorization": {"Bearer " + key}}, speech.LiveRate,
		&interim{job: job, model: hints.Model}, partial), nil
}

// interim is the wire for an xAI live session: complete utterances, final chunks in the current utterance, and its interim words.
type interim struct {
	job        *speech.Job
	model      string
	created    bool
	utterances []string
	chunks     []string
	words      string
}

func (w *interim) Open(*speech.Socket) error { return nil }

// The service drops audio sent before transcript.created
func (w *interim) Ready() bool { return w.created }

func (w *interim) Send(socket *speech.Socket, pcm []byte) error { return socket.Binary(pcm) }

func (w *interim) End(socket *speech.Socket) (*speech.Transcript, error) {
	return nil, socket.JSON(map[string]any{"type": "audio.done"})
}

func (w *interim) text() string {
	var kept []string
	for _, part := range append(append(append([]string(nil), w.utterances...), w.chunks...), w.words) {
		if part != "" {
			kept = append(kept, part)
		}
	}
	return strings.TrimSpace(strings.Join(kept, " "))
}

func (w *interim) Event(session *speech.Session, event map[string]any) (*speech.Transcript, error) {
	switch speech.Field(event, "type") {
	case "transcript.created":
		w.created = true
	case "transcript.partial":
		text := strings.TrimSpace(speech.Field(event, "text"))
		switch {
		case speech.Held(event["speech_final"]):
			w.utterances = append(w.utterances, text)
			w.chunks, w.words = nil, ""
		case speech.Held(event["is_final"]):
			w.chunks = append(w.chunks, text)
			w.words = ""
		default:
			w.words = text
		}
		session.Partial(w.text())
	case "transcript.done":
		return session.Heard(w.text()), nil
	case "error":
		message := strs.Filled(speech.Field(event, "message"), "provider error")
		if raw, err := json.Marshal(event); err == nil {
			taught(w.job, w.model, listing.Read(http.StatusBadRequest, string(raw)))
		}
		return session.Refused(message), nil
	}
	return nil, nil
}
