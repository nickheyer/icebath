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

	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kinds of frame the socket carries: those that keep it open, and those that carry something
const (
	control = 0
	data    = 1
)

// How often the socket is checked when the platform names no time, and how long the parts of something sent in pieces are kept
const (
	pingEvery = 2 * time.Minute
	partsFor  = time.Minute
)

// Largest post of the platform's that is read
const maxPost = 4 << 20

// refused maps the platform's permanent socket refusal codes to their causes: the app is not allowed to open a socket, its secret is
// rejected, or the app has too many open sockets.
var refused = map[int]string{
	403:        "the app may not open a connection. Turn on receiving events through a long connection in the developer console",
	514:        "the platform does not take the app's id and secret",
	1000040350: "the app reached its connection limit. Stop the other program that uses this app",
}

// One frame of the socket, as the platform's own wire format lays it out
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

// The frame as bytes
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

// Reads a frame from bytes
func decode(raw []byte) (frame, error) {
	var f frame
	for len(raw) > 0 {
		number, kind, size := protowire.ConsumeTag(raw)
		if size < 0 {
			return f, errors.New("the frame can't be read")
		}
		raw = raw[size:]
		switch kind {
		case protowire.VarintType:
			value, size := protowire.ConsumeVarint(raw)
			if size < 0 {
				return f, errors.New("the frame can't be read")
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
				return f, errors.New("the frame can't be read")
			}
			raw = raw[size:]
			switch number {
			case 5:
				var pair [2]string
				for len(value) > 0 {
					field, _, size := protowire.ConsumeTag(value)
					if size < 0 {
						return f, errors.New("the frame can't be read")
					}
					text, used := protowire.ConsumeBytes(value[size:])
					if used < 0 {
						return f, errors.New("the frame can't be read")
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
				return f, errors.New("the frame can't be read")
			}
			raw = raw[size:]
		}
	}
	return f, nil
}

// What the platform says of how to keep the socket
type socketSettings struct {
	// Seconds between two checks of the socket
	Ping int `json:"PingInterval"`
	// Number of the service the socket belongs to, which the address of the socket names and every frame sent on it carries
	service int32
}

// Asks the platform where the bot's socket is and opens it. A refusal no later try mends is a *wire.Fatal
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
		return nil, socketSettings{}, fmt.Errorf("Feishu can't be asked for a connection: %w. It is asked again after a wait.", err)
	}
	if why, ok := refused[answer.Code]; ok {
		return nil, socketSettings{}, &wire.Fatal{Err: fmt.Errorf("Feishu refused the connection: %s.", why)}
	}
	if answer.Code != 0 || answer.Data.URL == "" {
		return nil, socketSettings{}, fmt.Errorf("Feishu refused the connection: %s.", strs.Filled(answer.Message, strconv.Itoa(answer.Code)))
	}
	conn, err := wire.Dial(ctx, b.link.Env(), answer.Data.URL, nil)
	if err != nil {
		return nil, socketSettings{}, fmt.Errorf("The connection to Feishu can't be opened: %w. It is opened again after a wait.", err)
	}
	settings := answer.Data.Settings
	if address, err := url.Parse(answer.Data.URL); err == nil {
		service, _ := strconv.ParseInt(address.Query().Get("service_id"), 10, 32)
		settings.service = int32(service)
	}
	return conn, settings, nil
}

// Hears on the socket until the connection ends, opening a new one after a wait each time it falls. A refusal no later try mends ends
// the connection
func (b *bot) listen(ctx context.Context, conn *websocket.Conn, settings socketSettings) {
	for {
		began := time.Now()
		err := b.serve(ctx, conn, settings)
		conn.Close()
		if ctx.Err() != nil {
			return
		}
		for tries := 1; ; tries++ {
			// A socket that held for a while fell for a reason of its own, so the next is tried soon
			if tries == 1 && time.Since(began) > time.Minute {
				tries = 0
			}
			wait := wire.Backoff(tries, 2*time.Minute)
			b.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("The connection to Feishu fell")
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

// Reads one socket until it fails: what arrives is handled and answered, and the socket is checked every little while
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
				// Closing the socket ends the read that waits on it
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
			// The answer to a check may say how often to check from now on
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

// The parts of something the platform sent in pieces
type pieces struct {
	parts [][]byte
	at    time.Time
}

// Puts together what the platform sent in pieces: it gives the whole once every piece arrived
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

// Takes one post of the platform's: decrypted with the app's key when it is encrypted, checked against the signature or the word that
// proves whose it is, and answered with what the kind of post waits for. A bot that hears over the connection it keeps open takes none
func (b *bot) Posted(w http.ResponseWriter, r *http.Request) {
	if !b.hooked {
		http.Error(w, "This bot uses its own connection and does not accept posts.", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPost))
	if err != nil || r.Method != http.MethodPost {
		http.Error(w, "Feishu posts here.", http.StatusBadRequest)
		return
	}
	if b.encryptKey != "" && r.Header.Get("X-Lark-Signature") != "" {
		sum := sha256.Sum256([]byte(r.Header.Get("X-Lark-Request-Timestamp") + r.Header.Get("X-Lark-Request-Nonce") + b.encryptKey + string(body)))
		if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(r.Header.Get("X-Lark-Signature"))) != 1 {
			http.Error(w, "The signature is wrong.", http.StatusForbidden)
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
			http.Error(w, "The post can't be decrypted.", http.StatusForbidden)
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
		http.Error(w, "That is not a Feishu post.", http.StatusBadRequest)
		return
	}
	// A post proves whose it is by being encrypted with the app's key, or by the word it carries
	carried := strs.Filled(post.Header.Token, post.Token)
	proven := encrypted && b.encryptKey != "" ||
		b.verification != "" && subtle.ConstantTimeCompare([]byte(carried), []byte(b.verification)) == 1
	if !proven {
		http.Error(w, "The post is not Feishu's for this app.", http.StatusForbidden)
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

// Decrypts a post with the app's key
func (b *bot) decrypt(sealed string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil || len(raw) < 2*aes.BlockSize || len(raw)%aes.BlockSize != 0 || b.encryptKey == "" {
		return nil, errors.New("the post is not encrypted the way Feishu does")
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
		return nil, errors.New("the post was encrypted with another key")
	}
	return plain[:len(plain)-padding], nil
}
