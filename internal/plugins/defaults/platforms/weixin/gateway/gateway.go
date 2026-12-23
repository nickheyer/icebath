package gateway

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	weixinconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/weixin/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// messageLimit is the maximum characters per WeChat message before the host splits longer replies.
const messageLimit = 2000

// iLink client metadata and QR link account type.
const (
	appID          = "bot"
	channelVersion = "2.2.0"
	clientVersion  = 2<<16 | 2<<8
	botKind        = "3"
)

// Long-poll, API call, and QR linking timeouts and retry limits.
const (
	pollLimit  = 35 * time.Second
	callLimit  = 15 * time.Second
	linkLimit  = 8 * time.Minute
	codePause  = time.Second
	mostCodes  = 3
	mostFailed = 3
)

// iLink error codes for expired sessions and rate limiting.
const (
	sessionOver = -14
	tooOften    = -2
)

// Pause duration after a WeChat session expires.
const sessionPause = 10 * time.Minute

// Batching and deduplication windows for incoming WeChat messages.
const (
	gatherFor = 300 * time.Millisecond
	cutFor    = time.Second
	cutAt     = 1800
	sameFor   = 5 * time.Minute
)

// Cache lifetime for typing indicator tickets.
const ticketFor = 10 * time.Minute

// Message item types, upload media types, bot sender flag, and final message state.
const (
	itemText, itemImage, itemVoice, itemFile, itemVideo = 1, 2, 3, 4, 5
	keptImage, keptVideo, keptFile, keptVoice           = 1, 2, 3, 4
	fromBot, whole                                      = 2, 2
)

// Allowed WeChat CDN hostnames for direct media URLs.
var fileHosts = []string{"novac2c.cdn.weixin.qq.com", "ilinkai.weixin.qq.com", "wx.qlogo.cn", "thirdwx.qlogo.cn", "res.wx.qq.com",
	"mmbiz.qpic.cn", "mmbiz.qlogo.cn"}

const hint = "You are on WeChat. Markdown is rendered, so use it where helpful, but keep replies compact and conversational for mobile " +
	"reading. To send a file, put MEDIA:/absolute/path on its own line: images and videos display inline, and other files are sent " +
	"as documents."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:   weixinconfig.Name,
		Title:  "Weixin",
		About:  "WeChat account linked by QR code",
		Limit:  messageLimit,
		Render: render,
		Hint:   hint,
		Access: weixinconfig.Shape,
		// Linking happens via QR code after the platform is enabled.
		Ready:   func(*config.Config) bool { return true },
		Connect: connect,
	})
}

// credentials identifies a linked WeChat account.
type credentials struct {
	Account string `json:"account_id"`
	Token   string `json:"token"`
	Base    string `json:"base_url,omitempty"`
	User    string `json:"user_id,omitempty"`
}

// ticket caches a typing indicator token and when it was issued.
type ticket struct {
	value string
	at    time.Time
}

// gathered buffers split text fragments from one sender until a flush timer fires.
type gathered struct {
	message gateway.Message
	arrival int64
	timer   *time.Timer
}

// account manages a profile's WeChat iLink connection.
type account struct {
	link      *gateway.Link
	base, cdn string
	client    *http.Client
	// Outgoing delivery and rate-limit settings from config.
	apart                   bool
	gap, retryGap           time.Duration
	retries, limitCount     int
	limitWindow, limitPause time.Duration

	// Serialize sends and track the last send time per chat.
	sending sync.Mutex
	posted  map[string]time.Time
	// Serialize reading and rewriting held.json across timers and Close.
	keeping sync.Mutex

	mu sync.Mutex
	credentials
	// Per-user context tokens returned by iLink, persisted to disk.
	contexts map[string]string
	// Cached typing tickets per user.
	tickets map[string]ticket
	// Recent incoming text hashes per user for deduplication.
	said map[string]time.Time
	// Buffered message fragments keyed by chat and sender, numbered in arrival order.
	gathering map[string]*gathered
	arrivals  int64
	// Recent rate-limit timestamps and global pause deadline.
	limited  []time.Time
	paused   time.Time
	closed   bool
	running  context.Context
	stop     context.CancelFunc
	inflight sync.WaitGroup
	ready    chan struct{}
	done     chan struct{}
}

// Ready returns a channel closed when linking ends, after Lost on failure.
func (a *account) Ready() <-chan struct{} {
	return a.ready
}

