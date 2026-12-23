package edgetts

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// DefaultEndpoint is the Edge browser's read-aloud synthesis socket.
	DefaultEndpoint = "wss://speech.platform.bing.com/consumer/speech/synthesize/readaloud/edge/v1"

	chromiumVersion = "143.0.3650.75"
	chromiumMajor   = "143"
	tokenVersion    = "2-" + chromiumVersion
	extensionOrigin = "chrome-extension://jdiccldimpdaibmpdkjnbmckianbfold"
	userAgent       = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + chromiumMajor + ".0.0.0 Safari/537.36 Edg/" + chromiumMajor + ".0.0.0"
	outputFormat    = "audio-24khz-48kbitrate-mono-mp3"
	chunkBytes      = 4096
	connectTimeout  = 10 * time.Second
	receiveTimeout  = 60 * time.Second
)

// ErrNoAudio indicates the synthesis stream ended without returning audio.
var ErrNoAudio = errors.New("edge speech service did not return any audio; check the voice name and text")

// StatusError reports a non-101 HTTP status code from the WebSocket handshake.
type StatusError struct {
	Code int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("edge speech service refused the connection with HTTP %d", e.Code)
}

// Options configures voice and speaking rate for synthesis.
type Options struct {
	// Voice is the full service voice identifier from the Name field in the voice list.
	Voice string
	Rate  string
}

// Client synthesizes speech via the Edge read-aloud service and tracks clock skew.
type Client struct {
	Endpoint string
	Now      func() time.Time

	mu   sync.Mutex
	skew time.Duration
}

