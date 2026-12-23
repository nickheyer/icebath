package server

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Delivery strip limits: failed messages stay listed this long after their last change, and previews keep this many runes.
const (
	failedShown  = 24 * time.Hour
	previewRunes = 140
)

// Waiting is one unsettled message a bot sent to a local teammate, as the sender's delivery strip shows it.
type Waiting struct {
	Delivery mail.Delivery
	// Strip state: queued, claimed, working, waiting_on_you, or failed
	State string
	// Prompt kind the target waits on for waiting_on_you: approval or clarify
	WaitingOn string
	// Reason code and error for failed; unknown_outcome means the target may have acted, so it must not be resent
	Reason, Error string
	// Single-line preview of the message body
	Preview string
}

// Deliveries returns the unsettled messages a bot sent to its local teammates, newest change first, with what each teammate is doing
// with them. words names the sending bot, or the caller's own bot when empty.
func (v *Verbs) Deliveries(ctx context.Context, from From, words string) (roster.Bot, []Waiting, error) {
	var bot roster.Bot
	if strings.TrimSpace(words) == "" {
		name := v.settings(from).Profile()
		me, ok := v.bots.Here(name)
		if !ok {
			return roster.Bot{}, nil, refuse(relay.CodeNoBot, "Profile %s is not a bot. Name a bot, or run /bots add %s first.", name, name)
		}
		bot = me
	} else {
		var err error
		if bot, err = v.local(ctx, words); err != nil {
			return roster.Bot{}, nil, err
		}
		if err := v.reach(from, bot.Profile); err != nil {
			return roster.Bot{}, nil, err
		}
	}
	found, err := v.store.Sent(ctx, bot.Profile, time.Now().Add(-failedShown))
	if err != nil {
		return roster.Bot{}, nil, err
	}
	waits := map[string]string{}
	out := make([]Waiting, 0, len(found))
	for _, d := range found {
		row := Waiting{Delivery: d, Preview: preview(d.Message)}
		switch d.Status {
		case mail.Failed, mail.Refused, mail.Cancelled, mail.Ambiguous:
			row.State, row.Error = "failed", strs.Head(d.Error, 500)
			switch d.Status {
			case mail.Ambiguous:
				row.Reason = mail.Unsure
			case mail.Cancelled:
				row.Reason = strs.Filled(d.Reason, "cancelled")
			default:
				row.Reason = strs.Filled(d.Reason, mail.Unknown)
			}
		case mail.Running:
			waiting, ok := waits[d.Target]
			if !ok {
				waiting = v.relay.Waits(ctx, d.Target)
				waits[d.Target] = waiting
			}
			row.State = "working"
			if waiting != "" {
				row.State, row.WaitingOn = "waiting_on_you", waiting
			}
		case mail.Queued:
			// A message requeued for its one retry after a transient failure is held by the target but not running yet.
			row.State = "queued"
			if d.Tries > 0 && d.Run == "" {
				row.State = "claimed"
			}
		default:
			continue
		}
		out = append(out, row)
	}
	return bot, out, nil
}

// preview returns the message body as a single line without the no-reply marker, clipped for the delivery strip.
func preview(message string) string {
	return strs.Clip(strs.Line(strings.Replace(message, roster.NoReply, "", 1)), previewRunes-3)
}

// States returns the live target state of each unsettled delivery in found that has one, keyed by delivery ID.
func (v *Verbs) States(ctx context.Context, found ...mail.Delivery) map[string]string {
	out := map[string]string{}
	seen := map[string]string{}
	for _, d := range found {
		switch {
		case mail.Ended(d.Status):
			continue
		case d.Target == "":
			if state := v.relay.StateOf(ctx, d); state != "" {
				out[d.ID] = state
			}
			continue
		}
		state, ok := seen[d.Target]
		if !ok {
			state = v.relay.State(ctx, d.Target)
			seen[d.Target] = state
		}
		out[d.ID] = state
	}
	return out
}

// Receipt returns the HTTP receipt of d with its target's live state and its reason in the caller's language.
func (v *Verbs) Receipt(ctx context.Context, d mail.Delivery) mail.Receipt {
	receipt := d.Receipt()
	receipt.State, receipt.ReasonWords = v.relay.StateOf(ctx, d), ReasonWords(ctx, d.Reason)
	return receipt
}

// Sync replaces the bots a relaying client reaches on its other connections and returns how many rows it kept. The relayed roster serves
// every profile, so a caller scoped to one profile cannot replace it.
func (v *Verbs) Sync(ctx context.Context, from From, rows []mail.Link) (int, error) {
	if from.Scoped {
		return 0, refuse(relay.CodeDenied, "The relayed bot roster serves every profile, so only a connection that reaches every profile can "+
			"replace it.")
	}
	before, _, err := v.store.Links(ctx)
	if err != nil {
		return 0, err
	}
	count, err := v.store.Sync(ctx, rows)
	if err != nil {
		return 0, err
	}
	after, _, err := v.store.Links(ctx)
	if err != nil {
		return count, err
	}
	if rosterLine(before) != rosterLine(after) {
		log.Info().Str("before", rosterLine(before)).Str("after", rosterLine(after)).Msg("Relayed bot roster changed")
		v.relay.Changed()
	}
	return count, nil
}