// connect loads saved credentials or requests a QR code to link a new account, then starts polling for updates.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	a := &account{link: link, client: link.Client(0), posted: map[string]time.Time{}, contexts: map[string]string{},
		tickets: map[string]ticket{}, said: map[string]time.Time{}, gathering: map[string]*gathered{}, ready: make(chan struct{}),
		done: make(chan struct{})}
	a.base = strings.TrimRight(cfg.GetString(weixinconfig.BaseURL), "/")
	a.cdn = strings.TrimRight(cfg.GetString(weixinconfig.CDNURL), "/")
	a.apart, a.gap, a.retryGap = cfg.GetBool(weixinconfig.SplitLines), cfg.GetDuration(weixinconfig.PartGap), cfg.GetDuration(weixinconfig.RetryGap)
	a.retries, a.limitCount = cfg.GetInt(weixinconfig.Retries), cfg.GetInt(weixinconfig.LimitCount)
	a.limitWindow, a.limitPause = cfg.GetDuration(weixinconfig.LimitWindow), cfg.GetDuration(weixinconfig.LimitPause)
	if err := os.MkdirAll(link.Folder(), 0o700); err != nil {
		return nil, err
	}
	a.Account, a.Token = strings.TrimSpace(cfg.GetString(weixinconfig.AccountID)), strings.TrimSpace(cfg.GetString(weixinconfig.Token))
	if (a.Account == "") != (a.Token == "") {
		if a.Account == "" {
			return nil, gateway.Stop(errors.New("WeChat Account ID is missing. Fill in Account ID in Weixin settings, or clear Token to link by QR code."))
		}
		return nil, gateway.Stop(errors.New("WeChat Token is missing. Fill in Token in Weixin settings, or clear Account ID to link by QR code."))
	}
	if a.Account == "" && a.Token == "" {
		if data, err := os.ReadFile(a.path("account.json")); err == nil {
			json.Unmarshal(data, &a.credentials)
			a.Account, a.Token = strings.TrimSpace(a.Account), strings.TrimSpace(a.Token)
			if (a.Account == "") != (a.Token == "") {
				a.Account, a.Token = "", ""
			}
		}
	}
	if data, err := os.ReadFile(a.path("contexts.json")); err == nil {
		json.Unmarshal(data, &a.contexts)
	}
	running, stop := context.WithCancel(link.Context())
	a.running, a.stop = running, stop
	if a.Account == "" && a.Token == "" {
		code, address, err := a.code(ctx)
		if err != nil {
			stop()
			return nil, err
		}
		a.tell(address)
		go func() {
			defer close(a.done)
			if !a.await(running, code) {
				close(a.ready)
				return
			}
			close(a.ready)
			a.admitted(running)
		}()
		return a, nil
	}
	if a.Base != "" {
		a.base = strings.TrimRight(a.Base, "/")
	}
	close(a.ready)
	go func() {
		defer close(a.done)
		a.admitted(running)
	}()
	return a, nil
}

// path returns a file path inside the profile's WeChat state directory.
func (a *account) path(name string) string {
	return filepath.Join(a.link.Folder(), name)
}

// tell prompts the user with the QR code URL to link WeChat.
func (a *account) tell(address string) {
	a.link.Tell("To link WeChat, open this URL and scan the QR code with WeChat on your phone, then confirm: " + address)
}

// status holds the standard response status fields from iLink endpoints.
type status struct {
	Ret     int    `json:"ret"`
	Code    int    `json:"errcode"`
	Message string `json:"errmsg"`
	Msg     string `json:"msg"`
}

// over reports whether the response indicates an expired session.
func (s status) over() bool {
	if s.Ret == sessionOver || s.Code == sessionOver {
		return true
	}
	msgText := strings.ToLower(strs.Filled(s.Message, s.Msg))
	return (s.Ret == tooOften || s.Code == tooOften) && (msgText == "unknown error" || msgText == "prepare failed")
}

// many reports whether the response indicates rate limiting.
func (s status) many() bool {
	return (s.Ret == tooOften || s.Code == tooOften) && !s.over()
}

// failed converts a non-zero status into an error.
func (s status) failed() error {
	if s.Ret == 0 && s.Code == 0 {
		return nil
	}
	code := s.Code
	if s.Ret != 0 {
		code = s.Ret
	}
	return fmt.Errorf("WeChat returned %d: %s", code, strs.Filled(s.Message, s.Msg, "no reason given"))
}

