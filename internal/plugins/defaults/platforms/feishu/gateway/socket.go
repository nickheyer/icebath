package gateway

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Feishu WebSocket frame method types: control (ping/pong) and data (events).
const (
	control = 0
	data    = 1
)

// Default WebSocket ping interval and fragment reassembly TTL.
const (
	pingEvery = 2 * time.Minute
	partsFor  = time.Minute
)

// Maximum webhook HTTP request body size.
const maxPost = 4 << 20

// refused returns the map from permanent Feishu WebSocket refusal codes to user-actionable explanations.
var refused = sync.OnceValue(func() map[int]string {
	return map[int]string{
		403:        "the app is not permitted to open a WebSocket connection. Enable receiving events via long connection in the developer console",
		514:        "Feishu rejected the app ID and secret",
		1000040350: "the app reached its connection limit. Stop other processes using this app",
	}
})

// frame represents a Feishu protobuf-encoded WebSocket frame.
type frame struct {
	seq, log        uint64
	service, method int32
	headers         [][2]string
	encoding, kind  string
	payload         []byte
	logNew          string
}

func (f frame) header(key string) string {
	for _, pair := range f.headers {
		if pair[0] == key {
			return pair[1]
		}
	}
	return ""
}

// encode serializes frame in Feishu's protobuf wire format.
func (f frame) encode() []byte {
	var out []byte
	out = protowire.AppendVarint(protowire.AppendTag(out, 1, protowire.VarintType), f.seq)
	out = protowire.AppendVarint(protowire.AppendTag(out, 2, protowire.VarintType), f.log)
	out = protowire.AppendVarint(protowire.AppendTag(out, 3, protowire.VarintType), uint64(uint32(f.service)))
	out = protowire.AppendVarint(protowire.AppendTag(out, 4, protowire.VarintType), uint64(uint32(f.method)))
	for _, pair := range f.headers {
		var header []byte
		header = protowire.AppendString(protowire.AppendTag(header, 1, protowire.BytesType), pair[0])
		header = protowire.AppendString(protowire.AppendTag(header, 2, protowire.BytesType), pair[1])
		out = protowire.AppendBytes(protowire.AppendTag(out, 5, protowire.BytesType), header)
	}
	if f.encoding != "" {
		out = protowire.AppendString(protowire.AppendTag(out, 6, protowire.BytesType), f.encoding)
	}
	if f.kind != "" {
		out = protowire.AppendString(protowire.AppendTag(out, 7, protowire.BytesType), f.kind)
	}
	if f.payload != nil {
		out = protowire.AppendBytes(protowire.AppendTag(out, 8, protowire.BytesType), f.payload)
	}
	if f.logNew != "" {
		out = protowire.AppendString(protowire.AppendTag(out, 9, protowire.BytesType), f.logNew)
	}
	return out
}

// decode parses a Feishu protobuf-encoded WebSocket frame.
func decode(raw []byte) (frame, error) {
	var f frame
	for len(raw) > 0 {
		number, kind, size := protowire.ConsumeTag(raw)
		if size < 0 {
			return f, errors.New("malformed WebSocket frame")
		}
		raw = raw[size:]
		switch kind {
		case protowire.VarintType:
			value, size := protowire.ConsumeVarint(raw)
			if size < 0 {
				return f, errors.New("malformed WebSocket frame")
			}
			raw = raw[size:]
			switch number {
			case 1:
				f.seq = value
			case 2:
				f.log = value
			case 3:
				f.service = int32(value)
			case 4:
				f.method = int32(value)
			}
		case protowire.BytesType:
			value, size := protowire.ConsumeBytes(raw)
			if size < 0 {
				return f, errors.New("malformed WebSocket frame")
			}
			raw = raw[size:]
			switch number {
			case 5:
				var pair [2]string
				for len(value) > 0 {
					field, _, size := protowire.ConsumeTag(value)
					if size < 0 {
						return f, errors.New("malformed WebSocket frame")
					}
					text, used := protowire.ConsumeBytes(value[size:])
					if used < 0 {
						return f, errors.New("malformed WebSocket frame")
					}
					value = value[size+used:]
					if field == 1 || field == 2 {
						pair[field-1] = string(text)
					}
				}
				f.headers = append(f.headers, pair)
			case 6:
				f.encoding = string(value)
			case 7:
				f.kind = string(value)
			case 8:
				f.payload = append([]byte{}, value...)
			case 9:
				f.logNew = string(value)
			}
		default:
			size := protowire.ConsumeFieldValue(number, kind, raw)
			if size < 0 {
				return f, errors.New("malformed WebSocket frame")
			}
			raw = raw[size:]
		}
	}
	return f, nil
}

