package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Queue limits and 30-day media retention window for messages awaiting 24-hour window re-engagement.
const (
	heldMost   = 50
	heldPeople = 1024
	heldFor    = 30 * 24 * time.Hour
)

// templateText is the maximum characters copied from a queued message into the reminder template variable, leaving room within WhatsApp's
// 1,024-character template body limit. Truncated values end with "...". The full queued message is sent once the user replies.
const templateText = 512

// largest returns the map from WhatsApp Cloud API media types to their maximum file sizes (animated stickers allow 500 KB).
var largest = sync.OnceValue(func() map[string]int64 {
	return map[string]int64{"image": 5 << 20, "video": 16 << 20, "audio": 16 << 20, "document": 100 << 20, "sticker": 100 << 10}
})

const movingSticker = 500 << 10

// shows returns the map from Cloud API media message types to the MIME types each accepts. Other MIME types fall back to document.
var shows = sync.OnceValue(func() map[string][]string {
	return map[string][]string{"image": {"image/jpeg", "image/png"}, "video": {"video/mp4", "video/3gpp"},
		"audio": {"audio/aac", "audio/amr", "audio/mpeg", "audio/mp4", "audio/ogg"}, "sticker": {"image/webp"}}
})

// types returns the fallback map from file extensions to MIME types for WhatsApp media types.
var types = sync.OnceValue(func() map[string]string {
	return map[string]string{".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".webp": "image/webp", ".mp4": "video/mp4",
		".3gp": "video/3gpp", ".aac": "audio/aac", ".amr": "audio/amr", ".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".ogg": "audio/ogg",
		".opus": "audio/ogg"}
})

// envelope constructs the base Cloud API outgoing message payload.
func envelope(to, kind string, out gateway.Outgoing) map[string]any {
	message := map[string]any{"messaging_product": "whatsapp", "recipient_type": "individual", "to": to, "type": kind}
	if out.Reply != "" {
		message["context"] = map[string]any{"message_id": out.Reply}
	}
	return message
}

// post sends one Cloud API message payload and terminates the connection if Meta rejects the token.
func (n *number) post(ctx context.Context, message map[string]any) (string, error) {
	var posted struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := n.call(ctx, http.MethodPost, "/"+n.id+"/messages", message, &posted); err != nil {
		if refused, ok := errors.AsType[*refusal](err); ok && refused.untrusted() {
			// Close waits for active sends, so notify the host asynchronously.
			go n.link.Lost(errToken)
		}
		return "", err
	}
	if len(posted.Messages) == 0 {
		return "", nil
	}
	return posted.Messages[0].ID, nil
}

// pending stores an outgoing message queued until the recipient reopens the 24-hour window.
type pending struct {
	Message map[string]any `json:"message"`
	Text    string         `json:"text"`
	Files   []gateway.File `json:"files"`
	Order   int64          `json:"order"`
	At      time.Time      `json:"at"`
	Told    bool           `json:"told"`
}

// send delivers a message or queues it when a re-engagement queue is active or the 24-hour window has expired.
func (n *number) send(ctx context.Context, to string, message map[string]any, text string, files []gateway.File) (string, error) {
	n.mu.Lock()
	for n.flushing[to] != nil {
		done := n.flushing[to]
		n.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		n.mu.Lock()
	}
	n.order++
	item := pending{Message: message, Text: text, Files: files, Order: n.order, At: time.Now()}
	// When no template is configured, attempt direct delivery even if messages remain queued from earlier.
	closed := len(n.held[to]) > 0 && n.template != ""
	n.mu.Unlock()
	if closed {
		return "", n.hold(to, item)
	}
	id, err := n.post(ctx, message)
	if failed, ok := errors.AsType[*refusal](err); ok && failed.Code == lapsed {
		return "", n.hold(to, item)
	}
	if err != nil {
		return "", err
	}
	n.mu.Lock()
	n.keep(id, &kept{text: text, files: files, own: true, to: to, message: message, order: item.Order})
	n.mu.Unlock()
	return id, nil
}

// shown formats a recipient ID for user-facing error messages.
func shown(to string) string {
	if digits(to) == to {
		return "+" + to
	}
	return to
}

