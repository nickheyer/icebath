package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "golang.org/x/image/webp"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Largest file that is sent
const uploadLimit = 50 << 20

// How often Yuanbao is told an answer is being written, which it shows for a few seconds only, how long it goes on being told so once
// nothing asks again, and how long an answer is written with nothing sent before the chat is told it takes a while
const (
	beatEvery = 2 * time.Second
	beatFor   = 30 * time.Second
	slowAfter = 2 * time.Minute
)

// What a chat is told of an answer that takes a while
const slowNotice = "This task is a bit involved, so it takes a while. Still working on it, please hang on."

// How Yuanbao numbers the kinds of picture it knows, and what it numbers the rest
var formats = map[string]int64{"image/jpeg": 1, "image/jpg": 1, "image/gif": 2, "image/png": 3, "image/bmp": 4}

const otherFormat = 255

// Where a bucket of Yuanbao's file store is reached
var storeAddress = func(bucket string) string { return "https://" + bucket + ".cos.accelerate.myqcloud.com" }

// A name written after an at sign, which calls a member of a group
var called = regexp.MustCompile(`(^|\s)@(\S+)`)

// Wraps a refusal of Yuanbao's, which no later try mends, so the host gives the message up
func settled(err error) error {
	if _, refused := errors.AsType[*refusal](err); refused {
		return gateway.Refuse(err)
	}
	return err
}

// Posts one body into the chat and gives the id the request went under, as Yuanbao names no id of what was posted
func (b *bot) post(ctx context.Context, chat gateway.Chat, body []element, reply string) (string, error) {
	id, _ := b.self()
	asked := strs.Random(24)
	var data message
	command := "send_c2c_message"
	if code, grouped := strings.CutPrefix(chat.ID, group); grouped {
		command = "send_group_message"
		data = message{}.text(1, asked).text(2, code).text(3, id)
		for _, part := range body {
			data = data.nested(6, part.encode())
		}
		data = data.text(7, reply)
	} else {
		data = message{}.text(1, asked).text(2, chat.ID).text(3, id)
		for _, part := range body {
			data = data.nested(5, part.encode())
		}
		// A message to a member of a group the bot does not chat with alone yet names the group it knows them from
		if chat.Scope != "" {
			data = data.text(6, chat.Scope)
		}
	}
	got, err := b.request(ctx, head{Type: asRequest, Command: command, ID: asked, Module: proxy}, data)
	if err != nil {
		return "", err
	}
	answer, _ := parse(got.data)
	if got.head.Status != 0 {
		return "", settled(&refusal{code: got.head.Status, said: answer.text(2)})
	}
	if code := answer.number(1); code != 0 {
		return "", settled(&refusal{code: code, said: answer.text(2)})
	}
	return asked, nil
}

// The text as the parts of a body: in a group, the words that call a person the host knows the text calls become a part that calls
// them by their id, each name written after an at sign that is a member's, what the group calls them or what they call themselves,
// becomes a part that calls that member by the name written, and the rest stays text
func (b *bot) worded(ctx context.Context, chat gateway.Chat, text string, mentions []gateway.Mention) []element {
	code, grouped := strings.CutPrefix(chat.ID, group)
	if !grouped {
		return []element{{Type: textPart, Content: content{Text: text}}}
	}
	var out []element
	for {
		at, who := -1, gateway.Mention{}
		for _, one := range mentions {
			if one.Text == "" || one.Person.ID == "" {
				continue
			}
			if found := strings.Index(text, one.Text); found >= 0 && (at < 0 || found < at) {
				at, who = found, one
			}
		}
		if at < 0 {
			break
		}
		out = append(out, b.named(ctx, code, text[:at])...)
		out = append(out, calling(who.Person.ID, who.Text))
		text = text[at+len(who.Text):]
	}
	if out = append(out, b.named(ctx, code, text)...); len(out) == 0 {
		return []element{{Type: textPart, Content: content{Text: text}}}
	}
	return out
}

// A part of a body that calls a member of a group by their id, with the words that call them
func calling(id, words string) element {
	named, _ := json.Marshal(map[string]any{"elem_type": mention, "text": words, "user_id": id})
	return element{Type: customPart, Content: content{Data: string(named)}}
}

