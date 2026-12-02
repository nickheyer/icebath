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
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	weixinconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/weixin/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most a message holds
const messageLimit = 2000

// What the iLink service knows this program as
const (
	appID          = "bot"
	channelVersion = "2.2.0"
	clientVersion  = 2<<16 | 2<<8
	// Kind of account a code is asked for
	botKind = "3"
)

// How long one ask for new messages waits, how long any other call may take, and how long the code that links an account is waited on
const (
	pollLimit  = 35 * time.Second
	callLimit  = 15 * time.Second
	linkLimit  = 8 * time.Minute
	codePause  = time.Second
	mostCodes  = 3
	mostFailed = 3
)

// Codes the service answers with: for an account whose session ran out, and for one asked too often
const (
	sessionOver = -14
	tooOften    = -2
)

// How long the account is left alone after its session ran out
const sessionPause = 10 * time.Minute

// How long a person's words wait for more of theirs, and how long after a part of so many characters, at which the service cut a
// longer message; how long what a person wrote is remembered, so a copy the service hands out again is not answered
const (
	gatherFor = 300 * time.Millisecond
	cutFor    = time.Second
	cutAt     = 1800
	sameFor   = 5 * time.Minute
)

// How long a ticket that shows an answer is being written is good for
const ticketFor = 10 * time.Minute

// Kinds of item a message holds, kinds of file the service keeps, and what marks a message as the account's own and as whole
const (
	itemText, itemImage, itemVoice, itemFile, itemVideo = 1, 2, 3, 4, 5
	keptImage, keptVideo, keptFile, keptVoice           = 1, 2, 3, 4
	fromBot, whole                                      = 2, 2
)

// Hosts files may be fetched from by their whole address
var fileHosts = map[string]bool{"novac2c.cdn.weixin.qq.com": true, "ilinkai.weixin.qq.com": true, "wx.qlogo.cn": true,
	"thirdwx.qlogo.cn": true, "res.wx.qq.com": true, "mmbiz.qpic.cn": true, "mmbiz.qlogo.cn": true}

const hint = "You are on WeChat. Markdown is shown, so use it where it helps, but keep replies compact and conversational, as people " +
	"read them on a phone. To send a file, put MEDIA:/absolute/path on a line of its own: images and videos show in the chat and other " +
	"files arrive as documents."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:   weixinconfig.Name,
		Title:  "Weixin",
		About:  "A WeChat account linked by a scanned code",
		Limit:  messageLimit,
		Render: render,
		Hint:   hint,
		Access: weixinconfig.Shape,
		// An account needs nothing set: it is linked by a code once the app is turned on
		Ready:   func(*config.Config) bool { return true },
		Connect: connect,
	})
}

// What a linked account is known by
type credentials struct {
	Account string `json:"account_id"`
	Token   string `json:"token"`
	Base    string `json:"base_url,omitempty"`
	User    string `json:"user_id,omitempty"`
}

// A ticket that shows a person an answer is being written, and when the service gave it
type ticket struct {
	value string
	at    time.Time
}

// Words of one person in one chat that are still being gathered into one message
type gathered struct {
	message gateway.Message
	timer   *time.Timer
}

// A profile's WeChat account
type account struct {
	link      *gateway.Link
	base, cdn string
	client    *http.Client
	// How replies go out, as the settings have them: each line apart, the wait between the messages to a chat, how many more times a
	// message that failed is tried and the wait before the first of those tries, and how many refusals for sending too much within how
	// long pause all sending for how long
	apart                   bool
	gap, retryGap           time.Duration
	retries, limitCount     int
	limitWindow, limitPause time.Duration

	// One message goes out at a time; when the last went to each chat
	sending sync.Mutex
	posted  map[string]time.Time

	mu sync.Mutex
	credentials
	// What each person's last message carried, which an answer to them goes out with, kept in the profile's folder
	contexts map[string]string
	// What showing that an answer is being written takes for each person
	tickets map[string]ticket
	// What each person wrote lately, by the person and a sum of the words, and when
	said map[string]time.Time
	// Words still being gathered, by the chat and the person
	gathering map[string]*gathered
	// When the service lately said too much was sent, and until when all sending pauses for it
	limited []time.Time
	paused  time.Time
	stop    context.CancelFunc
	done    chan struct{}
}