// call sends an iLink GET (nil body) or POST request with required auth headers.
func (a *account) call(ctx context.Context, base, endpoint string, body map[string]any, out any, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	header := http.Header{"iLink-App-Id": {appID}, "iLink-App-ClientVersion": {strconv.Itoa(clientVersion)}}
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
		body["base_info"] = map[string]string{"channel_version": channelVersion}
		// iLink requires a random 32-bit base64 UIN header on every POST.
		var noise [4]byte
		rand.Read(noise[:])
		header.Set("X-WECHAT-UIN", base64.StdEncoding.EncodeToString([]byte(strconv.FormatUint(uint64(binary.BigEndian.Uint32(noise[:])), 10))))
		header.Set("AuthorizationType", "ilink_bot_token")
		a.mu.Lock()
		token := a.Token
		a.mu.Unlock()
		if token != "" {
			header.Set("Authorization", "Bearer "+token)
		}
		return wire.JSON(ctx, a.client, method, strings.TrimRight(base, "/")+"/"+endpoint, header, body, out)
	}
	return wire.JSON(ctx, a.client, method, strings.TrimRight(base, "/")+"/"+endpoint, header, nil, out)
}

// code requests a QR linking code and returns the code and its display URL.
func (a *account) code(ctx context.Context) (string, string, error) {
	var asked struct {
		Code    string `json:"qrcode"`
		Address string `json:"qrcode_img_content"`
	}
	if err := a.call(ctx, a.base, "ilink/bot/get_bot_qrcode?bot_type="+botKind, nil, &asked, pollLimit); err != nil {
		return "", "", fmt.Errorf("failed to request WeChat link code: %w", err)
	}
	if asked.Code == "" {
		return "", "", errors.New("WeChat did not return a link code.")
	}
	return asked.Code, strs.Filled(asked.Address, asked.Code), nil
}

// await polls QR status until the user confirms the link or the code expires.
func (a *account) await(ctx context.Context, code string) bool {
	deadline := time.Now().Add(linkLimit)
	base, renewed := a.base, 0
	for time.Now().Before(deadline) && ctx.Err() == nil {
		var state struct {
			Status   string `json:"status"`
			Redirect string `json:"redirect_host"`
			Account  string `json:"ilink_bot_id"`
			Token    string `json:"bot_token"`
			Base     string `json:"baseurl"`
			User     string `json:"ilink_user_id"`
		}
		err := a.call(ctx, base, "ilink/bot/get_qrcode_status?qrcode="+url.QueryEscape(code), nil, &state, pollLimit)
		switch {
		case err != nil:
		case state.Status == "scaned_but_redirect" && state.Redirect != "":
			base = "https://" + state.Redirect
		case state.Status == "expired":
			if renewed++; renewed > mostCodes {
				a.link.Tell("")
				a.link.Lost(errors.New("The WeChat link code expired several times without being scanned. Try again to generate a new one."))
				return false
			}
			fresh, address, err := a.code(ctx)
			if err != nil {
				a.link.Tell("")
				a.link.Lost(err)
				return false
			}
			code = fresh
			a.tell(address)
		case state.Status == "confirmed":
			if state.Account == "" || state.Token == "" {
				a.link.Tell("")
				a.link.Lost(errors.New("WeChat approved the link without returning account credentials. Try again to generate a new code."))
				return false
			}
			a.mu.Lock()
			a.credentials = credentials{Account: state.Account, Token: state.Token, Base: state.Base, User: state.User}
			if state.Base != "" {
				a.base = strings.TrimRight(state.Base, "/")
			}
			data, _ := json.MarshalIndent(a.credentials, "", "  ")
			a.mu.Unlock()
			if err := fsx.Write(a.path("account.json"), data, 0o600); err != nil {
				a.link.Log().Warn().Err(err).Msg("Failed to save WeChat credentials; re-linking will be required next time")
			}
			a.link.Tell("")
			a.link.Log().Info().Str("account", state.Account).Msg("WeChat account linked")
			return true
		}
		if !wire.Sleep(ctx, codePause) {
			return false
		}
	}
	if ctx.Err() == nil {
		a.link.Tell("")
		a.link.Lost(errors.New("The WeChat link code expired before it was scanned. Try again to generate a new one."))
	}
	return false
}