// socketSettings holds server-provided WebSocket parameters.
type socketSettings struct {
	// Ping interval in seconds.
	Ping int `json:"PingInterval"`
	// Service ID parsed from the endpoint URL and echoed in control frames.
	service int32
}

// dial requests a Feishu WebSocket endpoint URL and opens the connection, returning *wire.Fatal on permanent refusals.
func (b *bot) dial(ctx context.Context) (*websocket.Conn, socketSettings, error) {
	var answer struct {
		Code    int    `json:"code"`
		Message string `json:"msg"`
		Data    struct {
			URL      string         `json:"URL"`
			Settings socketSettings `json:"ClientConfig"`
		} `json:"data"`
	}
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	err := wire.JSON(asking, b.client, http.MethodPost, b.domain+"/callback/ws/endpoint", http.Header{"locale": {"zh"}},
		map[string]string{"AppID": b.app, "AppSecret": b.secret}, &answer)
	if err != nil {
		return nil, socketSettings{}, fmt.Errorf("Failed to request Feishu WebSocket endpoint: %w (retrying).", err)
	}
	if why, ok := refused()[answer.Code]; ok {
		return nil, socketSettings{}, &wire.Fatal{Err: fmt.Errorf("Feishu refused WebSocket connection: %s.", why)}
	}
	if answer.Code != 0 || answer.Data.URL == "" {
		return nil, socketSettings{}, fmt.Errorf("Feishu refused WebSocket connection: %s.", strs.Filled(answer.Message, strconv.Itoa(answer.Code)))
	}
	conn, err := wire.Dial(ctx, b.link.Env(), answer.Data.URL, nil)
	if err != nil {
		return nil, socketSettings{}, fmt.Errorf("Failed to connect to Feishu WebSocket: %w (retrying).", err)
	}
	settings := answer.Data.Settings
	if address, err := url.Parse(answer.Data.URL); err == nil {
		service, _ := strconv.ParseInt(address.Query().Get("service_id"), 10, 32)
		settings.service = int32(service)
	}
	return conn, settings, nil
}

// listen runs the Feishu WebSocket loop, reconnecting with backoff until ctx is cancelled or a fatal refusal occurs.
func (b *bot) listen(ctx context.Context, conn *websocket.Conn, settings socketSettings) {
	for {
		began := time.Now()
		err := b.serve(ctx, conn, settings)
		conn.Close()
		if ctx.Err() != nil {
			return
		}
		for tries := 1; ; tries++ {
			// Reset backoff after a healthy connection lasted over a minute.
			if tries == 1 && time.Since(began) > time.Minute {
				tries = 0
			}
			wait := wire.Backoff(tries, 2*time.Minute)
			b.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("Feishu WebSocket disconnected")
			if !wire.Sleep(ctx, wait) {
				return
			}
			if conn, settings, err = b.dial(ctx); err == nil {
				break
			}
			if fatal, ok := errors.AsType[*wire.Fatal](err); ok {
				b.link.Lost(fatal.Err)
				return
			}
		}
	}
}

// serve reads frames from conn, dispatches events, sends responses, and maintains ping keepalives.
func (b *bot) serve(ctx context.Context, conn *websocket.Conn, settings socketSettings) error {
	var writing sync.Mutex
	write := func(f frame) error {
		writing.Lock()
		defer writing.Unlock()
		conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		return conn.WriteMessage(websocket.BinaryMessage, f.encode())
	}
	every := pingEvery
	if settings.Ping > 0 {
		every = time.Duration(settings.Ping) * time.Second
	}
	serving, stop := context.WithCancel(ctx)
	defer stop()
	changed := make(chan time.Duration, 1)
	go func() {
		timer := time.NewTimer(every)
		defer timer.Stop()
		for {
			select {
			case <-serving.Done():
				// Close the socket to unblock ReadMessage.
				conn.Close()
				return
			case every = <-changed:
			case <-timer.C:
				write(frame{service: settings.service, method: control, headers: [][2]string{{"type", "ping"}}})
			}
			timer.Reset(every)
		}
	}()
	parts := map[string]*pieces{}
	for {
		kind, raw, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		if kind != websocket.BinaryMessage {
			continue
		}
		f, err := decode(raw)
		if err != nil {
			continue
		}
		if f.method == control {
			// Update ping interval if the server returns an updated value in pong.
			var told socketSettings
			if f.header("type") == "pong" && json.Unmarshal(f.payload, &told) == nil && told.Ping > 0 {
				select {
				case changed <- time.Duration(told.Ping) * time.Second:
				default:
				}
			}
			continue
		}
		payload, whole := assemble(parts, f)
		if !whole {
			continue
		}
		began := time.Now()
		answer := map[string]any{"code": http.StatusOK}
		if said := b.event(payload); said != nil {
			answer["data"] = base64.StdEncoding.EncodeToString(said)
		}
		f.payload, _ = json.Marshal(answer)
		f.headers = append(f.headers, [2]string{"biz_rt", strconv.FormatInt(time.Since(began).Milliseconds(), 10)})
		if err := write(f); err != nil {
			return err
		}
	}
}