// A piece of text of a group as the parts of a body: each name written after an at sign that is a member's, what the group calls them
// or what they call themselves, becomes a part that calls that member by the name written, and the rest stays text. None for text of
// nothing but space
func (b *bot) named(ctx context.Context, code, text string) []element {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	plain := []element{{Type: textPart, Content: content{Text: text}}}
	if !strings.Contains(text, "@") {
		return plain
	}
	names := map[string]member{}
	for _, one := range b.members(ctx, code) {
		if one.ID == "" {
			continue
		}
		for _, name := range []string{one.Name, one.Nick} {
			if _, taken := names[strings.ToLower(name)]; name != "" && !taken {
				names[strings.ToLower(name)] = member{ID: one.ID, Name: name}
			}
		}
	}
	if len(names) == 0 {
		return plain
	}
	var out []element
	last := 0
	for _, at := range called.FindAllStringSubmatchIndex(text, -1) {
		who, known := names[strings.ToLower(text[at[4]:at[5]])]
		if !known {
			continue
		}
		start := at[4] - 1
		if before := strings.TrimSpace(text[last:start]); before != "" {
			out = append(out, element{Type: textPart, Content: content{Text: before}})
		}
		out = append(out, calling(who.ID, "@"+who.Name))
		last = at[5]
	}
	if len(out) == 0 {
		return plain
	}
	if rest := strings.TrimSpace(text[last:]); rest != "" {
		out = append(out, element{Type: textPart, Content: content{Text: rest}})
	}
	return out
}

// Posts the message: its text, then each file by its kind, the first of them as the answer to the message named, and tells Yuanbao the
// answer is done
func (b *bot) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	b.hush(chat)
	var sent gateway.Sent
	reply := out.Reply
	if out.Text != "" {
		id, err := b.post(ctx, chat, b.worded(ctx, chat, out.Text, out.Mentions), reply)
		if err != nil {
			return sent, err
		}
		sent.IDs, reply = append(sent.IDs, id), ""
	}
	for _, file := range out.Files {
		body, err := b.shown(ctx, file)
		if err != nil {
			return sent, err
		}
		if file.Caption != "" {
			body = append(body, element{Type: textPart, Content: content{Text: file.Caption}})
		}
		id, err := b.post(ctx, chat, body, reply)
		if err != nil {
			return sent, err
		}
		sent.IDs, reply = append(sent.IDs, id), ""
	}
	b.beat(chat, written)
	return sent, nil
}