// hold queues a message for a recipient outside the 24-hour window and triggers an asynchronous template reminder when first queued.
func (n *number) hold(to string, item pending) error {
	if n.template == "" {
		return gateway.Refuse(fmt.Errorf("WhatsApp cannot message %s because more than 24 hours have passed since their last message. Set "+
			"Template in /settings whatsapp business to send an approved template and queue messages until they reply.",
			shown(to)))
	}
	n.mu.Lock()
	queue := n.held[to]
	switch {
	// Skip template sending during shutdown so messages retry on the next connect.
	case n.closed:
		n.mu.Unlock()
		return gateway.ErrOffline
	case len(queue) >= heldMost:
		n.mu.Unlock()
		return gateway.Refuse(fmt.Errorf("WhatsApp cannot message %s until they reply, and %d messages are already queued.",
			shown(to), heldMost))
	case len(queue) == 0 && len(n.held) >= heldPeople:
		n.mu.Unlock()
		return gateway.Refuse(fmt.Errorf("WhatsApp cannot message %s until they reply, and queues are full for %d other "+
			"recipients.", shown(to), heldPeople))
	}
	at, _ := slices.BinarySearchFunc(queue, item.Order, func(p pending, order int64) int { return cmp.Compare(p.Order, order) })
	n.held[to] = slices.Insert(queue, at, item)
	if len(queue) == 0 {
		n.flushes.Add(1)
	}
	n.mu.Unlock()
	n.save()
	if len(queue) == 0 {
		go n.announce(to, item)
	}
	return nil
}

// announce sends the re-engagement template asynchronously and marks queued messages as notified. Caller must increment n.flushes.
func (n *number) announce(to string, item pending) {
	defer n.flushes.Done()
	ctx := n.link.Context()
	if err := n.remind(ctx, to, item); err != nil {
		// Do not mark messages as notified if canceled during shutdown so they retry on the next connect.
		if ctx.Err() == nil {
			n.untaken(to, err.Error())
		}
		return
	}
	n.mu.Lock()
	queue := n.held[to]
	for i := range queue {
		queue[i].Told = true
	}
	n.mu.Unlock()
	n.save()
}

// remind sends the configured re-engagement template, optionally inserting a truncated preview of the queued message.
func (n *number) remind(ctx context.Context, to string, item pending) error {
	template := map[string]any{"name": n.template, "language": map[string]any{"code": n.language}}
	if n.fills {
		said := item.Text
		if said == "" && len(item.Files) > 0 {
			said = item.Files[0].Name
		}
		// WhatsApp rejects newlines, tabs, and consecutive spaces in template parameters.
		text := strs.Fit(strs.Line(strs.Filled(said, "A file")), templateText, "...")
		template["components"] = []map[string]any{{"type": "body", "parameters": []map[string]any{{"type": "text", "text": text}}}}
	}
	id, err := n.post(ctx, map[string]any{"messaging_product": "whatsapp", "recipient_type": "individual", "to": to, "type": "template",
		"template": template})
	if err != nil {
		return err
	}
	n.mu.Lock()
	n.keep(id, &kept{text: "[Sent template " + n.template + "]", own: true,
		template: true, to: to})
	n.mu.Unlock()
	return nil
}

// untaken logs and notifies the user when Meta rejects sending the re-engagement template.
func (n *number) untaken(to, why string) {
	n.link.Log().Warn().Str("chat", to).Str("template", n.template).Str("error", why).
		Msg("WhatsApp failed to send template notification")
	n.link.Tell(fmt.Sprintf("WhatsApp failed to send template %s to %s, so they were not notified of a queued message: "+
		"%s Check Template and Template language in /settings whatsapp business.", n.template, shown(to), strs.Full(why)))
}

// reopen atomically claims a recipient's queued messages for flushing when they reply.
func (n *number) reopen(to string) ([]pending, chan struct{}) {
	n.mu.Lock()
	defer n.mu.Unlock()
	queue := n.held[to]
	if n.closed || len(queue) == 0 || n.flushing[to] != nil {
		return nil, nil
	}
	delete(n.held, to)
	done := make(chan struct{})
	n.flushing[to] = done
	n.flushes.Add(1)
	return queue, done
}