// ratePat matches a speaking rate such as +10% or -5%, and xmlEscaper escapes SSML text. They are built on first use.
var (
	ratePat    = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[+-]\d+%$`) })
	xmlEscaper = sync.OnceValue(func() *strings.Replacer { return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;") })
	// attributeEscaper escapes a value written inside a quoted SSML attribute, built on first use.
	attributeEscaper = sync.OnceValue(func() *strings.Replacer {
		return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "'", "&apos;", "\"", "&quot;")
	})
)

// cleanText replaces control characters rejected by the service with spaces.
func cleanText(text string) string {
	return strings.Map(func(r rune) rune {
		if r <= 8 || r == 11 || r == 12 || (r >= 14 && r <= 31) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(text, " "))
}

// splitText splits XML-escaped text into chunks of at most limit bytes at newlines, spaces, or rune boundaries, avoiding XML entities.
func splitText(text []byte, limit int) [][]byte {
	var out [][]byte
	for len(text) > limit {
		at := bytes.LastIndexByte(text[:limit], '\n')
		if at < 0 {
			at = bytes.LastIndexByte(text[:limit], ' ')
		}
		if at < 0 {
			at = limit
			for at > 0 && !utf8.RuneStart(text[at]) {
				at--
			}
		}
		for at > 0 {
			amp := bytes.LastIndexByte(text[:at], '&')
			if amp < 0 || bytes.IndexByte(text[amp:at], ';') >= 0 {
				break
			}
			at = amp
		}
		if piece := bytes.TrimSpace(text[:at]); len(piece) > 0 {
			out = append(out, piece)
		}
		if at == 0 {
			at = 1
		}
		text = text[at:]
	}
	if piece := bytes.TrimSpace(text); len(piece) > 0 {
		out = append(out, piece)
	}
	return out
}

func (c *Client) now() time.Time {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return now().Add(c.skew)
}

// correctClock adjusts client clock skew using the Date header from a rejected handshake.
func (c *Client) correctClock(resp *http.Response) error {
	server, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return fmt.Errorf("edge speech service refused the connection and did not send a usable Date header: %w", &StatusError{Code: resp.StatusCode})
	}
	local := c.now()
	c.mu.Lock()
	c.skew += server.Sub(local)
	c.mu.Unlock()
	return nil
}

// stamp formats a timestamp matching the Edge browser header format.
func stamp(at time.Time) string {
	return at.UTC().Format("Mon Jan 02 2006 15:04:05") + " GMT+0000 (Coordinated Universal Time)"
}

// dial opens the synthesis socket through the environment's proxy, trusting its certificate authorities.
func (c *Client) dial(ctx context.Context, env httpx.Env) (*websocket.Conn, *http.Response, error) {
	endpoint := c.Endpoint
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	query := url.Values{}
	query.Set("TrustedClientToken", trustedClientToken)
	query.Set("ConnectionId", strs.Random(16))
	query.Set("Sec-MS-GEC", secMSGEC(c.now()))
	query.Set("Sec-MS-GEC-Version", tokenVersion)
	header := http.Header{}
	header.Set("Pragma", "no-cache")
	header.Set("Cache-Control", "no-cache")
	header.Set("Origin", extensionOrigin)
	header.Set("User-Agent", userAgent)
	header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	header.Set("Accept-Language", "en-US,en;q=0.9")
	header.Set("Cookie", "muid="+strings.ToUpper(strs.Random(16))+";")
	dialer := &websocket.Dialer{Proxy: httpx.Proxy(env), TLSClientConfig: &tls.Config{RootCAs: httpx.Roots(env)}, HandshakeTimeout: connectTimeout,
		EnableCompression: true, NetDialContext: httpx.Dial}
	return dialer.DialContext(ctx, endpoint+"?"+query.Encode(), header)
}

// speak sends one escaped text chunk over a new WebSocket connection and writes MP3 frames to w.
func (c *Client) speak(ctx context.Context, env httpx.Env, voice, rate string, piece []byte, w io.Writer) error {
	closeResp := func(r *http.Response) {
		if r != nil && r.Body != nil {
			_ = r.Body.Close()
		}
	}
	conn, resp, err := c.dial(ctx, env)
	closeResp(resp)
	if err != nil {
		if resp != nil && errors.Is(err, websocket.ErrBadHandshake) {
			if resp.StatusCode != http.StatusForbidden {
				return &StatusError{Code: resp.StatusCode}
			}
			if err := c.correctClock(resp); err != nil {
				return err
			}
			conn, resp, err = c.dial(ctx, env)
			closeResp(resp)
			if err != nil {
				if resp != nil && errors.Is(err, websocket.ErrBadHandshake) {
					return &StatusError{Code: resp.StatusCode}
				}
				return err
			}
		} else {
			return err
		}
	}
	defer conn.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			conn.Close()
		case <-done:
		}
	}()
	at := stamp(c.now())
	config := "X-Timestamp:" + at + "\r\nContent-Type:application/json; charset=utf-8\r\nPath:speech.config\r\n\r\n" +
		`{"context":{"synthesis":{"audio":{"metadataoptions":{"sentenceBoundaryEnabled":"true","wordBoundaryEnabled":"false"},"outputFormat":"` + outputFormat + `"}}}}` + "\r\n"
	ssml := "X-RequestId:" + strs.Random(16) + "\r\nContent-Type:application/ssml+xml\r\nX-Timestamp:" + at + "Z\r\nPath:ssml\r\n\r\n" +
		"<speak version='1.0' xmlns='http://www.w3.org/2001/10/synthesis' xml:lang='en-US'><voice name='" + voice + "'>" +
		"<prosody pitch='+0Hz' rate='" + rate + "' volume='+0%'>" + string(piece) + "</prosody></voice></speak>"
	for _, message := range []string{config, ssml} {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(message)); err != nil {
			return wireError(ctx, err)
		}
	}
	heard := false
	for {
		conn.SetReadDeadline(time.Now().Add(receiveTimeout))
		kind, data, err := conn.ReadMessage()
		if err != nil {
			return wireError(ctx, err)
		}
		switch kind {
		case websocket.TextMessage:
			head, _, _ := bytes.Cut(data, []byte("\r\n\r\n"))
			if frameHeader(head, "Path") == "turn.end" {
				if !heard {
					return ErrNoAudio
				}
				return nil
			}
		case websocket.BinaryMessage:
			if len(data) < 2 {
				return errors.New("edge speech service sent an audio frame without a header length")
			}
			size := int(binary.BigEndian.Uint16(data))
			if 2+size > len(data) {
				return errors.New("edge speech service sent an audio frame shorter than its header")
			}
			head, audio := data[2:2+size], data[2+size:]
			if path := frameHeader(head, "Path"); path != "audio" {
				return fmt.Errorf("edge speech service sent a binary frame for %q, expected audio", path)
			}
			if len(audio) == 0 {
				continue
			}
			if media := frameHeader(head, "Content-Type"); media != "audio/mpeg" {
				return fmt.Errorf("edge speech service sent audio as %q, expected audio/mpeg", media)
			}
			if _, err := w.Write(audio); err != nil {
				return err
			}
			heard = true
		}
	}
}

// frameHeader extracts a header value from a frame, or returns "" if missing.
func frameHeader(head []byte, name string) string {
	for _, line := range bytes.Split(head, []byte("\r\n")) {
		key, value, ok := bytes.Cut(line, []byte(":"))
		if ok && string(key) == name {
			return string(value)
		}
	}
	return ""
}

// wireError returns ctx.Err() if the context caused the failure, or wraps err.
func wireError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("edge speech service connection failed: %w", err)
}

// Synthesize converts text to MP3 audio using opts and writes it to w via the configured proxy and root CAs.
func (c *Client) Synthesize(ctx context.Context, env httpx.Env, text string, opts Options, w io.Writer) error {
	voice := strings.TrimSpace(opts.Voice)
	if voice == "" {
		return errors.New("Edge voice is required")
	}
	voice = attributeEscaper().Replace(voice)
	rate := opts.Rate
	if rate == "" {
		rate = "+0%"
	}
	if !ratePat().MatchString(rate) {
		return fmt.Errorf("invalid Edge speaking rate %q, expected a signed percentage like +25%%", rate)
	}
	pieces := splitText([]byte(xmlEscaper().Replace(cleanText(text))), chunkBytes)
	if len(pieces) == 0 {
		return errors.New("no text to synthesize")
	}
	for _, piece := range pieces {
		if err := c.speak(ctx, env, voice, rate, piece, w); err != nil {
			return err
		}
	}
	return nil
}
