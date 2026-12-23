package gateway

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	connectorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/wire"
)

// promptLife is how long a prompt waits for a press. The wire timeout is advisory; expiry is enforced here.
const promptLife = time.Hour

// labelLimit caps a native choice label.
const labelLimit = 75

// optionShape is the option ID alphabet the connector's callback codec accepts. Every option's press carries
// "hp1:<prompt>:<option>", which must fit Telegram's 64-byte callback data.
var optionShape = lazyRegexp(`^[A-Za-z0-9_.-]{1,32}$`)

// styles returns the map from button styles to the connector's style hints.
var styles = sync.OnceValue(func() map[string]string {
	return map[string]string{gateway.ButtonGo: "success", gateway.ButtonMain: "primary", gateway.ButtonStop: "danger"}
})

// prompt is a message whose choices wait for a press.
type prompt struct {
	chat gateway.Chat
	// Button payload of each option.
	options map[string]string
	// Message the prompt was posted as, once known.
	message string
	expires time.Time
}

// ask sends a message with choices: native controls through the prompt op when the connector renders it for this chat app, else
// numbered choices that a typed number answers. Link buttons have no native form, so they become links in the text.
func (c *conn) ask(ctx context.Context, t target, out gateway.Outgoing) (gateway.Sent, error) {
	text := out.Text
	var choices []gateway.Button
	for _, button := range slices.Concat(slices.Concat(out.Buttons...), out.List) {
		if button.URL != "" {
			text += "\n[" + button.Label + "](" + button.URL + ")"
			continue
		}
		choices = append(choices, button)
	}
	if len(choices) == 0 {
		return c.post(ctx, t, text, out.Reply)
	}
	if t.descriptor.Supports(wire.OpPrompt) {
		if sent, ok, err := c.native(ctx, t, text, out.Reply, choices); ok {
			return sent, err
		}
	}
	return c.numbered(ctx, t, text, out.Reply, choices)
}

// native sends the prompt op. It reports false when the op failed for any reason but a refusal of the destination, so the caller
// falls back to numbered text; a refusal is surfaced instead, since a fallback would deliver to the chat the connector refused.
func (c *conn) native(ctx context.Context, t target, text, reply string, choices []gateway.Button) (gateway.Sent, bool, error) {
	options := make([]wire.Option, 0, len(choices))
	values := map[string]string{}
	kind := "choice"
	for i, choice := range choices {
		id := optionID(choice.Data, i, values)
		values[id] = choice.Data
		if choice.Style == gateway.ButtonGo || choice.Style == gateway.ButtonStop {
			kind = "approval"
		}
		options = append(options, wire.Option{ID: id, Label: cut(choice.Label, labelLimit), Style: styles()[choice.Style]})
	}
	id := c.mint(t.chat, values)
	md := c.metadata(t)
	// Prompt metadata is forwarded as is: only the flat Slack direct chat drops the reply anchor.
	if t.platform == "slack" && t.route.Kind == "dm" && md.ThreadID == "" && !c.settings.replyInThread {
		reply = ""
	}
	// The wire timeout is advisory; this link enforces the expiry itself.
	result := c.request(ctx, t, wire.Action{Op: wire.OpPrompt, Content: wire.Text(text), PromptKind: kind, PromptID: id, Options: options,
		Timeout: int(promptLife / time.Second), ReplyTo: reply, Metadata: md})
	if !result.Success {
		// A card that never rendered must not capture the next unrelated message as its answer.
		c.mu.Lock()
		delete(c.prompts, id)
		c.mu.Unlock()
		if result.Declined() {
			return gateway.Sent{}, true, fault("prompt", result)
		}
		c.link.Log().Debug().Str("chat", t.chat.ID).Str("error", result.Error).Msg("The connector could not render a prompt; sending numbered choices")
		return gateway.Sent{}, false, nil
	}
	c.mu.Lock()
	if p := c.prompts[id]; p != nil {
		p.message = result.MessageID
	}
	c.mu.Unlock()
	return gateway.Sent{IDs: ids(result.MessageID)}, true, nil
}

