package gateway

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/wire"
)

// draft is the native draft stream of one chat's reply.
type draft struct {
	id   int64
	text string
	// stream marks a stream that is itself the message (Slack): the final answer seals it instead of posting a duplicate. Elsewhere a
	// draft is ephemeral and the final answer is a real send.
	stream bool
}

// sealing records the stream sealed in a chat and the chat's latest inbound message at the time, so a late draft frame of the same
// reply neither reopens a stream nor arms another seal.
type sealing struct {
	id   int64
	last string
}

// drafts reports whether the connector streams drafts for t's chat app. The op must be advertised, never assumed. Slack streams
// carry no link preview choices, so configured previews disable them there, as the native Slack app does.
func (c *conn) drafts(t target) bool {
	if !t.descriptor.Drafts || !t.descriptor.Supports(wire.OpDraft) {
		return false
	}
	return t.platform != "slack" || c.settings.unfurlLinks == nil && c.settings.unfurlMedia == nil
}

// Draft implements gateway.Drafter with the connector's draft op.
func (c *conn) Draft(ctx context.Context, chat gateway.Chat, text string) error {
	t, err := c.target(chat)
	if err != nil {
		return err
	}
	if !c.drafts(t) {
		return errors.New("This chat app does not stream drafts through the connector.")
	}
	marker := key(chat)
	c.mu.Lock()
	d, _ := c.streams.get(marker)
	if d == nil {
		if done, ok := c.sealed.get(marker); ok && done.last == t.route.Last {
			first := !c.swallowed.has(marker)
			c.swallowed.put(marker, struct{}{})
			c.mu.Unlock()
			// One late frame is the normal race; a live stream freezing now would mean something sealed it mid-reply.
			if first {
				c.link.Log().Warn().Str("chat", chat.ID).Int64("draft", done.id).Msg("Dropped a draft frame that arrived after its stream was sealed")
			}
			return nil
		}
		c.drafted++
		d = &draft{id: c.drafted, stream: t.platform == "slack"}
		c.streams.put(marker, d)
	}
	d.text = text
	id := d.id
	c.mu.Unlock()
	md := c.metadata(t)
	md.Hints = c.hints(t)
	open := false
	result := c.request(ctx, t, wire.Action{Op: wire.OpDraft, Draft: &id, Content: wire.Text(text), Final: &open, Metadata: md})
	if result.Success {
		return nil
	}
	if !result.Ambiguous {
		// A definite rejection disarms the stream, so the final answer goes out as a real send rather than a seal on a stream the
		// connector declared unusable. An unconfirmed frame may have landed, so the stream stays armed.
		c.mu.Lock()
		if held, _ := c.streams.get(marker); held == d {
			c.streams.drop(marker)
		}
		c.mu.Unlock()
	}
	return fault("draft", result)
}

// DraftRich implements gateway.RichDrafter for streams that are themselves the message (Slack): the connector streams the whole
// Markdown reply, so it gets all of it rather than the latest chunk. Elsewhere a draft shows the latest chunk.
func (c *conn) DraftRich(ctx context.Context, chat gateway.Chat, markdown string) bool {
	if platform, _ := c.split(chat.ID); platform != "slack" {
		return false
	}
	return c.Draft(ctx, chat, markdown) == nil
}

// absorb lets an open stream take the final answer. A Slack stream is sealed with it; an ephemeral draft is dropped so the answer
// posts as a real message. It reports false when the caller must post the answer itself.
func (c *conn) absorb(ctx context.Context, t target, content string) (gateway.Sent, bool, error) {
	marker := key(t.chat)
	c.mu.Lock()
	d, _ := c.streams.get(marker)
	if d != nil && !d.stream {
		c.streams.drop(marker)
		c.sealed.put(marker, sealing{id: d.id, last: t.route.Last})
	}
	c.mu.Unlock()
	if d == nil || !d.stream {
		return gateway.Sent{}, false, nil
	}
	return c.seal(ctx, t, marker, d, content)
}

// Abandon implements gateway.Abandoner: when a reply ended without a final message (stopped, failed or cut off), the chat's open stream
// is sealed with the text it shows, so it does not stay in the streaming state, and an ephemeral draft is only forgotten, since the chat
// app drops it by itself. The seal is recorded, so a late frame of the dead reply does not reopen the stream.
func (c *conn) Abandon(ctx context.Context, chat gateway.Chat, text string) error {
	t, err := c.target(chat)
	if err != nil {
		return err
	}
	_, _, err = c.absorb(ctx, t, text)
	return err
}

// seal closes a stream with content. An unconfirmed seal is sent once more: the connector answers a repeated final with the
// original message and never opens a second stream. A refusal of the destination is surfaced, never resent as a plain message; any
// other failure reports false so the answer posts as a plain message.
func (c *conn) seal(ctx context.Context, t target, marker string, d *draft, content string) (gateway.Sent, bool, error) {
	c.mu.Lock()
	if held, _ := c.streams.get(marker); held == d {
		c.streams.drop(marker)
	}
	c.sealed.put(marker, sealing{id: d.id, last: t.route.Last})
	c.mu.Unlock()
	md := c.metadata(t)
	md.Hints = c.hints(t)
	done := true
	action := wire.Action{Op: wire.OpDraft, Draft: &d.id, Content: wire.Text(content), Final: &done, Metadata: md}
	result := c.request(ctx, t, action)
	if result.Ambiguous {
		c.link.Log().Warn().Str("chat", t.chat.ID).Str("error", result.Error).Msg("The connector did not confirm a stream seal; sending it again")
		result = c.request(ctx, t, action)
	}
	switch {
	case result.Success:
		return gateway.Sent{IDs: ids(result.MessageID)}, true, nil
	case result.Declined():
		c.link.Log().Warn().Str("chat", t.chat.ID).Msg("The connector declined a stream seal; the answer is not sent another way")
		return gateway.Sent{}, true, fault("answer", result)
	}
	c.link.Log().Warn().Str("chat", t.chat.ID).Str("error", result.Error).Msg("Could not seal the connector stream; posting the answer as a message")
	return gateway.Sent{}, false, nil
}

// Finished implements gateway.Finisher. A stream whose reply ended without a final answer (stopped, reset or replaced) is sealed in
// place with the text already shown, so its live indicator ends and the next reply does not inherit it.
func (c *conn) Finished(ctx context.Context, chat gateway.Chat) {
	marker := key(chat)
	c.mu.Lock()
	d, _ := c.streams.get(marker)
	shown := ""
	if d != nil {
		shown = d.text
	}
	c.mu.Unlock()
	if d == nil {
		return
	}
	t, err := c.target(chat)
	if err != nil {
		return
	}
	if !d.stream {
		c.mu.Lock()
		if held, _ := c.streams.get(marker); held == d {
			c.streams.drop(marker)
		}
		c.sealed.put(marker, sealing{id: d.id, last: t.route.Last})
		c.mu.Unlock()
		return
	}
	if _, ok, err := c.seal(ctx, t, marker, d, shown); !ok || err != nil {
		c.link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Could not seal an abandoned connector stream")
	}
}