// pieces buffers fragments of a multi-frame WebSocket event payload.
type pieces struct {
	parts [][]byte
	at    time.Time
}

// assemble reassembles fragmented event frames, returning the full payload once all parts arrive.
func assemble(waiting map[string]*pieces, f frame) ([]byte, bool) {
	sum, _ := strconv.Atoi(f.header("sum"))
	seq, _ := strconv.Atoi(f.header("seq"))
	if sum <= 1 {
		return f.payload, true
	}
	for id, kept := range waiting {
		if time.Since(kept.at) > partsFor {
			delete(waiting, id)
		}
	}
	id := f.header("message_id")
	kept := waiting[id]
	if kept == nil || len(kept.parts) != sum {
		kept = &pieces{parts: make([][]byte, sum), at: time.Now()}
		waiting[id] = kept
	}
	if seq < 0 || seq >= sum {
		return nil, false
	}
	kept.parts[seq] = f.payload
	var whole []byte
	for _, part := range kept.parts {
		if part == nil {
			return nil, false
		}
		whole = append(whole, part...)
	}
	delete(waiting, id)
	return whole, true
}

// Posted handles incoming Feishu webhook HTTP requests, verifying signatures/tokens and decrypting payloads if configured.
func (b *bot) Posted(w http.ResponseWriter, r *http.Request) {
	if !b.hooked {
		http.Error(w, "This bot uses a persistent WebSocket and does not accept webhook posts.", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPost))
	if err != nil || r.Method != http.MethodPost {
		http.Error(w, "Invalid webhook request.", http.StatusBadRequest)
		return
	}
	if b.encryptKey != "" && r.Header.Get("X-Lark-Signature") != "" {
		sum := sha256.Sum256([]byte(r.Header.Get("X-Lark-Request-Timestamp") + r.Header.Get("X-Lark-Request-Nonce") + b.encryptKey + string(body)))
		if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(r.Header.Get("X-Lark-Signature"))) != 1 {
			http.Error(w, "Invalid signature.", http.StatusForbidden)
			return
		}
	}
	var sealed struct {
		Encrypt string `json:"encrypt"`
	}
	json.Unmarshal(body, &sealed)
	encrypted := sealed.Encrypt != ""
	if encrypted {
		if body, err = b.decrypt(sealed.Encrypt); err != nil {
			http.Error(w, "Failed to decrypt webhook payload.", http.StatusForbidden)
			return
		}
	}
	var post struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		Token     string `json:"token"`
		Header    struct {
			Token string `json:"token"`
		} `json:"header"`
	}
	if json.Unmarshal(body, &post) != nil {
		http.Error(w, "Invalid Feishu webhook payload.", http.StatusBadRequest)
		return
	}
	// Require either valid AES encryption or a matching verification token.
	carried := strs.Filled(post.Header.Token, post.Token)
	proven := encrypted && b.encryptKey != "" ||
		b.verification != "" && subtle.ConstantTimeCompare([]byte(carried), []byte(b.verification)) == 1
	if !proven {
		http.Error(w, "Webhook payload failed verification.", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if post.Type == "url_verification" {
		json.NewEncoder(w).Encode(map[string]string{"challenge": post.Challenge})
		return
	}
	if said := b.event(body); said != nil {
		w.Write(said)
		return
	}
	io.WriteString(w, "{}")
}

// decrypt decrypts an AES-256-CBC encrypted Feishu webhook payload.
func (b *bot) decrypt(sealed string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil || len(raw) < 2*aes.BlockSize || len(raw)%aes.BlockSize != 0 || b.encryptKey == "" {
		return nil, errors.New("invalid Feishu encrypted payload")
	}
	key := sha256.Sum256([]byte(b.encryptKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(raw)-aes.BlockSize)
	cipher.NewCBCDecrypter(block, raw[:aes.BlockSize]).CryptBlocks(plain, raw[aes.BlockSize:])
	padding := int(plain[len(plain)-1])
	if padding == 0 || padding > aes.BlockSize || padding > len(plain) {
		return nil, errors.New("invalid padding in encrypted payload")
	}
	return plain[:len(plain)-padding], nil
}
