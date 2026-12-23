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
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/internal/images"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum file upload size for Yuanbao.
const uploadLimit = 50 << 20

// Typing heartbeat interval, idle timeout, and slow-reply notification delay.
const (
	beatEvery = 2 * time.Second
	beatFor   = 30 * time.Second
	slowAfter = 2 * time.Minute
)

// Notice sent to chat when a response takes longer than slowAfter.
const slowNotice = "This task is a bit involved, so it takes a while. Still working on it, please hang on."

// formats returns the map from image MIME types to Yuanbao image format codes. otherFormat is the fallback value.
var formats = sync.OnceValue(func() map[string]int64 {
	return map[string]int64{"image/jpeg": 1, "image/jpg": 1, "image/gif": 2, "image/png": 3, "image/bmp": 4}
})

const otherFormat = 255

// COS bucket endpoint builder (overridden in tests).
var storeAddress = func(bucket string) string { return "https://" + bucket + ".cos.accelerate.myqcloud.com" }

// Matches @mention tokens in outgoing group text.
var called = lazyRegexp(`(^|\s)@(\S+)`)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// settled marks Yuanbao application-level refusals as permanent via gateway.Refuse.
func settled(err error) error {
	if _, refused := errors.AsType[*refusal](err); refused {
		return gateway.RefuseReason(err)
	}
	return err
}

// post sends one message payload to a Yuanbao direct or group chat and returns the request ID.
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
		// Include the shared group code when starting a direct message with a group member.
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

// worded converts outgoing text and structured mentions into TIM text and custom mention elements for group chats.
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

// calling builds a TIMCustomElem mention element for a group member.
func calling(id, words string) element {
	named, _ := json.Marshal(map[string]any{"elem_type": mention, "text": words, "user_id": id})
	return element{Type: customPart, Content: content{Data: string(named)}}
}

// named converts @username references matching group members into structured mention elements.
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
	for _, at := range called().FindAllStringSubmatchIndex(text, -1) {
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

// Send delivers outgoing text and media attachments, then ends the typing indicator.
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

// shown builds the TIM element for a built-in sticker or uploads an image/file attachment to Yuanbao COS storage.
func (b *bot) shown(ctx context.Context, file gateway.File) ([]element, error) {
	if file.Kind == gateway.Sticker && file.Path == "" && file.URL == "" {
		found, ok := StickerOf(strs.Filled(file.ID, file.Name))
		if !ok {
			return nil, gateway.Refuse(fmt.Errorf("Yuanbao sticker %q not found.", strs.Filled(file.ID, file.Name)))
		}
		return []element{found.element()}, nil
	}
	source, size, err := b.link.Open(ctx, file)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	if size > uploadLimit {
		return nil, gateway.Refuse(fmt.Errorf("File is %s, exceeding Yuanbao's %s limit.", strs.Size(float64(size)),
			strs.Size(uploadLimit)))
	}
	data, err := io.ReadAll(io.LimitReader(source, uploadLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > uploadLimit {
		return nil, gateway.Refuse(fmt.Errorf("File exceeds Yuanbao's %s limit.", strs.Size(uploadLimit)))
	}
	if len(data) == 0 {
		return nil, gateway.Refuse(errors.New("Cannot send an empty file to Yuanbao."))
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
	format, known := formats()[strings.ToLower(kind)]
	if !known {
		format = otherFormat
	}
	shown := picture{Type: 1, Size: int64(len(data)), URL: address}
	// Dimensions come from the header through the guarded images reader, which contains a decoder that panics on malformed boxes.
	if width, height, err := images.Size(data, ""); err == nil {
		shown.Width, shown.Height = int64(width), int64(height)
	}
	return []element{{Type: imagePart, Content: content{UUID: uuid, Format: format, Images: []picture{shown}}}}, nil
}

// store requests temporary COS upload credentials from Yuanbao and uploads the file with a signed PUT request.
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
			return "", fmt.Errorf("failed to request Yuanbao upload credentials: %w", err)
		}
		break
	}
	if answer.Code != 0 {
		return "", gateway.Refuse(fmt.Errorf("Yuanbao rejected upload request: %s.", strs.Filled(answer.Message,
			fmt.Sprintf("code %d", answer.Code))))
	}
	where := answer.place
	if len(answer.Data) > 0 && string(answer.Data) != "null" {
		where = place{}
		json.Unmarshal(answer.Data, &where)
	}
	if where.Bucket == "" || where.Key == "" || where.SecretID == "" || where.SecretKey == "" {
		return "", errors.New("Yuanbao returned incomplete upload credentials.")
	}
	base, err := url.Parse(storeAddress(where.Bucket))
	if err != nil {
		return "", err
	}
	path := "/" + strings.TrimLeft(escaped(where.Key), "/")
	// Fall back to octet-stream when MIME detection yielded no type/subtype.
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
		return "", fmt.Errorf("failed to upload file to Yuanbao storage: %w", err)
	}
	return strs.Filled(where.Shown, base.String()+path), nil
}

// place holds temporary Tencent COS upload credentials returned by genUploadInfo.
type place struct {
	Bucket    string `json:"bucketName"`
	Key       string `json:"location"`
	SecretID  string `json:"encryptTmpSecretId"`
	SecretKey string `json:"encryptTmpSecretKey"`
	Token     string `json:"encryptToken"`
	// Unix timestamps in seconds.
	Start   json.Number `json:"startTime"`
	Expires json.Number `json:"expiredTime"`
	Shown   string      `json:"resourceUrl"`
}

// escaped URL-encodes text according to Tencent COS signature rules while preserving path slashes.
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

// sha1Hex computes lowercase hex HMAC-SHA1 over text using key.
func sha1Hex(key, text string) string {
	mac := hmac.New(sha1.New, []byte(key))
	mac.Write([]byte(text))
	return hex.EncodeToString(mac.Sum(nil))
}

// storeSignature generates the Tencent COS V5 authorization signature for an upload request.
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

// beat sends a typing status heartbeat frame for a direct or group chat.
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

// Typing starts or refreshes the typing indicator heartbeat loop for a chat.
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

// beats refreshes the typing heartbeat until canceled, idle, or sent, and sends a slow-reply notice after slowAfter.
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
				b.link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Failed to send Yuanbao slow-reply notice")
			}
		default:
			b.beat(chat, writing)
		}
	}
}

// hush stops the typing heartbeat loop for a chat before sending a reply.
func (b *bot) hush(chat gateway.Chat) {
	b.mu.Lock()
	delete(b.beating, chat.ID)
	b.mu.Unlock()
}

// Confidential reports that a direct chat here reaches only the person in it (a chat with one person), so /login may post a sign-in link and code
// there.
func (b *bot) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