// The body that shows a file: one of Yuanbao's own stickers by its name or number, a picture, or a file to download, the bytes of the
// last two kept in Yuanbao's store first
func (b *bot) shown(ctx context.Context, file gateway.File) ([]element, error) {
	if file.Kind == gateway.Sticker && file.Path == "" && file.URL == "" {
		found, ok := StickerOf(strs.Filled(file.ID, file.Name))
		if !ok {
			return nil, gateway.Refuse(fmt.Errorf("Yuanbao has no sticker called %q.", strs.Filled(file.ID, file.Name)))
		}
		return []element{found.element()}, nil
	}
	source, size, err := b.link.Open(ctx, file)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	if size > uploadLimit {
		return nil, gateway.Refuse(fmt.Errorf("The file is %s, more than the %s that is sent to Yuanbao.", strs.Size(float64(size)),
			strs.Size(uploadLimit)))
	}
	data, err := io.ReadAll(io.LimitReader(source, uploadLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > uploadLimit {
		return nil, gateway.Refuse(fmt.Errorf("The file is more than the %s that is sent to Yuanbao.", strs.Size(uploadLimit)))
	}
	if len(data) == 0 {
		return nil, gateway.Refuse(errors.New("The file is empty, and Yuanbao does not accept empty files."))
	}
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	kind := strs.Filled(file.MIME, mime.TypeByExtension(strings.ToLower(filepath.Ext(name))))
	kind, _, _ = strings.Cut(kind, ";")
	pictured := file.Kind == gateway.Image || file.Kind == gateway.Animation || file.Kind == gateway.Sticker
	if pictured && !strings.HasPrefix(kind, "image/") {
		kind = http.DetectContentType(data)
	}
	address, err := b.store(ctx, data, name, kind)
	if err != nil {
		return nil, err
	}
	sum := md5.Sum(data)
	uuid := hex.EncodeToString(sum[:])
	if !pictured {
		return []element{{Type: filePart, Content: content{UUID: uuid, Name: name, Size: int64(len(data)), URL: address}}}, nil
	}
	format, known := formats[strings.ToLower(kind)]
	if !known {
		format = otherFormat
	}
	shown := picture{Type: 1, Size: int64(len(data)), URL: address}
	if frame, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		shown.Width, shown.Height = int64(frame.Width), int64(frame.Height)
	}
	return []element{{Type: imagePart, Content: content{UUID: uuid, Format: format, Images: []picture{shown}}}}, nil
}

// Keeps a file in Yuanbao's store and gives the address it is shown from: Yuanbao hands out a place and a key good for one upload,
// which the bytes are put to under a signature made of that key
func (b *bot) store(ctx context.Context, data []byte, name, kind string) (string, error) {
	raw := make([]byte, 16)
	rand.Read(raw)
	var answer struct {
		Code    int             `json:"code"`
		Message string          `json:"msg"`
		Data    json.RawMessage `json:"data"`
		place
	}
	for try := 0; ; try++ {
		header, err := b.credentials(ctx, "web")
		if err != nil {
			return "", err
		}
		calling, cancel := context.WithTimeout(ctx, callLimit)
		err = wire.JSON(calling, b.client, http.MethodPost, b.api+"/api/resource/genUploadInfo", header, map[string]string{"fileName": name,
			"fileId": hex.EncodeToString(raw), "docFrom": "localDoc", "docOpenId": ""}, &answer)
		cancel()
		if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status == http.StatusUnauthorized && try == 0 {
			b.token.Drop()
			continue
		}
		if err != nil {
			return "", fmt.Errorf("Yuanbao could not be asked for a place to keep the file: %w", err)
		}
		break
	}
	if answer.Code != 0 {
		return "", gateway.Refuse(fmt.Errorf("Yuanbao gave no place to keep the file: %s.", strs.Filled(answer.Message,
			fmt.Sprintf("code %d", answer.Code))))
	}
	where := answer.place
	if len(answer.Data) > 0 && string(answer.Data) != "null" {
		where = place{}
		json.Unmarshal(answer.Data, &where)
	}
	if where.Bucket == "" || where.Key == "" || where.SecretID == "" || where.SecretKey == "" {
		return "", errors.New("Yuanbao named no place to keep the file.")
	}
	base, err := url.Parse(storeAddress(where.Bucket))
	if err != nil {
		return "", err
	}
	path := "/" + strings.TrimLeft(escaped(where.Key), "/")
	// A file of no known kind is stored as bytes, a picture's kind having been read off its bytes
	if !strings.Contains(kind, "/") {
		kind = "application/octet-stream"
	}
	now := time.Now().Unix()
	start, life := now, int64(3600)
	if began, err := where.Start.Int64(); err == nil && began > 0 {
		start = began
	}
	if ends, err := where.Expires.Int64(); err == nil && ends > now {
		life = ends - now
	}
	putting, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(putting, http.MethodPut, base.String()+path, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	request.Header.Set("Authorization", storeSignature(http.MethodPut, path, [][2]string{{"host", base.Host}, {"content-type", kind},
		{"x-cos-security-token", where.Token}}, where.SecretID, where.SecretKey, start, life))
	request.Header.Set("Content-Type", kind)
	request.Header.Set("x-cos-security-token", where.Token)
	if err := wire.Do(b.client, request, nil); err != nil {
		return "", fmt.Errorf("The file could not be put where Yuanbao keeps it: %w", err)
	}
	return strs.Filled(where.Shown, base.String()+path), nil
}

// Where Yuanbao's store takes one file, and the key that is good for putting it there
type place struct {
	Bucket    string `json:"bucketName"`
	Key       string `json:"location"`
	SecretID  string `json:"encryptTmpSecretId"`
	SecretKey string `json:"encryptTmpSecretKey"`
	Token     string `json:"encryptToken"`
	// When the key starts and stops being good, in seconds since 1970
	Start   json.Number `json:"startTime"`
	Expires json.Number `json:"expiredTime"`
	Shown   string      `json:"resourceUrl"`
}

// A path or a header's value as Tencent's storage reads it in a signature: everything but letters, digits and a few marks as percent
// and two hex digits, the slashes of a path kept
func escaped(text string) string {
	var out strings.Builder
	for _, c := range []byte(text) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~', c == '/':
			out.WriteByte(c)
		default:
			fmt.Fprintf(&out, "%%%02X", c)
		}
	}
	return out.String()
}