// rosterLine summarizes a relayed roster for change detection and logs.
func rosterLine(links []mail.Link) string {
	parts := make([]string, len(links))
	for i, link := range links {
		online := "?"
		if link.Online != nil {
			online = map[bool]string{true: "on", false: "off"}[*link.Online]
		}
		parts[i] = link.Connection + "/" + link.Profile + "=" + link.Handle + ":" + link.Title + ":" + online
	}
	return strings.Join(parts, " ")
}

// Drain claims the relayed messages waiting for a client and returns them with the claimed ones that still have no reply. A caller
// scoped to one profile carries only the messages that profile's bot sent.
func (v *Verbs) Drain(ctx context.Context, from From) ([]relay.Carried, error) {
	return v.relay.Drain(ctx, v.bearer(from))
}

// Outbox calls tell with the counts of relayed messages waiting for a client, claimed without a reply, and claimed with a stop to
// forward, once at start and again whenever they change, until ctx ends. A caller scoped to one profile counts only that profile's.
func (v *Verbs) Outbox(ctx context.Context, from From, tell func(mail.Outbox) error) error {
	last := mail.Outbox{Pending: -1}
	for {
		// Subscribe before reading so a write during the read wakes the next pass.
		stirred, shifted := v.store.Stirred(), v.host.Shifted()
		counts, err := v.store.Relayed(ctx, v.bearer(from))
		if err != nil {
			return err
		}
		if counts != last {
			if err := tell(counts); err != nil {
				return err
			}
			last = counts
		}
		select {
		case <-ctx.Done():
			return nil
		case <-stirred:
		case <-shifted:
		}
	}
}

// Reply records the reply or error a relaying client got for a relayed message. The first answer stands.
func (v *Verbs) Reply(ctx context.Context, from From, id, reply, problem, reason string) (mail.Delivery, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	if !mail.Shaped(id) {
		return mail.Delivery{}, refuse(relay.CodeInvalid, "Message IDs must be 32 to 64 lowercase hex digits.")
	}
	found, err := v.store.Delivery(ctx, id)
	if err != nil {
		return mail.Delivery{}, err
	}
	if found.Link == "" {
		return mail.Delivery{}, refuse(relay.CodeInvalid, "Message %s was not relayed through a client, so it takes no client reply.", id)
	}
	if err := v.reach(from, found.Author.Profile); err != nil {
		return mail.Delivery{}, err
	}
	return v.relay.Reply(ctx, found, reply, problem, reason)
}

// Carry is a message a relaying client carries here from a bot on another connection.
type Carry struct {
	// Envelope ID, reused as the delivery ID
	ID string
	// Target bot handle or profile name here
	Bot string
	// Body the sender wrote
	Text string
	// Sender handle, display name, and the connection ID the client uses for the sender's icebath
	Handle, Name, Connection string
	Hops                     int
}

// Deliver admits a message a relaying client carries from a bot on another connection, stamped with the target that routes a reply back
// through the client, and optionally waits up to wait for its outcome.
func (v *Verbs) Deliver(ctx context.Context, from From, carry Carry, wait time.Duration) (mail.Delivery, bool, error) {
	id := strings.ToLower(strings.TrimSpace(carry.ID))
	if !mail.Shaped(id) {
		return mail.Delivery{}, false, refuse(relay.CodeInvalid, "Message IDs must be 32 to 64 lowercase hex digits.")
	}
	handle, connection := strings.TrimPrefix(strings.TrimSpace(carry.Handle), "@"), strings.TrimSpace(carry.Connection)
	if !mail.Linkable(handle) || !mail.Linkable(connection) {
		return mail.Delivery{}, false, refuse(relay.CodeInvalid, "A relayed message requires its sender's handle and connection ID.")
	}
	bot, ok := v.bots.Here(mail.ProfileOf(strings.ToLower(strings.TrimPrefix(strings.TrimSpace(carry.Bot), "@"))))
	if !ok {
		return mail.Delivery{}, false, refuse(relay.CodeNoBot, "This icebath does not have a bot named %s.", strs.Typed(carry.Bot))
	}
	if err := v.reach(from, bot.Profile); err != nil {
		return mail.Delivery{}, false, err
	}
	text := strings.TrimSpace(carry.Text)
	if text == "" {
		return mail.Delivery{}, false, refuse(relay.CodeInvalid, "Provide the message text.")
	}
	author := mail.Author{Kind: mail.FromPeer, Handle: handle, Name: strs.Filled(strings.TrimSpace(carry.Name), handle), Via: connection,
		Bearer: v.bearer(from)}
	if carry.Hops > 0 && carry.Hops <= tools.MaxHops {
		author.Hops = carry.Hops
	}
	message := relay.Compose(author, bot, text)
	message.ID = id
	// Stamp the sender with the target the receiving bot can reply to: its bare form when unambiguous for that bot's profile, else
	// handle@connection.
	message.Text = roster.Said(author.Name, v.bots.Form(ctx, v.config.In(bot.Profile), connection, handle), text)
	sent, replayed, err := v.relay.Send(ctx, message)
	if err != nil || wait <= 0 || mail.Ended(sent.Status) {
		return sent, replayed, err
	}
	sent, err = v.relay.Wait(ctx, sent.ID, wait)
	return sent, replayed, err
}