// Takes the account the settings name or the one that was linked here before, else asks for a code to link one and tells the person
// to scan it, and then keeps asking for what people write
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	a := &account{link: link, client: link.Client(0), posted: map[string]time.Time{}, contexts: map[string]string{},
		tickets: map[string]ticket{}, said: map[string]time.Time{}, gathering: map[string]*gathered{}, done: make(chan struct{})}
	a.base = strings.TrimRight(strs.Filled(cfg.GetString(weixinconfig.BaseURL), weixinconfig.DefaultBaseURL), "/")
	a.cdn = strings.TrimRight(strs.Filled(cfg.GetString(weixinconfig.CDNURL), weixinconfig.DefaultCDNURL), "/")
	a.apart, a.gap, a.retryGap = cfg.GetBool(weixinconfig.SplitLines), cfg.GetDuration(weixinconfig.PartGap), cfg.GetDuration(weixinconfig.RetryGap)
	a.retries, a.limitCount = max(cfg.GetInt(weixinconfig.Retries), 0), max(cfg.GetInt(weixinconfig.LimitCount), 1)
	a.limitWindow, a.limitPause = cfg.GetDuration(weixinconfig.LimitWindow), cfg.GetDuration(weixinconfig.LimitPause)
	if err := os.MkdirAll(link.Folder(), 0o700); err != nil {
		return nil, err
	}
	a.Account, a.Token = strings.TrimSpace(cfg.GetString(weixinconfig.AccountID)), strings.TrimSpace(cfg.GetString(weixinconfig.Token))
	if a.Account == "" || a.Token == "" {
		if data, err := os.ReadFile(a.path("account.json")); err == nil {
			json.Unmarshal(data, &a.credentials)
		}
	}
	if data, err := os.ReadFile(a.path("contexts.json")); err == nil {
		json.Unmarshal(data, &a.contexts)
	}
	running, stop := context.WithCancel(link.Context())
	a.stop = stop
	if a.Account == "" || a.Token == "" {
		code, address, err := a.code(ctx)
		if err != nil {
			stop()
			return nil, err
		}
		a.tell(address)
		go func() {
			defer close(a.done)
			if a.await(running, code) {
				a.poll(running)
			}
		}()
		return a, nil
	}
	if a.Base != "" {
		a.base = strings.TrimRight(a.Base, "/")
	}
	go func() {
		defer close(a.done)
		a.poll(running)
	}()
	return a, nil
}

// A file of the profile's folder the account keeps something in
func (a *account) path(name string) string {
	return filepath.Join(a.link.Folder(), name)
}

// Tells the person where the code that links the account is shown
func (a *account) tell(address string) {
	a.link.Tell("To link WeChat, open this address and scan the code it shows with WeChat on your phone, then allow it there: " + address)
}

// What every answer of the service says of how the call went
type status struct {
	Ret     int    `json:"ret"`
	Code    int    `json:"errcode"`
	Message string `json:"errmsg"`
	Msg     string `json:"msg"`
}

// Whether the answer says the account's session ran out, which the service also says in the words of an unknown failure
func (s status) over() bool {
	if s.Ret == sessionOver || s.Code == sessionOver {
		return true
	}
	said := strings.ToLower(strs.Filled(s.Message, s.Msg))
	return (s.Ret == tooOften || s.Code == tooOften) && (said == "unknown error" || said == "prepare failed")
}

// Whether the answer says too much was sent
func (s status) many() bool {
	return (s.Ret == tooOften || s.Code == tooOften) && !s.over()
}

