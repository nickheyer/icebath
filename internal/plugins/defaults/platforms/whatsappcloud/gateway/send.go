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
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How many messages wait at most for one person to write again and for how many people, and how long one waits at most, as WhatsApp
// keeps the files uploaded for a message that long
const (
	heldMost   = 50
	heldPeople = 1024
	heldFor    = 30 * 24 * time.Hour
)

// templateText is how much of the waiting message the reminder template carries in its variable. WhatsApp's documented limit for a
// template body is 1,024 characters including its variables, so the variable keeps room for the template's own text. A variable can't be
// split, so the text is cut at this limit with "...". The waiting message itself is sent in full once the user writes.
const templateText = 512

// Largest file of each kind of message WhatsApp takes, a sticker that moves taking more than one that stands still
var largest = map[string]int64{"image": 5 << 20, "video": 16 << 20, "audio": 16 << 20, "document": 100 << 20, "sticker": 100 << 10}

const movingSticker = 500 << 10

// Media types WhatsApp shows as each kind of message. A file of any other type goes as a document
var shows = map[string][]string{"image": {"image/jpeg", "image/png"}, "video": {"video/mp4", "video/3gpp"},
	"audio": {"audio/aac", "audio/amr", "audio/mpeg", "audio/mp4", "audio/ogg"}, "sticker": {"image/webp"}}

// Media types of the files WhatsApp shows, by how their names end, as this computer may know none of them
var types = map[string]string{".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".webp": "image/webp", ".mp4": "video/mp4",
	".3gp": "video/3gpp", ".aac": "audio/aac", ".amr": "audio/amr", ".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".ogg": "audio/ogg",
	".opus": "audio/ogg"}

// What every message to the user starts from
func envelope(to, kind string, out gateway.Outgoing) map[string]any {
	message := map[string]any{"messaging_product": "whatsapp", "recipient_type": "individual", "to": to, "type": kind}
	if out.Reply != "" {
		message["context"] = map[string]any{"message_id": out.Reply}
	}
	return message
}

// Posts one message and gives the id WhatsApp names it by. A token Meta took away ends the connection, so the host shows why and
// connects again once the user put a new one in
func (n *number) post(ctx context.Context, message map[string]any) (string, error) {
	var posted struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := n.call(ctx, http.MethodPost, "/"+n.id+"/messages", message, &posted); err != nil {
		if refused, ok := errors.AsType[*refusal](err); ok && refused.untrusted() {
			// The host closes the connection on its own, which waits for what posts now
			go n.link.Lost(errToken)
		}
		return "", err
	}
	if len(posted.Messages) == 0 {
		return "", nil
	}
	return posted.Messages[0].ID, nil
}

// A message kept to be posted once the user writes again: what is posted, what it said and the files it carried, where it stood
// among what the number posted, when it began to wait, and whether the template told the user that it does
type pending struct {
	Message map[string]any `json:"message"`
	Text    string         `json:"text"`
	Files   []gateway.File `json:"files"`
	Order   int64          `json:"order"`
	At      time.Time      `json:"at"`
	Told    bool           `json:"told"`
}

// Posts one message to the user, kept by the id WhatsApp names it by with what it said and the files it carried. What waited for the
// person and goes now goes first. While messages wait for the user to write again, one more waits behind them, as WhatsApp would
// refuse it as well, and so does one WhatsApp refuses as a day passed since the user last wrote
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
	// Without a template nothing more waits, so WhatsApp is asked whatever waits from before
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

// How the user is named to someone reading of them
func shown(to string) string {
	if digits(to) == to {
		return "+" + to
	}
	return to
}