// numbered sends the choices as a numbered list and waits for a typed number in the same chat.
func (c *conn) numbered(ctx context.Context, t target, text, reply string, choices []gateway.Button) (gateway.Sent, error) {
	values := map[string]string{}
	var lines strings.Builder
	lines.WriteString(text)
	lines.WriteString("\n")
	for i, choice := range choices {
		number := strconv.Itoa(i + 1)
		values[number] = choice.Data
		fmt.Fprintf(&lines, "\n%s. %s", number, choice.Label)
	}
	lines.WriteString("\n\nReply with the number of your choice.")
	sent, err := c.post(ctx, t, lines.String(), reply)
	if err != nil {
		return sent, err
	}
	now := time.Now()
	c.mu.Lock()
	// Numbered prompts nobody answered expire here, so abandoned ones cannot accumulate.
	for marker, p := range c.typed {
		if now.After(p.expires) {
			delete(c.typed, marker)
		}
	}
	c.typed[key(t.chat)] = &prompt{chat: t.chat, options: values, message: sent.ID(), expires: now.Add(promptLife)}
	c.mu.Unlock()
	return sent, nil
}

// optionID derives a stable option ID from a button payload's last segment, or a positional one when that does not fit the codec.
func optionID(data string, i int, used map[string]string) string {
	id := data
	if at := strings.LastIndex(data, ":"); at >= 0 {
		id = data[at+1:]
	}
	if _, taken := used[id]; optionShape().MatchString(id) && !taken {
		return id
	}
	for n := i; ; n++ {
		if id = "o" + strconv.Itoa(n); used[id] == "" {
			return id
		}
	}
}

// mint registers a prompt and returns its ID: this process's marker, then eight random hex digits.
func (c *conn) mint(chat gateway.Chat, options map[string]string) string {
	var raw [4]byte
	rand.Read(raw[:])
	id := c.nonce + "." + hex.EncodeToString(raw[:])
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for held, p := range c.prompts {
		if now.After(p.expires) {
			delete(c.prompts, held)
		}
	}
	c.prompts[id] = &prompt{chat: chat, options: options, expires: now.Add(promptLife)}
	return id
}

// mine reports whether this process minted a prompt ID.
func (c *conn) mine(id string) bool {
	head, _, marked := strings.Cut(id, ".")
	return !marked || head == c.nonce
}

// pressed turns a press on one of this link's prompts into the gateway button press to deliver, and reports whether the event was a
// prompt answer. Every prompt answer is consumed, whoever owns it: the connector fans a Discord press out to every agent of the tenant,
// so a prompt another agent minted is ignored silently, as is a repeat press on one already settled here. A press consumed here
// without a session to reach gives no message.
func (c *conn) pressed(answer *wire.Answer, message gateway.Message) (*gateway.Message, bool) {
	if answer == nil || answer.Prompt == "" || answer.Option == "" {
		return nil, false
	}
	if !c.mine(answer.Prompt) {
		c.link.Log().Debug().Str("prompt", answer.Prompt).Msg("Ignored a press on a prompt another agent sent")
		return nil, true
	}
	c.mu.Lock()
	settled := c.answered.has(answer.Prompt)
	p := c.prompts[answer.Prompt]
	if p != nil && time.Now().After(p.expires) {
		delete(c.prompts, answer.Prompt)
		p = nil
	}
	c.mu.Unlock()
	switch {
	case settled:
		c.link.Log().Debug().Str("prompt", answer.Prompt).Msg("Ignored a repeat press on a settled prompt")
		return nil, true
	case p == nil:
		c.notice(message.Chat, "This prompt is no longer waiting for an answer.")
		return nil, true
	}
	// The connector forwards Discord presses unchecked, so a presser whose messages never reached this agent answers only as an
	// approver or admin. The prompt stays open for the people who may answer it.
	if platform, _ := c.split(p.chat.ID); platform == "discord" && !c.apps.admitted(c.state, message.From.ID) && !c.authorized(message.From, p.chat) {
		c.notice(p.chat, "Only the person who asked, an approver or an admin can answer this prompt.")
		return nil, true
	}
	data, ok := p.options[answer.Option]
	if !ok {
		c.notice(p.chat, "That choice is no longer offered on this prompt.")
		return nil, true
	}
	return &gateway.Message{Chat: p.chat, From: message.From, Mentioned: true, Profile: message.Profile,
		Press: &gateway.Press{Data: data, Message: cmp.Or(answer.Message, p.message), Token: answer.Prompt}}, true
}