// What the answer says went wrong, nil for a success
func (s status) failed() error {
	if s.Ret == 0 && s.Code == 0 {
		return nil
	}
	code := s.Code
	if s.Ret != 0 {
		code = s.Ret
	}
	return fmt.Errorf("WeChat answered %d: %s", code, strs.Filled(s.Message, s.Msg, "no reason given"))
}

// Calls the service: a body is posted with what the service asks every post to carry, and none makes the call an ask
func (a *account) call(ctx context.Context, base, endpoint string, body map[string]any, out any, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	header := http.Header{"iLink-App-Id": {appID}, "iLink-App-ClientVersion": {strconv.Itoa(clientVersion)}}
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
		body["base_info"] = map[string]string{"channel_version": channelVersion}
		// The service asks for a number of no meaning with every post, a new one each time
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

// Asks the service for a code that links an account, and gives the code with the address that shows it
func (a *account) code(ctx context.Context) (string, string, error) {
	var asked struct {
		Code    string `json:"qrcode"`
		Address string `json:"qrcode_img_content"`
	}
	if err := a.call(ctx, a.base, "ilink/bot/get_bot_qrcode?bot_type="+botKind, nil, &asked, pollLimit); err != nil {
		return "", "", fmt.Errorf("WeChat could not be asked for a code to link the account with: %w", err)
	}
	if asked.Code == "" {
		return "", "", errors.New("WeChat gave no code to link the account with.")
	}
	return asked.Code, strs.Filled(asked.Address, asked.Code), nil
}

// Waits for the person to scan the code and allow the link, and keeps what the account is known by; false when the connection ended
// or nobody scanned in time, which ends the connection so the next try asks for a new code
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
				a.link.Lost(errors.New("The code that links WeChat ran out several times without being scanned. A new one comes with the next try."))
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
				a.link.Lost(errors.New("WeChat allowed the link and did not say what the account is known by. A new code comes with the next try."))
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
				a.link.Log().Warn().Err(err).Msg("The linked WeChat account could not be kept, so it is linked anew next time")
			}
			a.link.Tell("")
			a.link.Log().Info().Str("account", state.Account).Msg("The WeChat account is linked")
			return true
		}
		if !wire.Sleep(ctx, codePause) {
			return false
		}
	}
	if ctx.Err() == nil {
		a.link.Tell("")
		a.link.Lost(errors.New("The code that links WeChat was not scanned in time. A new one comes with the next try."))
	}
	return false
}

// One thing a message holds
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

// A file a message holds, kept encrypted by the service
type kept struct {
	Media *struct {
		Query string `json:"encrypt_query_param"`
		Key   string `json:"aes_key"`
		URL   string `json:"full_url"`
	} `json:"media"`
	// The key of an image, where its message carries one of its own
	Key  string `json:"aeskey"`
	Name string `json:"file_name"`
	Text string `json:"text"`
}

// A message as the service tells of it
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

// Asks the service for what people wrote, over and over until the connection ends, each ask waiting for something to arrive. Where the
// last ask left off is kept in the profile's folder, so what came while nothing ran is read once it does. After several failures in a
// row the connections to the service are made anew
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
		// An ask that waited its whole time with nothing to hear is no failure
		if errors.Is(err, context.DeadlineExceeded) {
			continue
		}
		if err == nil && got.over() {
			a.link.Log().Warn().Str("pause", strs.Span(sessionPause)).
				Msg("The session of the WeChat account ran out, so the account is left alone for a while")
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
			a.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("WeChat could not be asked for new messages")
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
				a.link.Log().Warn().Err(err).Msg("Where WeChat's messages were read up to could not be kept")
			}
		}
	}
}

// Hands a message a person wrote to the host, and keeps what an answer to them goes out with. A message that says what the same person
// said a little before is a copy the service handed out again, and is left out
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
	// The ticket that shows the person an answer is being written is had before the answer is
	go a.ticket(a.link.Context(), m.From)
	// A message the service gave no id is told apart by who wrote it and what it says
	if out.ID == "" {
		out.ID = m.From + ":" + hex.EncodeToString(sum[:8]) + ":" + strconv.Itoa(len(out.Files))
	}
	a.gather(out)
}