// flush delivers queued messages in order, dropping expired or permanently rejected items and re-queueing transient failures.
func (n *number) flush(to string, queue []pending, done chan struct{}) {
	ctx := n.link.Context()
	defer func() {
		n.mu.Lock()
		delete(n.flushing, to)
		n.mu.Unlock()
		close(done)
		n.save()
		n.flushes.Done()
	}()
	for i, item := range queue {
		if time.Since(item.At) > heldFor {
			n.link.Log().Warn().Str("chat", to).Msg("Dropped queued WhatsApp message after 30-day expiration")
			continue
		}
		id, err := n.post(ctx, item.Message)
		failed, ok := errors.AsType[*refusal](err)
		_, settled := errors.AsType[*gateway.Refusal](err)
		if ok && failed.Code == lapsed || err != nil && !settled {
			n.mu.Lock()
			rest := append(slices.Clone(queue[i:]), n.held[to]...)
			slices.SortFunc(rest, func(a, b pending) int { return cmp.Compare(a.Order, b.Order) })
			n.held[to] = rest
			n.mu.Unlock()
			return
		}
		if err != nil {
			n.link.Log().Warn().Str("chat", to).Err(err).
				Msg("WhatsApp permanently rejected queued message")
			continue
		}
		n.mu.Lock()
		n.keep(id, &kept{text: item.Text, files: item.Files, own: true, to: to, message: item.Message, order: item.Order})
		n.mu.Unlock()
	}
}

// keeping returns the disk path used to persist queued messages across restarts.
func (n *number) keeping() string {
	return filepath.Join(n.link.Folder(), "held-"+digits(n.id)+".json")
}

// save writes queued messages to disk or deletes the queue file when empty.
func (n *number) save() {
	n.saving.Lock()
	defer n.saving.Unlock()
	n.mu.Lock()
	none := len(n.held) == 0
	data, err := json.Marshal(n.held)
	n.mu.Unlock()
	if none {
		if err := os.Remove(n.keeping()); err != nil && !errors.Is(err, os.ErrNotExist) {
			n.link.Log().Warn().Err(err).Msg("Failed to remove empty queued-messages file")
		}
		return
	}
	if err == nil {
		err = fsx.Write(n.keeping(), data, 0o600)
	}
	if err != nil {
		n.link.Log().Warn().Err(err).Msg("Failed to save queued WhatsApp messages")
	}
}

// load restores non-expired queued messages on connect and sends template notifications for unnotified queues.
func (n *number) load() {
	data, err := os.ReadFile(n.keeping())
	if err != nil {
		return
	}
	var held map[string][]pending
	if err := json.Unmarshal(data, &held); err != nil {
		n.link.Log().Warn().Err(err).Msg("Failed to read queued WhatsApp messages")
		return
	}
	untold := map[string]pending{}
	for to, queue := range held {
		queue = slices.DeleteFunc(queue, func(p pending) bool { return time.Since(p.At) > heldFor })
		if len(queue) == 0 {
			continue
		}
		n.held[to] = queue
		n.order = max(n.order, queue[len(queue)-1].Order)
		if n.template != "" && !slices.ContainsFunc(queue, func(p pending) bool { return p.Told }) {
			untold[to] = queue[0]
		}
	}
	for to, item := range untold {
		n.flushes.Add(1)
		go n.announce(to, item)
	}
}

// Send delivers text, interactive buttons/lists, and media attachments, using text as the first media caption when supported.
func (n *number) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	to := recipient(place.ID)
	var sent gateway.Sent
	shapes := make([]shaped, len(out.Files))
	for i, file := range out.Files {
		var err error
		if shapes[i], err = shape(file); err != nil {
			return sent, err
		}
	}
	add := func(id string, err error) error {
		if err == nil && id != "" {
			sent.IDs = append(sent.IDs, id)
		}
		return err
	}
	text, choices, listed := out.Text, flat(out.Buttons), len(out.List) > 0
	if listed {
		choices = flat([][]gateway.Button{out.List})
	}
	captioned := len(out.Files) > 0 && text != "" && len(choices) == 0 && len([]rune(text)) <= captionLimit && captions(shapes[0].kind)
	plain := func(body string) error {
		message := envelope(to, "text", out)
		message["text"] = map[string]any{"body": body, "preview_url": n.previews}
		out.Reply = ""
		return add(n.send(ctx, to, message, body, nil))
	}
	switch {
	case len(choices) > 0:
		over := text
		if text == "" || len([]rune(text)) > bodyLimit {
			if text != "" {
				if err := plain(text); err != nil {
					return sent, err
				}
			}
			over = "Pick an answer."
		}
		for _, group := range groups(choices, listed) {
			message := envelope(to, "interactive", out)
			message["interactive"] = interactive(over, group, listed)
			if err := add(n.send(ctx, to, message, over, nil)); err != nil {
				return sent, err
			}
			out.Reply, over = "", "More answers."
		}
	case text != "" && !captioned:
		if err := plain(text); err != nil {
			return sent, err
		}
	}
	for i, file := range out.Files {
		caption := ""
		if captioned && i == 0 {
			caption = text
		}
		if err := add(n.file(ctx, to, out, file, shapes[i], caption)); err != nil {
			return sent, err
		}
		out.Reply = ""
	}
	return sent, nil
}