// Keeps the message for the user until they write again, in the order the number posted it, and sends the template the first time a
// message waits for them, which tells them that something does: on its own, as neither the send nor the post of Meta's that held the
// message waits for it. Without a template nothing waits, so the refusal says why the message did not go
func (n *number) hold(to string, item pending) error {
	if n.template == "" {
		return gateway.Refuse(fmt.Errorf("WhatsApp does not accept a message to %s now, because more than 24 hours passed since they last wrote. Set "+
			"Template in /settings whatsapp business to have an approved template sent then, and the message sent once they write back.",
			shown(to)))
	}
	n.mu.Lock()
	queue := n.held[to]
	switch {
	// A connection that closes sends no template, so the message is sent again once the number is connected again
	case n.closed:
		n.mu.Unlock()
		return gateway.ErrOffline
	case len(queue) >= heldMost:
		n.mu.Unlock()
		return gateway.Refuse(fmt.Errorf("WhatsApp does not accept a message to %s until they write again, and %d messages are already waiting.",
			shown(to), heldMost))
	case len(queue) == 0 && len(n.held) >= heldPeople:
		n.mu.Unlock()
		return gateway.Refuse(fmt.Errorf("WhatsApp does not accept a message to %s until they write again, and messages are already waiting for %d other "+
			"people.", shown(to), heldPeople))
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

// Sends the template on its own, which Close waits for: once it went, the messages that wait for the user are marked as told of, and
// the user on the profile hears of one WhatsApp did not take. The caller added it to what Close waits for
func (n *number) announce(to string, item pending) {
	defer n.flushes.Done()
	ctx := n.link.Context()
	if err := n.remind(ctx, to, item); err != nil {
		// A template that did not go as the connection closed goes once the number is connected again, as nothing marks it told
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

// Sends the user the template that tells them a message waits for them, the start of that message in its variable where the profile
// says so
func (n *number) remind(ctx context.Context, to string, item pending) error {
	template := map[string]any{"name": n.template, "language": map[string]any{"code": n.language}}
	if n.fills {
		said := item.Text
		if said == "" && len(item.Files) > 0 {
			said = item.Files[0].Name
		}
		// WhatsApp takes no line breaks, tabs or long runs of spaces in the text of a variable
		text := strs.Fit(strs.Line(strs.Filled(said, "A file")), templateText, "...")
		template["components"] = []map[string]any{{"type": "body", "parameters": []map[string]any{{"type": "text", "text": text}}}}
	}
	id, err := n.post(ctx, map[string]any{"messaging_product": "whatsapp", "recipient_type": "individual", "to": to, "type": "template",
		"template": template})
	if err != nil {
		return err
	}
	n.mu.Lock()
	n.keep(id, &kept{text: "[The template " + n.template + ", which told the user that a message waits for them]", own: true,
		template: true, to: to})
	n.mu.Unlock()
	return nil
}

// Tells the user on the profile that WhatsApp took no template, so a message waits for someone who is not told of it
func (n *number) untaken(to, why string) {
	n.link.Log().Warn().Str("chat", to).Str("template", n.template).Str("error", why).
		Msg("WhatsApp did not send the template that tells a person a message waits")
	n.link.Tell(fmt.Sprintf("WhatsApp did not send the template %s to %s, so they are not told that a message waits for them to write: "+
		"%s Check Template and Template language in /settings whatsapp business.", n.template, shown(to), strs.Full(why)))
}

// Takes the messages that wait for the user once they wrote again, marked as going until flush posted them, so a send to the user
// waits for them to go first. None while none wait, they are going already or the connection closes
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

// Posts the messages that waited for the user, oldest first, now that they wrote again. One WhatsApp refuses for good is let go; where
// WhatsApp still takes none, or a post fails in a way that may pass, those not posted wait on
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
			n.link.Log().Warn().Str("chat", to).Msg("A message waited too long for the user to write again, so it was dropped")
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
				Msg("WhatsApp refused for good a message that waited for the user to write again")
			continue
		}
		n.mu.Lock()
		n.keep(id, &kept{text: item.Text, files: item.Files, own: true, to: to, message: item.Message, order: item.Order})
		n.mu.Unlock()
	}
}

// File of the profile the messages that wait for people are kept in, for the number, so they still wait once icebath started again
func (n *number) keeping() string {
	return filepath.Join(n.link.Folder(), "held-"+digits(n.id)+".json")
}

// Writes the messages that wait for people into their file, which goes once none wait
func (n *number) save() {
	n.saving.Lock()
	defer n.saving.Unlock()
	n.mu.Lock()
	none := len(n.held) == 0
	data, err := json.Marshal(n.held)
	n.mu.Unlock()
	if none {
		if err := os.Remove(n.keeping()); err != nil && !errors.Is(err, os.ErrNotExist) {
			n.link.Log().Warn().Err(err).Msg("The waiting messages file could not be removed")
		}
		return
	}
	if err == nil {
		err = fsx.Write(n.keeping(), data, 0o600)
	}
	if err != nil {
		n.link.Log().Warn().Err(err).Msg("The messages that wait for people to write again could not be kept")
	}
}

// Reads the messages that waited for people when the number was connected last, those that waited too long left out, and sends the
// template to each person it did not tell yet
func (n *number) load() {
	data, err := os.ReadFile(n.keeping())
	if err != nil {
		return
	}
	var held map[string][]pending
	if err := json.Unmarshal(data, &held); err != nil {
		n.link.Log().Warn().Err(err).Msg("The messages that waited for people could not be read")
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

// Posts the message: its text, with its choices as buttons when they are three at most and as lists of ten when they are more or are a
// list to pick from, then each file uploaded and sent by its kind, the text the caption of the first where that kind takes one and no
// choices go with the text. A text longer than WhatsApp shows over choices goes on its own before them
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

// The choices of every row, in order, those that only open an address left out as WhatsApp has no such button here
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

// Whether a message of the kind goes with a caption: a picture, a video or a document does, sound and stickers do not
func captions(kind string) bool {
	return kind == "image" || kind == "video" || kind == "document"
}

// The choices as WhatsApp shows them at once: three at most as buttons unless they are a list to pick from, otherwise lists of ten rows
// each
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

// interactive lays out text with choices under it: up to three as buttons unless they are a list to pick from, otherwise a list of up to
// ten rows, with a choice longer than a row's title also shown beneath it. Send keeps the text within WhatsApp's 1,024 character body
// limit by sending a longer text on its own first. A label can't be split, so one over WhatsApp's documented limit (20 characters for a
// reply button, 24 for a row title, 72 for a row description) is cut at it with "...".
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

// How a file goes to WhatsApp: the kind of message, and the name and the media type it is sent under
type shaped struct {
	kind, name, mime string
}

// How the file goes: as the kind of message WhatsApp shows a file of its kind as, where WhatsApp takes its media type and its size as
// that kind, otherwise as a document, which WhatsApp takes of any type up to 100 MB. A larger file is refused, as WhatsApp takes it no way
func shape(file gateway.File) (shaped, error) {
	how := shaped{kind: kindOf(file), name: called(file)}
	how.mime = typeOf(file, how.name)
	size := file.Size
	if file.Path != "" {
		if info, err := os.Stat(file.Path); err == nil {
			size = info.Size()
		}
	}
	most := largest[how.kind]
	if how.kind == "sticker" && file.Path != "" && animated(file.Path) {
		most = movingSticker
	}
	if !slices.Contains(shows[how.kind], how.mime) || size > most {
		how.kind = "document"
	}
	if size > largest["document"] {
		return shaped{}, gateway.Refuse(fmt.Errorf("%s is %s, over WhatsApp's %s limit for a file.", how.name,
			strs.Size(float64(size)), strs.Size(float64(largest["document"]))))
	}
	return how, nil
}

// Kind of message a file of the kind goes as where WhatsApp shows its media type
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

// Name the file is sent under: the one it was given, otherwise that of the file or of the address, otherwise file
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

// Media type of the file without what follows it: as it was given, otherwise by how the name ends
func typeOf(file gateway.File, name string) string {
	end := strings.ToLower(filepath.Ext(name))
	kind, _, _ := strings.Cut(strs.Filled(file.MIME, types[end], mime.TypeByExtension(end), "application/octet-stream"), ";")
	return strings.ToLower(strings.TrimSpace(kind))
}

// Whether the WebP file of this computer moves, which its header says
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

// file sends one shaped file by its URL when the file has a URL, which WhatsApp fetches directly, and otherwise uploads the file first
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
		// WhatsApp shows only Opus in an Ogg file as a voice message
		if file.Kind == gateway.Voice && how.mime == "audio/ogg" {
			item["voice"] = true
		}
	}
	message := envelope(to, how.kind, out)
	message[how.kind] = item
	return n.send(ctx, to, message, caption, []gateway.File{posted})
}

// Uploads the bytes of a file to the number and gives the id WhatsApp keeps them under, read again from the start of the file for each
// try Meta turned away for now
func (n *number) upload(ctx context.Context, file gateway.File, how shaped) (string, error) {
	kind := how.mime
	// WhatsApp shows only Opus in an Ogg file as a voice message, and wants it named so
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
		return "", errors.New("WhatsApp accepted the file but did not return its id, so it can't be sent.")
	}
	return uploaded.ID, nil
}

// Shows that the number is writing, which also marks the user's last message as read. WhatsApp shows it until a message is sent or
// twenty five seconds passed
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
		// WhatsApp refuses to mark a message older than 30 days as read, with error 131009
		n.link.Log().Debug().Str("chat", to).Err(err).Msg("WhatsApp did not show that the number is writing")
	}
	return err
}

// Marks a message with the emoji, in place of any mark the number set on it before
func (n *number) React(ctx context.Context, place gateway.Chat, id, emoji string) error {
	message := envelope(recipient(place.ID), "reaction", gateway.Outgoing{})
	message["reaction"] = map[string]any{"message_id": id, "emoji": emoji}
	_, err := n.post(ctx, message)
	return err
}

// Takes the number's mark off a message
func (n *number) Unreact(ctx context.Context, place gateway.Chat, id, _ string) error {
	return n.React(ctx, place, id, "")
}