// turnAuthor maps the author a sessions HTTP API caller claimed to the sender of its Bot Session message. No author is the profile's own
// user. A bot author stays bot-authored: "bot:<origin>/<handle>" or "bot:<handle>" names that remote bot, and the loop guard, hop limit
// and queue wait apply to it as to any bot message. Any other author is a person the message is attributed to.
func turnAuthor(name string, author tools.Author) mail.Author {
	switch {
	case author.ID == "" && author.Name == "":
		return mail.Author{Kind: mail.FromPerson, Profile: name, Handle: mail.HandleOf(name), Name: "You"}
	case !author.Bot:
		return mail.Author{Kind: mail.FromPerson, Handle: strs.Filled(author.ID, author.Name), Name: strs.Filled(author.Name, author.ID)}
	}
	out := mail.Author{Kind: mail.FromPeer, Hops: author.Hops}
	if id, ok := strings.CutPrefix(author.ID, "bot:"); ok {
		origin, handle, qualified := strings.Cut(id, "/")
		if !qualified {
			origin, handle = "", id
		}
		if handle = strings.ToLower(strings.TrimSpace(handle)); roster.Handled(handle) {
			out.Handle, out.Origin = handle, strings.TrimSpace(origin)
		}
	}
	out.Name = strs.Filled(author.Name, out.Handle, "a remote bot")
	return out
}

// Fields a session create aimed at the Bot Session may carry: the Bot Session runs on the profile's own model and prompt.
var botChatFields = []string{"title", "source"}

// BotChat returns the profile's Bot Session for a session create that names the Bot Session title, creating it the way a delivery
// would. It returns the create fields it cannot honor, sorted, instead of creating anything when there are any.
func (v *Verbs) BotChat(ctx context.Context, from From, fields []string) (*sessionsv1.Session, []string, error) {
	var refused []string
	for _, field := range fields {
		if !slices.Contains(botChatFields, field) {
			refused = append(refused, field)
		}
	}
	if len(refused) > 0 {
		slices.Sort(refused)
		return nil, slices.Compact(refused), nil
	}
	chat, err := v.relay.Chat(ctx, v.settings(from).Profile(), true)
	return chat, nil, err
}

// BotTurn admits text into the profile's Bot Session when session is the Bot Session or one of its continuations, and waits up to wait
// for its outcome. A bot author, such as a peer's bot sending through the sessions HTTP API, sends it as that remote bot under the loop
// guard and queue wait; any other caller sends it as the owner's own message. It reports false when session is not the Bot Session, so the
// caller runs the message as an ordinary session message instead.
func (v *Verbs) BotTurn(ctx context.Context, from From, session, text string, author tools.Author, wait time.Duration) (mail.Delivery, bool,
	error) {
	name := v.settings(from).Profile()
	chat, err := v.relay.Chat(ctx, name, false)
	if err != nil || chat == nil {
		return mail.Delivery{}, false, err
	}
	if session != chat.GetId() {
		store, err := v.host.Store(v.config.In(name))
		if err != nil {
			return mail.Delivery{}, false, err
		}
		lineage, err := store.Lineage(ctx, chat.GetId())
		if err != nil {
			return mail.Delivery{}, false, err
		}
		if !slices.Contains(lineage, session) {
			return mail.Delivery{}, false, nil
		}
	}
	if strings.TrimSpace(text) == "" {
		return mail.Delivery{}, true, refuse(relay.CodeInvalid, "Provide the message text.")
	}
	bot := roster.Bot{Profile: name, Handle: mail.HandleOf(name)}
	sender := turnAuthor(name, author)
	if sender.Profile == "" {
		sender.Bearer = v.bearer(from)
	}
	message := relay.Compose(sender, bot, strings.TrimSpace(text))
	sent, _, err := v.relay.Send(ctx, message)
	if err != nil || wait <= 0 || mail.Ended(sent.Status) {
		return sent, true, err
	}
	sent, err = v.relay.Wait(ctx, sent.ID, wait)
	return sent, true, err
}