// flat flattens button rows, omitting URL-only buttons which Cloud API interactive messages do not support.
func flat(rows [][]gateway.Button) []gateway.Button {
	var out []gateway.Button
	for _, row := range rows {
		for _, button := range row {
			if button.URL == "" {
				out = append(out, button)
			}
		}
	}
	return out
}

// captions reports whether a Cloud API media type supports a caption.
func captions(kind string) bool {
	return kind == "image" || kind == "video" || kind == "document"
}

// groups splits buttons into a single 3-button message or 10-row interactive lists.
func groups(choices []gateway.Button, listed bool) [][]gateway.Button {
	if !listed && len(choices) <= mostButtons {
		return [][]gateway.Button{choices}
	}
	var out [][]gateway.Button
	for at := 0; at < len(choices); at += mostRows {
		out = append(out, choices[at:min(at+mostRows, len(choices))])
	}
	return out
}

// interactive builds a Cloud API button or list payload, truncating labels with "..." to fit documented limits (20/24/72 chars).
func interactive(text string, choices []gateway.Button, listed bool) map[string]any {
	body := map[string]any{"text": text}
	if !listed && len(choices) <= mostButtons {
		var buttons []map[string]any
		for _, choice := range choices {
			reply := map[string]any{"id": choice.Data, "title": strs.Fit(choice.Label, 20, "...")}
			buttons = append(buttons, map[string]any{"type": "reply", "reply": reply})
		}
		return map[string]any{"type": "button", "body": body, "action": map[string]any{"buttons": buttons}}
	}
	var rows []map[string]any
	for _, choice := range choices[:min(len(choices), mostRows)] {
		row := map[string]any{"id": choice.Data, "title": strs.Fit(choice.Label, 24, "...")}
		if len([]rune(choice.Label)) > 24 {
			row["description"] = strs.Fit(choice.Label, 72, "...")
		}
		rows = append(rows, row)
	}
	return map[string]any{"type": "list", "body": body, "action": map[string]any{"button": "Choose",
		"sections": []map[string]any{{"title": "Choices", "rows": rows}}}}
}

// shaped holds the resolved Cloud API media type, filename, and MIME type for an outgoing file.
type shaped struct {
	kind, name, mime string
}

// shape selects the Cloud API media type for file, falling back to document for unsupported MIME types or oversized payloads.
func shape(file gateway.File) (shaped, error) {
	how := shaped{kind: kindOf(file), name: called(file)}
	how.mime = typeOf(file, how.name)
	size := file.Size
	if file.Path != "" {
		if info, err := os.Stat(file.Path); err == nil {
			size = info.Size()
		}
	}
	sizes := largest()
	most := sizes[how.kind]
	if how.kind == "sticker" && file.Path != "" && animated(file.Path) {
		most = movingSticker
	}
	if !slices.Contains(shows()[how.kind], how.mime) || size > most {
		how.kind = "document"
	}
	if size > sizes["document"] {
		return shaped{}, gateway.Refuse(fmt.Errorf("%s is %s, exceeding WhatsApp's %s file size limit.", how.name,
			strs.Size(float64(size)), strs.Size(float64(sizes["document"]))))
	}
	return how, nil
}

// kindOf maps a gateway file kind to its Cloud API media type.
func kindOf(file gateway.File) string {
	switch file.Kind {
	case gateway.Image:
		return "image"
	case gateway.Sticker:
		return "sticker"
	case gateway.Audio, gateway.Voice:
		return "audio"
	case gateway.Video, gateway.Animation:
		return "video"
	}
	return "document"
}

// called resolves the display filename for an outgoing file.
func called(file gateway.File) string {
	name := strings.TrimSpace(file.Name)
	if name == "" && file.Path != "" {
		name = filepath.Base(file.Path)
	}
	if parsed, err := url.Parse(file.URL); name == "" && err == nil {
		name = path.Base(parsed.Path)
	}
	if name == "" || name == "." || name == "/" {
		return "file"
	}
	return name
}