// item represents one element inside an incoming WeChat message.
type item struct {
	Type int `json:"type"`
	Text *struct {
		Text string `json:"text"`
	} `json:"text_item,omitempty"`
	Image *kept `json:"image_item,omitempty"`
	Voice *kept `json:"voice_item,omitempty"`
	File  *kept `json:"file_item,omitempty"`
	Video *kept `json:"video_item,omitempty"`
	Ref   *struct {
		Title string `json:"title"`
		Item  *item  `json:"message_item"`
	} `json:"ref_msg,omitempty"`
}

// kept describes an encrypted media attachment on an incoming message.
type kept struct {
	Media *struct {
		Query string `json:"encrypt_query_param"`
		Key   string `json:"aes_key"`
		URL   string `json:"full_url"`
	} `json:"media"`
	// Image items may include a separate hex-encoded AES key.
	Key  string `json:"aeskey"`
	Name string `json:"file_name"`
	Text string `json:"text"`
}

// message represents an incoming iLink message payload.
type message struct {
	ID      json.Number `json:"message_id"`
	From    string      `json:"from_user_id"`
	To      string      `json:"to_user_id"`
	Type    int         `json:"msg_type"`
	Room    string      `json:"room_id"`
	Chat    string      `json:"chat_room_id"`
	Context string      `json:"context_token"`
	Items   []item      `json:"item_list"`
}

// admitted hands the gateway the messages an earlier connection held once it has admitted this one, and then polls. Held messages
// arrived before anything this connection reads, so polling starts only behind them, and a connection the gateway closes without
// admitting it hands over nothing and leaves them held.
func (a *account) admitted(ctx context.Context) {
	select {
	case <-a.link.Admitted():
		a.redispatch()
	case <-ctx.Done():
		return
	}
	a.poll(ctx)
}

// poll long-polls iLink for updates and persists the sync cursor to disk.
func (a *account) poll(ctx context.Context) {
	cursor := ""
	if data, err := os.ReadFile(a.path("sync")); err == nil {
		cursor = strings.TrimSpace(string(data))
	}
	limit, failed := pollLimit, 0
	for ctx.Err() == nil {
		var got struct {
			status
			Messages []message `json:"msgs"`
			Cursor   string    `json:"get_updates_buf"`
			Wait     int       `json:"longpolling_timeout_ms"`
		}
		err := a.call(ctx, a.base, "ilink/bot/getupdates", map[string]any{"get_updates_buf": cursor}, &got, limit+5*time.Second)
		if ctx.Err() != nil {
			return
		}
		// Empty long-poll timeouts are normal and not an error.
		if errors.Is(err, context.DeadlineExceeded) {
			continue
		}
		if err == nil && got.over() {
			a.link.Log().Warn().Str("pause", strs.Span(sessionPause)).
				Msg("WeChat session expired; pausing account")
			if !wire.Sleep(ctx, sessionPause) {
				return
			}
			continue
		}
		if err == nil {
			err = got.failed()
		}
		if err != nil {
			failed++
			wait := 2 * time.Second
			if failed >= mostFailed {
				wait, failed = 30*time.Second, 0
				a.client.CloseIdleConnections()
			}
			a.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("Failed to poll WeChat for new messages")
			if !wire.Sleep(ctx, wait) {
				return
			}
			continue
		}
		failed = 0
		if got.Wait > 0 {
			limit = time.Duration(got.Wait) * time.Millisecond
		}
		for _, one := range got.Messages {
			a.arrived(one)
		}
		if got.Cursor != "" && got.Cursor != cursor {
			cursor = got.Cursor
			if err := fsx.Write(a.path("sync"), []byte(cursor), 0o600); err != nil {
				a.link.Log().Warn().Err(err).Msg("Failed to save WeChat sync cursor")
			}
		}
	}
}

