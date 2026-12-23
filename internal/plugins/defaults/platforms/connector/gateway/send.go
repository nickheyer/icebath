package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	connectorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/wire"
)

// linked matches a raw URL, a Slack mrkdwn link or a Markdown link. It is permissive on purpose: a false positive costs one fresh
// final message, a false negative silently loses a link preview.
var linked = lazyRegexp(`https?://|<https?:|\]\(https?:`)

// telegramMarks returns the map from completion reactions Telegram refuses to ones in its curated set with the same sense.
var telegramMarks = sync.OnceValue(func() map[string]string { return map[string]string{"✅": "👍", "❌": "👎"} })

// threadNameLimit caps thread names, the strictest limit among the chat apps that name threads.
const threadNameLimit = 100

// Send implements gateway.Connection.
func (c *conn) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	t, err := c.target(chat)
	if err != nil {
		return gateway.Sent{}, err
	}
	if err := c.vouch(t); err != nil {
		return gateway.Sent{}, err
	}
	if len(out.Files) > 0 {
		return c.files(ctx, t, out)
	}
	if len(out.Buttons) > 0 || len(out.List) > 0 {
		return c.ask(ctx, t, out)
	}
	if final(out) {
		if sent, ok, err := c.absorb(ctx, t, out.Text); ok {
			return sent, err
		}
	}
	return c.post(ctx, t, out.Text, out.Reply)
}

// Rich implements gateway.Richer. The connector renders Markdown for each chat app and splits long replies itself, so a whole reply
// goes out as one send. A streamed reply is replaced in place with one edit when it fits the chat app's limit, or, when Slack link
// previews are forced on and the reply carries a link, posted fresh with the preview deleted: Slack builds previews only when a
// message is posted, never when an edit introduces the link.
func (c *conn) Rich(ctx context.Context, chat gateway.Chat, into, markdown string, out gateway.Outgoing) (gateway.Sent, bool, error) {
	t, err := c.target(chat)
	if err != nil {
		return gateway.Sent{}, false, err
	}
	if err := c.vouch(t); err != nil {
		return gateway.Sent{}, true, err
	}
	if into == "" {
		if final(out) {
			if sent, ok, err := c.absorb(ctx, t, markdown); ok {
				return sent, true, err
			}
		}
		sent, err := c.post(ctx, t, markdown, out.Reply)
		return sent, true, err
	}
	if t.platform == "slack" && c.previewed() && linked().MatchString(markdown) {
		sent, err := c.post(ctx, t, markdown, out.Reply)
		if err == nil && t.descriptor.Supports(wire.OpDelete) {
			if gone := c.Delete(ctx, chat, into); gone != nil {
				c.link.Log().Debug().Str("chat", chat.ID).Err(gone).Msg("Could not delete the streamed preview after a fresh final")
			}
		}
		return sent, true, err
	}
	if t.descriptor.Measure(markdown) > t.descriptor.Limit {
		return gateway.Sent{}, false, nil
	}
	if err := c.Edit(ctx, chat, into, gateway.Outgoing{Text: markdown, Role: out.Role}); err != nil {
		return gateway.Sent{}, false, err
	}
	return gateway.Sent{IDs: []string{into}}, true, nil
}

// final reports whether out is the final answer of a reply, the only send that may seal an open native stream. Interim commentary,
// progress and notices never seal, or the true final would be orphaned into a duplicate.
func final(out gateway.Outgoing) bool {
	return out.Role == gateway.Answer && !out.Growing
}

// previewed reports whether a Slack preview setting is forced on.
func (c *conn) previewed() bool {
	on := func(value *bool) bool { return value != nil && *value }
	return on(c.settings.unfurlLinks) || on(c.settings.unfurlMedia)
}

// post sends one text message.
func (c *conn) post(ctx context.Context, t target, text, reply string) (gateway.Sent, error) {
	md := c.metadata(t)
	reply = c.anchor(t, reply, md)
	md.Hints = c.hints(t)
	result := c.request(ctx, t, wire.Action{Op: wire.OpSend, Content: wire.Text(text), ReplyTo: reply, Metadata: md})
	if err := fault("message", result); err != nil {
		return gateway.Sent{}, err
	}
	return c.landed(t, result), nil
}