// typeOf resolves the normalized MIME type without parameters for an outgoing file.
func typeOf(file gateway.File, name string) string {
	end := strings.ToLower(filepath.Ext(name))
	kind, _, _ := strings.Cut(strs.Filled(file.MIME, types()[end], mime.TypeByExtension(end), "application/octet-stream"), ";")
	return strings.ToLower(strings.TrimSpace(kind))
}

// animated reports whether a local WebP file contains an animation flag in its VP8X header.
func animated(name string) bool {
	f, err := os.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 21)
	if _, err := io.ReadFull(f, head); err != nil {
		return false
	}
	return string(head[0:4]) == "RIFF" && string(head[8:12]) == "WEBP" && string(head[12:16]) == "VP8X" && head[20]&0x02 != 0
}

// file sends an attachment by direct URL when available or uploads it to Graph API first.
func (n *number) file(ctx context.Context, to string, out gateway.Outgoing, file gateway.File, how shaped, caption string) (string, error) {
	item := map[string]any{}
	posted := gateway.File{Kind: file.Kind, Name: how.name, MIME: how.mime, Caption: caption}
	if file.Path == "" && file.URL != "" {
		item["link"] = file.URL
		posted.URL = file.URL
	} else {
		id, err := n.upload(ctx, file, how)
		if err != nil {
			return "", err
		}
		item["id"] = id
		posted.ID = id
	}
	switch how.kind {
	case "document":
		item["filename"] = how.name
		fallthrough
	case "image", "video":
		if caption != "" {
			item["caption"] = caption
		}
	case "audio":
		// WhatsApp requires Opus-in-Ogg MIME type for voice notes.
		if file.Kind == gateway.Voice && how.mime == "audio/ogg" {
			item["voice"] = true
		}
	}
	message := envelope(to, how.kind, out)
	message[how.kind] = item
	return n.send(ctx, to, message, caption, []gateway.File{posted})
}

// upload uploads file bytes to the Graph API media endpoint and returns the media ID.
func (n *number) upload(ctx context.Context, file gateway.File, how shaped) (string, error) {
	kind := how.mime
	// WhatsApp requires Opus-in-Ogg MIME type for voice notes.
	if file.Kind == gateway.Voice && kind == "audio/ogg" {
		kind = "audio/ogg; codecs=opus"
	}
	var uploaded struct {
		ID string `json:"id"`
	}
	err := n.again(ctx, uploadLimit, func(ctx context.Context) error {
		body, _, err := n.link.Open(ctx, file)
		if err != nil {
			return err
		}
		defer body.Close()
		fields := map[string]string{"messaging_product": "whatsapp", "type": kind}
		return wire.Form(ctx, n.client, n.base+"/"+n.id+"/media", n.header(), fields,
			[]wire.Part{{Field: "file", Name: how.name, Type: kind, Body: body}}, &uploaded)
	})
	if err != nil {
		return "", err
	}
	if uploaded.ID == "" {
		return "", errors.New("WhatsApp accepted the upload without returning a media ID.")
	}
	return uploaded.ID, nil
}

// Typing marks the user's latest message as read and sends a typing indicator.
func (n *number) Typing(ctx context.Context, place gateway.Chat) error {
	to := recipient(place.ID)
	n.mu.Lock()
	last := ""
	if known := n.people[to]; known != nil {
		last = known.last
	}
	n.mu.Unlock()
	if last == "" {
		return nil
	}
	_, err := n.post(ctx, map[string]any{"messaging_product": "whatsapp", "status": "read", "message_id": last,
		"typing_indicator": map[string]any{"type": "text"}})
	if err != nil {
		// WhatsApp rejects read receipts for messages older than 30 days (error 131009).
		n.link.Log().Debug().Str("chat", to).Err(err).Msg("Failed to send WhatsApp typing indicator")
	}
	return err
}

// React sets an emoji reaction on a message, replacing any prior reaction.
func (n *number) React(ctx context.Context, place gateway.Chat, id, emoji string) error {
	message := envelope(recipient(place.ID), "reaction", gateway.Outgoing{})
	message["reaction"] = map[string]any{"message_id": id, "emoji": emoji}
	_, err := n.post(ctx, message)
	return err
}

// Unreact clears this number's reaction from a message.
func (n *number) Unreact(ctx context.Context, place gateway.Chat, id, _ string) error {
	return n.React(ctx, place, id, "")
}

// Confidential reports that a direct chat here reaches only the person in it (a chat with one customer number), so /login may post a sign-in link and code
// there.
func (n *number) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