// arrived converts an incoming iLink message, deduplicates repeats, saves the context token, and passes it to gather.
func (a *account) arrived(m message) {
	a.mu.Lock()
	own := a.Account
	a.mu.Unlock()
	if m.From == "" || m.From == own {
		return
	}
	chat := gateway.Chat{ID: m.From, Kind: gateway.Direct}
	if room := strs.Filled(m.Room, m.Chat); room != "" || m.To != "" && m.To != own && m.Type == 1 {
		chat = gateway.Chat{ID: strs.Filled(room, m.To), Kind: gateway.Group}
	}
	out := gateway.Message{ID: m.ID.String(), Chat: chat, From: gateway.Person{ID: m.From, Name: m.From}, Mentioned: true, Time: time.Now()}
	var words []string
	for _, one := range m.Items {
		text, files := read(one, false)
		if text != "" {
			words = append(words, text)
		}
		out.Files = append(out.Files, files...)
	}
	out.Text = strings.TrimSpace(strings.Join(words, "\n"))
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	sum := sha256.Sum256([]byte(out.Text))
	if out.Text != "" && a.again(m.From+":"+hex.EncodeToString(sum[:8])) {
		return
	}
	if m.Context != "" {
		a.mu.Lock()
		changed := a.contexts[m.From] != m.Context
		a.contexts[m.From] = m.Context
		data, _ := json.Marshal(a.contexts)
		a.mu.Unlock()
		if changed {
			fsx.Write(a.path("contexts.json"), data, 0o600)
		}
	}
	// Prefetch a typing ticket before generating a reply.
	a.mu.Lock()
	ticketed := !a.closed
	if ticketed {
		a.inflight.Add(1)
	}
	a.mu.Unlock()
	if ticketed {
		go func(from string) {
			defer a.inflight.Done()
			a.ticket(a.running, from)
		}(m.From)
	}
	// Fall back to a sender/content hash ID when iLink omits message_id.
	if out.ID == "" {
		out.ID = m.From + ":" + hex.EncodeToString(sum[:8]) + ":" + strconv.Itoa(len(out.Files))
	}
	a.gather(out)
}

// again reports whether key was seen recently for deduplication and records it otherwise.
func (a *account) again(key string) bool {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if at, ok := a.said[key]; ok && now.Sub(at) < sameFor {
		return true
	}
	if len(a.said) >= 1000 {
		for old, at := range a.said {
			if now.Sub(at) >= sameFor {
				delete(a.said, old)
			}
		}
	}
	a.said[key] = now
	return false
}

// gather merges split text parts from the same sender and flushes attachments immediately.
func (a *account) gather(message gateway.Message) {
	key := message.Chat.ID + "\n" + message.From.ID
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	if a.link.Context().Err() != nil {
		a.arrivals++
		waiting := &gathered{message: message, arrival: a.arrivals}
		a.mu.Unlock()
		a.deliver(waiting)
		return
	}
	held := a.gathering[key]
	if len(message.Files) > 0 {
		var pending []*gathered
		if held != nil {
			held.timer.Stop()
			delete(a.gathering, key)
			pending = append(pending, held)
		}
		a.arrivals++
		pending = append(pending, &gathered{message: message, arrival: a.arrivals})
		a.mu.Unlock()
		a.deliverAll(pending)
		return
	}
	if held == nil {
		a.arrivals++
		held = &gathered{message: message, arrival: a.arrivals}
		a.gathering[key] = held
	} else {
		held.timer.Stop()
		held.message.Text = strings.TrimSpace(held.message.Text + "\n" + message.Text)
	}
	wait := gatherFor
	if utf8.RuneCountInString(message.Text) >= cutAt {
		wait = cutFor
	}
	held.timer = time.AfterFunc(wait, func() {
		a.mu.Lock()
		if a.closed || a.gathering[key] != held {
			a.mu.Unlock()
			return
		}
		delete(a.gathering, key)
		a.inflight.Add(1)
		a.mu.Unlock()
		defer a.inflight.Done()
		a.deliver(held)
	})
	a.mu.Unlock()
}