// landed records where a post landed. When the connector's auto-thread policy routed it into a thread it just created, the result
// names the thread; the conversation was keyed on the parent, so this is the only place the link learns where the reply went.
func (c *conn) landed(t target, result wire.Result) gateway.Sent {
	sent := gateway.Sent{IDs: ids(result.MessageID)}
	if result.ThreadID == "" || result.ThreadName == "" {
		return sent
	}
	thread := t.chat.ID + ":" + result.ThreadID
	c.mu.Lock()
	c.threads.put(thread, result.ThreadName)
	c.prospective.drop(key(gateway.Chat{ID: t.chat.ID, Thread: result.ThreadID}))
	c.mu.Unlock()
	c.state.memory.attest(thread)
	if t.chat.Thread == "" {
		sent.Thread = result.ThreadID
	}
	return sent
}

// ids wraps a non-blank message ID.
func ids(id string) []string {
	if id == "" {
		return nil
	}
	return []string{id}
}

// anchor places one send or media frame, in place. The reply is mirrored into metadata for senders that thread on it, and a frame
// for a thread the connector's auto-thread policy has yet to create anchors on the message the thread will hang from. On Slack, in
// flat mode a direct chat reply drops the anchor, mirror included, and posts at the chat root; otherwise a surviving anchor moves
// into the thread metadata, the only place the connector's Slack sender threads on, and link preview choices ride along when
// configured.
func (c *conn) anchor(t target, reply string, md *wire.Metadata) string {
	md.ReplyTo = reply
	if t.prospective && md.ReplyTo == "" {
		md.ReplyTo = t.route.Last
	}
	if t.platform != "slack" {
		return reply
	}
	if reply != "" && t.route.Kind == "dm" && md.ThreadID == "" && !c.settings.replyInThread {
		reply, md.ReplyTo = "", ""
	}
	if reply != "" && md.ThreadID == "" {
		md.ThreadID = reply
	}
	md.UnfurlLinks, md.UnfurlMedia = c.settings.unfurlLinks, c.settings.unfurlMedia
	return reply
}

// status applies the Slack status anchor to a typing frame. Slack's status line lives in a thread, and a top-level direct chat turn
// names none, so it sits on the chat's latest message.
func (c *conn) status(t target, md *wire.Metadata) {
	if t.platform == "slack" && md.ThreadID == "" && t.route.Kind == "dm" {
		md.ThreadID = t.route.Last
	}
}

// hints returns the block formatting hints for t: only for a chat app whose connector renders blocks and that the operator listed.
func (c *conn) hints(t target) *wire.Hints {
	if !t.descriptor.Blocks {
		return nil
	}
	hints := wire.Hints{Rich: slices.Contains(c.settings.rich, t.platform), Markdown: slices.Contains(c.settings.markdown, t.platform)}
	if !hints.Rich && !hints.Markdown {
		return nil
	}
	return &hints
}

// vouch refuses a destination the link has no provenance for: not the home chat, not a chat that wrote here, not a thread the link or
// the connector created. The connector refuses such a frame too, but the link must not silently ask. A thread is the destination on
// chat apps whose threads are channels, so it needs a provenance of its own, bound to its parent.
func (c *conn) vouch(t target) error {
	home := address(c.link.Config.GetString(gatewayconfig.Home(connectorconfig.Name)))
	homeID := c.canonical(home.ID)
	known := func(entry string) bool {
		return c.state.memory.attests(entry) || home.ID != "" && (entry == homeID || home.Thread != "" && entry == homeID+":"+home.Thread)
	}
	id := c.canonical(t.chat.ID)
	if known(id) {
		_, raw := c.split(t.chat.ID)
		thread := t.chat.Thread
		c.mu.Lock()
		pending := c.prospective.has(key(t.chat))
		c.mu.Unlock()
		if thread == "" || thread == raw || pending || known(id+":"+thread) {
			return nil
		}
		return gateway.Refuse(fmt.Errorf("Refused to send to thread %s of %s: the chat is known but this link has no record of that thread, and the "+
			"thread is the destination.", thread, t.chat.ID))
	}
	// A Telegram @username resolves only when sent, and the connector, which holds the token, authorizes it then.
	if _, raw := c.split(t.chat.ID); t.platform == "telegram" && strings.HasPrefix(raw, "@") {
		return nil
	}
	return gateway.Refuse(fmt.Errorf("Refused to send to %s: this link has no record of that destination. Use a chat that wrote to this agent, "+
		"a thread it opened there, or the home chat.", t.chat.ID))
}