// Whether the person said what the key sums up within a little while before, and remembers that they said it now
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

// Hands a message to the host once no more words of the same person's came in the chat for a while: the service hands a long message
// out in parts, which are taken as one, their words joined in order. A message with files goes at once, after the words that waited
// before it
func (a *account) gather(message gateway.Message) {
	key := message.Chat.ID + "\n" + message.From.ID
	a.mu.Lock()
	held := a.gathering[key]
	if len(message.Files) > 0 {
		if held != nil {
			held.timer.Stop()
			delete(a.gathering, key)
		}
		a.mu.Unlock()
		if held != nil {
			a.link.Receive(held.message)
		}
		a.link.Receive(message)
		return
	}
	if held == nil {
		held = &gathered{message: message}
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
		if a.gathering[key] != held {
			a.mu.Unlock()
			return
		}
		delete(a.gathering, key)
		a.mu.Unlock()
		a.link.Receive(held.message)
	})
	a.mu.Unlock()
}

// Reads one item of a message into text and the files it carries, with what it answers before it
func read(one item, quoted bool) (string, []gateway.File) {
	var files []gateway.File
	add := func(kind, name, mime string, held *kept) {
		if held == nil || held.Media == nil {
			return
		}
		key := held.Media.Key
		// An image's own key comes as sixteen bytes written in hex, where every other key is those bytes in base64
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
		// WeChat writes down what it heard in a voice message, and hands over the sound only where it did not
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
		answered, more := read(*one.Ref.Item, true)
		files = append(files, more...)
		said := strings.TrimSpace(strings.Join([]string{one.Ref.Title, answered}, " "))
		if said == "" && len(more) > 0 {
			said = "a file"
		}
		if said != "" {
			text = strings.TrimSpace("[In answer to: " + said + "]\n" + text)
		}
	}
	return text, files
}

// The key a file is encrypted with, which comes as sixteen bytes or as those bytes written in hex
func fileKey(encoded string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, errors.New("The key of the file can't be read.")
	}
	if len(raw) == aes.BlockSize {
		return raw, nil
	}
	if key, err := hex.DecodeString(string(raw)); err == nil && len(key) == aes.BlockSize {
		return key, nil
	}
	return nil, errors.New("The key of the file is of no kind WeChat uses.")
}

// Encrypts or decrypts whole blocks one by one, which is how the service keeps files
func blocks(key, data []byte, decrypt bool) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil || len(data)%aes.BlockSize != 0 {
		return nil, errors.New("The file is not encrypted the way WeChat does.")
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

// Encrypts a file for the service, padded to whole blocks
func seal(key, plain []byte) []byte {
	padding := aes.BlockSize - len(plain)%aes.BlockSize
	sealed, _ := blocks(key, append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(padding)}, padding)...), false)
	return sealed
}

// Reads the bytes of a file a person sent: fetched from where the service keeps it, and decrypted with the key its message carried
func (a *account) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	var parts []string
	if json.Unmarshal([]byte(file.ID), &parts) != nil || len(parts) != 3 {
		return nil, errors.New("WeChat gave no way to read the file.")
	}
	address := parts[2]
	if parts[0] != "" {
		address = a.cdn + "/download?encrypted_query_param=" + url.QueryEscape(parts[0])
	} else if parsed, err := url.Parse(address); err != nil || parsed.Scheme != "https" && parsed.Scheme != "http" ||
		!fileHosts[strings.ToLower(parsed.Hostname())] {
		return nil, errors.New("The file is kept somewhere that is not WeChat's.")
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
		return nil, errors.New("The file could not be decrypted.")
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
	a.mu.Lock()
	for _, held := range a.gathering {
		held.timer.Stop()
	}
	a.mu.Unlock()
	return nil
}