// read extracts text and file attachments from one message item, including any quoted message.
func read(one item, quoted bool) (string, []gateway.File) {
	var files []gateway.File
	add := func(kind, name, mime string, held *kept) {
		if held == nil || held.Media == nil {
			return
		}
		key := held.Media.Key
		// Image items use a 16-byte hex key, whereas other items encode raw bytes in base64.
		if raw, err := hex.DecodeString(held.Key); kind == gateway.Image && err == nil && len(raw) > 0 {
			key = base64.StdEncoding.EncodeToString(raw)
		}
		id, _ := json.Marshal([]string{held.Media.Query, key, held.Media.URL})
		files = append(files, gateway.File{Kind: kind, Name: strs.Filled(held.Name, name), MIME: mime, ID: string(id)})
	}
	text := ""
	switch one.Type {
	case itemText:
		if one.Text != nil {
			text = one.Text.Text
		}
	case itemImage:
		add(gateway.Image, "image.jpg", "image/jpeg", one.Image)
	case itemVoice:
		// WeChat includes speech-to-text when available and omits audio media in that case.
		if one.Voice != nil && one.Voice.Media == nil && one.Voice.Text != "" {
			text = one.Voice.Text
		}
		add(gateway.Voice, "voice.silk", "audio/silk", one.Voice)
	case itemFile:
		name := "document.bin"
		if one.File != nil && one.File.Name != "" {
			name = one.File.Name
		}
		add(gateway.KindOf(name), name, "", one.File)
	case itemVideo:
		add(gateway.Video, "video.mp4", "video/mp4", one.Video)
	}
	if one.Ref != nil && one.Ref.Item != nil && !quoted {
		textPart, more := read(*one.Ref.Item, true)
		files = append(files, more...)
		quotedText := strings.TrimSpace(strings.Join([]string{one.Ref.Title, textPart}, " "))
		if quotedText == "" && len(more) > 0 {
			quotedText = "a file"
		}
		if quotedText != "" {
			text = strings.TrimSpace("[In answer to: " + quotedText + "]\n" + text)
		}
	}
	return text, files
}

// fileKey decodes a 16-byte AES key from base64 raw bytes or base64-encoded hex.
func fileKey(encoded string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, errors.New("Invalid file key encoding.")
	}
	if len(raw) == aes.BlockSize {
		return raw, nil
	}
	if key, err := hex.DecodeString(string(raw)); err == nil && len(key) == aes.BlockSize {
		return key, nil
	}
	return nil, errors.New("Invalid WeChat file key format.")
}

// blocks applies AES-128-ECB encryption or decryption, matching WeChat's file format.
func blocks(key, data []byte, decrypt bool) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil || len(data)%aes.BlockSize != 0 {
		return nil, errors.New("Invalid WeChat file encryption.")
	}
	out := make([]byte, len(data))
	for at := 0; at < len(data); at += aes.BlockSize {
		if decrypt {
			block.Decrypt(out[at:], data[at:])
		} else {
			block.Encrypt(out[at:], data[at:])
		}
	}
	return out, nil
}

// seal encrypts plaintext with PKCS#7 padding for WeChat CDN upload.
func seal(key, plain []byte) []byte {
	padding := aes.BlockSize - len(plain)%aes.BlockSize
	sealed, _ := blocks(key, append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(padding)}, padding)...), false)
	return sealed
}

// Fetch downloads and decrypts a file attached to an incoming WeChat message.
func (a *account) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	var parts []string
	if json.Unmarshal([]byte(file.ID), &parts) != nil || len(parts) != 3 {
		return nil, errors.New("Missing WeChat file location.")
	}
	address := parts[2]
	if parts[0] != "" {
		address = a.cdn + "/download?encrypted_query_param=" + url.QueryEscape(parts[0])
	} else if parsed, err := url.Parse(address); err != nil || parsed.Scheme != "https" && parsed.Scheme != "http" ||
		!slices.Contains(fileHosts, strings.ToLower(parsed.Hostname())) {
		return nil, errors.New("File is stored on a non-WeChat host.")
	}
	body, _, err := a.link.Open(ctx, gateway.File{URL: address})
	if err != nil || parts[1] == "" {
		return body, err
	}
	defer body.Close()
	sealed, err := io.ReadAll(io.LimitReader(body, uploadLimit+aes.BlockSize))
	if err != nil {
		return nil, err
	}
	key, err := fileKey(parts[1])
	if err != nil {
		return nil, err
	}
	plain, err := blocks(key, sealed, true)
	if err != nil || len(plain) == 0 {
		return nil, errors.New("Failed to decrypt file.")
	}
	if padding := int(plain[len(plain)-1]); padding >= 1 && padding <= aes.BlockSize && padding <= len(plain) {
		plain = plain[:len(plain)-padding]
	}
	return io.NopCloser(bytes.NewReader(plain)), nil
}

func (a *account) Identity() gateway.Person {
	a.mu.Lock()
	defer a.mu.Unlock()
	return gateway.Person{ID: a.Account, Name: "WeChat account", Bot: true}
}

func (a *account) Close() error {
	a.stop()
	select {
	case <-a.done:
	case <-time.After(5 * time.Second):
	}
	a.flush()
	a.inflight.Wait()
	return nil
}