// canonical returns the namespaced form of a chat ID.
func (c *conn) canonical(id string) string {
	if id == "" {
		return ""
	}
	platform, raw := c.split(id)
	return chatID(platform, raw)
}

// files sends each attachment through the connector's media op, the first carrying the text as its caption.
func (c *conn) files(ctx context.Context, t target, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	var failed []error
	for i, file := range out.Files {
		caption, reply := "", ""
		if i == 0 {
			caption, reply = out.Text, out.Reply
		}
		posted, err := c.medium(ctx, t, file, caption, reply)
		sent.IDs = append(sent.IDs, posted.IDs...)
		if err != nil {
			var refused *gateway.Refusal
			if errors.As(err, &refused) {
				return sent, err
			}
			failed = append(failed, err)
		}
	}
	return sent, errors.Join(failed...)
}

// medium sends one attachment by reference: a public URL as is, a local file after uploading it to the connector. Without the media
// op the attachment falls back to text: its link, or a notice that it could not be sent. A local file the op failed to deliver gets
// the notice too, and the send still reports the failure so nobody records a dropped attachment as sent.
func (c *conn) medium(ctx context.Context, t target, file gateway.File, caption, reply string) (gateway.Sent, error) {
	name := cmp.Or(file.Name, file.Path, file.URL)
	if !t.descriptor.Supports(wire.OpMedia) {
		if file.Path == "" && file.URL != "" {
			return c.post(ctx, t, strings.TrimSpace(caption+"\n"+file.URL), reply)
		}
		return c.post(ctx, t, strings.TrimSpace(caption+"\n"+undelivered(name)), reply)
	}
	source := file.URL
	if file.Path != "" {
		uploaded, err := c.media.Upload(ctx, file.Path, file.Name)
		if err != nil {
			return c.dropped(ctx, t, name, caption, reply, err.Error())
		}
		source = uploaded
	}
	md := c.metadata(t)
	reply = c.anchor(t, reply, md)
	action := wire.Action{Op: wire.OpMedia, MediaKind: mediaKind(file.Kind), Source: source, Content: wire.Text(caption), ReplyTo: reply,
		Filename: file.Name, Metadata: md}
	result := c.request(ctx, t, action)
	switch {
	case result.Ambiguous:
		// The answer was lost, so the attachment may well have arrived: neither a notice nor a resend.
		c.link.Log().Warn().Str("chat", t.chat.ID).Str("error", result.Error).Msg("The connector did not confirm an attachment")
		return gateway.Sent{}, nil
	case result.Declined():
		return gateway.Sent{}, fault("attachment", result)
	case !result.Success && file.Path == "":
		return c.post(ctx, t, strings.TrimSpace(caption+"\n"+file.URL), reply)
	case !result.Success:
		return c.dropped(ctx, t, name, caption, reply, cmp.Or(result.Error, "the connector did not deliver it"))
	}
	return c.landed(t, result), nil
}

// dropped posts the could-not-send notice for an attachment and reports it as not delivered.
func (c *conn) dropped(ctx context.Context, t target, name, caption, reply, why string) (gateway.Sent, error) {
	sent, err := c.post(ctx, t, strings.TrimSpace(caption+"\n"+undelivered(name)), reply)
	if err != nil {
		return sent, err
	}
	return sent, fmt.Errorf("The attachment %s was not delivered: %s.", name, strings.TrimSuffix(why, "."))
}

// undelivered is the notice shown in place of an attachment that could not be sent.
func undelivered(name string) string {
	return "📎 " + filename(name) + " could not be sent here."
}

// mediaKind maps an attachment kind to the connector's media kinds.
func mediaKind(kind string) string {
	switch kind {
	case gateway.Image, gateway.Animation, gateway.Sticker:
		return "image"
	case gateway.Voice:
		return "voice"
	case gateway.Audio:
		return "audio"
	case gateway.Video:
		return "video"
	}
	return "document"
}