// deliver hands a consumed prompt answer to the gateway, which calls taken once the press reached its session. taken is called at once
// when the press stopped here.
func (c *conn) deliver(press *gateway.Message, taken func(error)) {
	if press == nil {
		taken(nil)
		return
	}
	press.Taken = taken
	c.link.Receive(*press)
}

// pick turns a typed number answering a numbered prompt into a button press.
func (c *conn) pick(message gateway.Message) gateway.Message {
	marker := key(message.Chat)
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.typed[marker]
	if p == nil {
		return message
	}
	if time.Now().After(p.expires) {
		delete(c.typed, marker)
		return message
	}
	data, ok := p.options[strings.TrimSuffix(strings.TrimSpace(message.Text), ".")]
	if !ok {
		return message
	}
	delete(c.typed, marker)
	// The token lets the gateway's feedback for the press reach the chat, as it does for a native press.
	token := "typed:" + marker
	c.answered.put(token, p.chat)
	message.Press, message.Text = &gateway.Press{Data: data, Message: p.message, Token: token}, ""
	return message
}

// settled closes the prompt posted as message id once the gateway edited its buttons away.
func (c *conn) settled(id string) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for held, p := range c.prompts {
		if p.message == id {
			delete(c.prompts, held)
			c.answered.put(held, p.chat)
		}
	}
	for marker, p := range c.typed {
		if p.message == id {
			delete(c.typed, marker)
		}
	}
}

// authorized reports whether a person is a listed approver or a command admin of the connector chat app.
func (c *conn) authorized(from gateway.Person, chat gateway.Chat) bool {
	cfg := c.link.Config
	admins := accessconfig.CommandAdmins
	if chat.Kind == gateway.Group || chat.Kind == gateway.Channel {
		admins = accessconfig.GroupCommandAdmins
	}
	listed := slices.Concat(cfg.GetStringSlice(approvalsconfig.Approvers), cfg.GetStringSlice(accessconfig.Of(connectorconfig.Key, admins)))
	who := aliases(append([]string{from.ID}, from.Aliases...)...)
	return slices.ContainsFunc(listed, func(id string) bool {
		id = strings.TrimSpace(id)
		return id != "" && id != "*" && slices.Contains(who, id)
	})
}

// Acknowledge implements gateway.Acknowledger: the connector's prompt message cannot be edited across chat apps, so feedback for a
// press goes into the chat as its own message, keeping the audit trail a native edit would give.
func (c *conn) Acknowledge(ctx context.Context, press gateway.Press, text string) error {
	if strings.TrimSpace(text) == "" || press.Token == "" {
		return nil
	}
	c.mu.Lock()
	chat, ok := c.answered.get(press.Token)
	if p := c.prompts[press.Token]; p != nil {
		chat, ok = p.chat, true
	}
	c.mu.Unlock()
	if !ok {
		return nil
	}
	t, err := c.target(chat)
	if err != nil {
		return err
	}
	_, err = c.post(ctx, t, text, "")
	return err
}

// notice posts a short notice to chat, logging a failure.
func (c *conn) notice(chat gateway.Chat, text string) {
	t, err := c.target(chat)
	if err == nil {
		_, err = c.post(c.ctx, t, text, "")
	}
	if err != nil {
		c.link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Could not post a connector prompt notice")
	}
}