// The text signed with the key the way the store's signature signs, in hex
func sha1Hex(key, text string) string {
	mac := hmac.New(sha1.New, []byte(key))
	mac.Write([]byte(text))
	return hex.EncodeToString(mac.Sum(nil))
}

// Signs a request to Yuanbao's file store the way Tencent's object storage reads it: the method, the path and the headers named are
// hashed, and the hash is signed with a key made of the secret and the time the signature is good for
func storeSignature(method, path string, headers [][2]string, id, secret string, start, life int64) string {
	span := strconv.FormatInt(start, 10) + ";" + strconv.FormatInt(start+life, 10)
	pairs := make([][2]string, len(headers))
	for i, header := range headers {
		pairs[i] = [2]string{strings.ToLower(header[0]), strings.ReplaceAll(escaped(header[1]), "/", "%2F")}
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i][0] < pairs[j][0] })
	names, values := make([]string, len(pairs)), make([]string, len(pairs))
	for i, pair := range pairs {
		names[i], values[i] = pair[0], pair[0]+"="+pair[1]
	}
	digest := sha1.Sum([]byte(strings.Join([]string{strings.ToLower(method), path, "", strings.Join(values, "&"), ""}, "\n")))
	signed := sha1Hex(sha1Hex(secret, span), strings.Join([]string{"sha1", span, hex.EncodeToString(digest[:]), ""}, "\n"))
	return fmt.Sprintf("q-sign-algorithm=sha1&q-ak=%s&q-sign-time=%s&q-key-time=%s&q-header-list=%s&q-url-param-list=&q-signature=%s",
		id, span, span, strings.Join(names, ";"), signed)
}

// Tells Yuanbao how an answer in the chat stands, which it shows the people there
func (b *bot) beat(chat gateway.Chat, state int64) error {
	id, _ := b.self()
	if id == "" {
		return nil
	}
	command, data := "send_private_heartbeat", message{}.text(1, id).text(2, chat.ID).number(3, state)
	if code, grouped := strings.CutPrefix(chat.ID, group); grouped {
		command, data = "send_group_heartbeat", message{}.text(1, id).text(3, code).number(4, time.Now().UnixMilli()).number(5, state)
	}
	return b.send(frame(head{Type: asRequest, Command: command, Seq: next(), ID: strs.Random(24), Module: proxy}, data))
}

// Shows that an answer is being written: Yuanbao is told so now and every little while after, as it shows it for a few seconds only,
// until the answer is sent or the reply ends
func (b *bot) Typing(ctx context.Context, chat gateway.Chat) error {
	b.mu.Lock()
	held, going := b.beating[chat.ID]
	if !going {
		held = &beating{}
		b.beating[chat.ID] = held
	}
	held.asked = time.Now()
	b.mu.Unlock()
	if going {
		return nil
	}
	go b.beats(ctx, chat, held)
	return b.beat(chat, writing)
}

// Tells Yuanbao every little while that the answer in the chat is still being written, and the chat once the answer took long with
// nothing sent. It ends once the answer is sent, and once the reply ended or nothing asked for a while, which Yuanbao is told as the
// answer being done
func (b *bot) beats(ctx context.Context, chat gateway.Chat, held *beating) {
	tick := time.NewTicker(beatEvery)
	defer tick.Stop()
	slow := time.NewTimer(slowAfter)
	defer slow.Stop()
	for {
		ended, late := false, false
		select {
		case <-b.done:
			return
		case <-ctx.Done():
			ended = true
		case <-slow.C:
			late = true
		case <-tick.C:
		}
		b.mu.Lock()
		current := b.beating[chat.ID] == held
		ended = ended || time.Since(held.asked) > beatFor
		if current && ended {
			delete(b.beating, chat.ID)
		}
		b.mu.Unlock()
		switch {
		case !current:
			return
		case ended:
			b.beat(chat, written)
			return
		case late:
			if _, err := b.post(ctx, chat, []element{{Type: textPart, Content: content{Text: slowNotice}}}, ""); err != nil {
				b.link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("The chat could not be told that its answer takes a while")
			}
		default:
			b.beat(chat, writing)
		}
	}
}

// Stops telling Yuanbao that the answer in the chat is being written, as it is being sent
func (b *bot) hush(chat gateway.Chat) {
	b.mu.Lock()
	delete(b.beating, chat.ID)
	b.mu.Unlock()
}