// Edit implements gateway.Editor.
func (c *conn) Edit(ctx context.Context, chat gateway.Chat, id string, out gateway.Outgoing) error {
	t, err := c.target(chat)
	if err != nil {
		return err
	}
	if len(out.Buttons) == 0 && len(out.List) == 0 {
		c.settled(id)
	}
	md := c.metadata(t)
	md.Hints = c.hints(t)
	return fault("edit", c.request(ctx, t, wire.Action{Op: wire.OpEdit, MessageID: id, Content: wire.Text(out.Text), Metadata: md}))
}

// Delete implements gateway.Deleter for connectors that advertise deletes.
func (c *conn) Delete(ctx context.Context, chat gateway.Chat, id string) error {
	t, err := c.target(chat)
	if err != nil {
		return err
	}
	if !t.descriptor.Supports(wire.OpDelete) {
		return errors.New("This chat app cannot delete messages through the connector.")
	}
	return fault("deletion", c.request(ctx, t, wire.Action{Op: wire.OpDelete, MessageID: id, Metadata: c.metadata(t)}))
}

// Typing implements gateway.Typer with the connector's default indicator.
func (c *conn) Typing(ctx context.Context, chat gateway.Chat) error {
	return c.typing(ctx, chat, nil)
}

// ShowStatus implements gateway.StatusLine. Only Slack renders a text status line; other chat apps show a bare indicator, so their
// status text is dropped. An empty text clears Slack's status, which otherwise persists.
func (c *conn) ShowStatus(ctx context.Context, chat gateway.Chat, text string) error {
	platform, _ := c.split(chat.ID)
	if platform != "slack" {
		return nil
	}
	return c.typing(ctx, chat, wire.Text(text))
}

// typing sends one typing frame; content nil shows the default indicator.
func (c *conn) typing(ctx context.Context, chat gateway.Chat, content *string) error {
	t, err := c.target(chat)
	if err != nil {
		return err
	}
	if !t.descriptor.Supports(wire.OpTyping) {
		return errors.New("This chat app shows no typing indicator through the connector.")
	}
	md := c.metadata(t)
	c.status(t, md)
	return fault("typing indicator", c.request(ctx, t, wire.Action{Op: wire.OpTyping, Content: content, Metadata: md}))
}

// React implements gateway.Reactor.
func (c *conn) React(ctx context.Context, chat gateway.Chat, id, emoji string) error {
	return c.react(ctx, chat, id, emoji, false)
}

// Unreact implements gateway.Reactor.
func (c *conn) Unreact(ctx context.Context, chat gateway.Chat, id, emoji string) error {
	return c.react(ctx, chat, id, emoji, true)
}

// react adds or removes the bot's reaction. Reactions are cosmetic, and Telegram takes only a curated set, so completion marks are
// swapped for ones it accepts with the same sense.
func (c *conn) react(ctx context.Context, chat gateway.Chat, id, emoji string, remove bool) error {
	t, err := c.target(chat)
	if err != nil {
		return err
	}
	if !t.descriptor.Supports(wire.OpReact) || id == "" {
		return errors.New("This chat app takes no reactions through the connector.")
	}
	if swapped, ok := telegramMarks()[emoji]; ok && t.platform == "telegram" {
		emoji = swapped
	}
	return fault("reaction", c.request(ctx, t, wire.Action{Op: wire.OpReact, MessageID: id, Emoji: emoji, Remove: remove, Metadata: c.metadata(t)}))
}

// Thread implements gateway.Threader: a channel thread on Discord (anchored on under when set), a forum topic on Telegram, a named
// root message on Slack.
func (c *conn) Thread(ctx context.Context, chat gateway.Chat, under, name string) (gateway.Chat, error) {
	t, err := c.target(gateway.Chat{ID: chat.ID, Kind: chat.Kind, Title: chat.Title, Scope: chat.Scope})
	if err != nil {
		return gateway.Chat{}, err
	}
	if !t.descriptor.Supports(wire.OpThreadCreate) {
		return gateway.Chat{}, errors.New("This chat app cannot create threads through the connector.")
	}
	name = cmp.Or(cut(strings.Join(strings.Fields(name), " "), threadNameLimit), "handoff")
	result := c.request(ctx, t, wire.Action{Op: wire.OpThreadCreate, MessageID: under, ThreadName: name, Metadata: c.metadata(t)})
	if err := fault("new thread", result); err != nil {
		return gateway.Chat{}, err
	}
	thread := cmp.Or(result.ThreadID, result.MessageID)
	if thread == "" {
		return gateway.Chat{}, errors.New("The connector created a thread but did not say which.")
	}
	c.mu.Lock()
	c.threads.put(chat.ID+":"+thread, name)
	c.mu.Unlock()
	c.state.memory.attest(chat.ID + ":" + thread)
	return gateway.Chat{ID: chat.ID, Kind: chat.Kind, Title: chat.Title, Scope: chat.Scope, Thread: thread, Topic: name}, nil
}

// Rename implements gateway.Renamer. The connector keeps the human-rename-wins guard: for a thread it created it compares against
// its own memory of the name it gave, so the link need not reproduce that name exactly; for any other thread the rename applies only
// while the thread still carries from.
func (c *conn) Rename(ctx context.Context, chat gateway.Chat, from, to string) error {
	to = cut(strings.Join(strings.Fields(to), " "), threadNameLimit)
	if to == "" || chat.Thread == "" {
		return nil
	}
	t, err := c.target(gateway.Chat{ID: chat.ID})
	if err != nil {
		return err
	}
	if !t.descriptor.Supports(wire.OpThreadRename) {
		return errors.New("This chat app cannot rename threads through the connector.")
	}
	action := wire.Action{Op: wire.OpThreadRename, MessageID: chat.Thread, ThreadName: to, Metadata: c.metadata(t)}
	c.mu.Lock()
	_, created := c.threads.get(chat.ID + ":" + chat.Thread)
	c.mu.Unlock()
	switch {
	case created:
		action.OnlyIfConnectors = true
	case from != "":
		action.OnlyIfName = wire.Text(from)
	}
	return fault("thread rename", c.request(ctx, t, action))
}

// Tasks implements gateway.Tasker with the connector's task card op. Slack cards are thread replies, so a Slack chat needs a thread
// or a message to anchor on.
func (c *conn) Tasks(ctx context.Context, chat gateway.Chat, _ string, tasks []gateway.Task) error {
	t, err := c.target(chat)
	if err != nil {
		return err
	}
	if !t.descriptor.Supports(wire.OpTaskCard) {
		return errors.New("This chat app shows no task cards through the connector.")
	}
	md := c.metadata(t)
	if t.platform == "slack" {
		if md.ThreadID == "" {
			md.ThreadTS = t.route.Last
		}
		if md.ThreadID == "" && md.ThreadTS == "" {
			return errors.New("A Slack task card needs a thread to post in.")
		}
	}
	marker := key(chat)
	c.mu.Lock()
	card, _ := c.cards.get(marker)
	if card == "" {
		card = "turn:" + cmp.Or(chat.Thread, t.route.Last, "root")
		c.cards.put(marker, card)
	}
	c.mu.Unlock()
	chunks := make([]wire.Chunk, 0, len(tasks))
	for _, task := range tasks {
		status := "in_progress"
		switch task.Status {
		case gateway.TaskDone:
			status = "complete"
		case gateway.TaskFailed:
			status = "error"
		}
		chunks = append(chunks, wire.Chunk{ID: task.ID, Title: task.Title, Status: status})
	}
	return fault("task card", c.request(ctx, t, wire.Action{Op: wire.OpTaskCard, Card: card, Chunks: chunks, Metadata: md}))
}

// TasksDone implements gateway.Tasker: the card stream is sealed with the same identity it opened under.
func (c *conn) TasksDone(ctx context.Context, chat gateway.Chat) {
	marker := key(chat)
	c.mu.Lock()
	card, _ := c.cards.get(marker)
	c.cards.drop(marker)
	c.mu.Unlock()
	t, err := c.target(chat)
	if card == "" || err != nil || !t.descriptor.Supports(wire.OpTaskCard) {
		return
	}
	if err := fault("task card", c.request(ctx, t, wire.Action{Op: wire.OpTaskCardStop, Card: card, Metadata: c.metadata(t)})); err != nil {
		c.link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Could not seal the connector task card")
	}
}
