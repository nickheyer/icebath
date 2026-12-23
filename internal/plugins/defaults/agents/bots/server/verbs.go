package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum wait duration per peer message-poll request before re-polling
const peerWait = time.Minute

// Default number of messages shown per bot detail view
const shown = 20

// Verbs implements the shared bot management and messaging operations for RPC, /bots, and the HTTP API.
type Verbs struct {
	config *config.Config
	store  *mail.Store
	bots   *roster.Roster
	relay  *relay.Relay
	host   *runner.Runner
	// Wakes Watch streams when these verbs change the roster or a bot session.
	moved moves
}

// From identifies the caller's profile, session, and access restrictions.
type From struct {
	Profile, Session string
	Limited, Chat    bool
	// Whether the caller may act only for its own profile: a profile API key, or a client connection with a ticket for one profile
	Scoped bool
}

// Listed combines a bot's roster entry with its Bot Session, message queue standing, and active work.
type Listed struct {
	Bot roster.Bot
	// The Bot Session. It stays nil before the first message and for a bot on a peer.
	Chat *sessionsv1.Session
	// Whether a reply is currently running or queued in the Bot Session
	Busy bool
	// Latest message preview in the Bot Session, populated only on single-bot views
	Preview string
	// Most recent user-visible session for this profile, nil if none or for peer bots
	Newest   *sessionsv1.Session
	Standing mail.Standing
	// Title of the active non-bot run on this profile, empty if idle
	Working string
	// Whether this bot belongs to the caller's profile
	Self bool
	// Live state of the Bot Session (idle, working, waiting_approval, waiting_clarify, or paused), and empty for remote bots
	State string
}

// Refusal represents a structured bot operation failure with an API error code and message.
type Refusal struct {
	Code    string
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// Builds a formatted Refusal error.
func refuse(code, format string, args ...any) error {
	return &Refusal{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Code returns the API error code for err, or empty string if err is not a bot refusal.
func Code(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, roster.ErrNoBot):
		return relay.CodeNoBot
	case errors.Is(err, mail.ErrNoDelivery):
		return relay.CodeNotFound
	case errors.Is(err, mail.ErrTaken):
		return relay.CodeTaken
	case errors.Is(err, mail.ErrStale):
		return relay.CodeRefused
	case errors.Is(err, mail.ErrClosed):
		return relay.CodeClosed
	case errors.Is(err, mail.ErrBusy):
		return relay.CodeBusy
	case errors.Is(err, mail.ErrInvalid):
		return relay.CodeInvalid
	}
	if mine, ok := errors.AsType[*Refusal](err); ok {
		return mine.Code
	}
	if _, ok := errors.AsType[*relay.Offline](err); ok {
		return relay.CodeRefused
	}
	return ""
}

// Returns the config layer for the caller's profile.
func (v *Verbs) settings(from From) *config.Config {
	return v.config.In(cmp.Or(from.Profile, v.config.Profile()))
}

// reach refuses a scoped caller acting for a local profile other than its own.
func (v *Verbs) reach(from From, name string) error {
	if own := v.settings(from).Profile(); from.Scoped && name != own {
		return refuse(relay.CodeDenied, "This connection can act only for profile %s, not for %s.", own, name)
	}
	return nil
}

// Resolves a local bot by handle, title, or profile name. A handle for a bot elsewhere (peer/handle, handle@peer or handle@connection)
// gets a refusal that says where that bot is managed, since its session, loop guard, title and roster entry live there.
func (v *Verbs) local(ctx context.Context, words string) (roster.Bot, error) {
	bots, err := v.bots.Local()
	if err != nil {
		return roster.Bot{}, err
	}
	found, err := roster.Find(bots, words)
	if err == nil {
		return found, nil
	}
	// The same two forms that roster.Resolve reads as a bot elsewhere: peer/handle, and handle@peer or handle@connection.
	if name := strings.TrimPrefix(strings.TrimSpace(words), "@"); strings.ContainsAny(name, "/@") {
		return roster.Bot{}, refuse(relay.CodeRefused, "%s is a bot on another icebath or connection. Its session, loop guard, title "+
			"and roster entry are managed there.", strs.Typed(words))
	}
	return roster.Bot{}, v.unfound(ctx, words, err)
}

// Resolves a local or peer bot by name or handle.
func (v *Verbs) named(ctx context.Context, from From, words string) (roster.Bot, error) {
	found, err := v.bots.Resolve(ctx, v.settings(from), words)
	if err != nil {
		return roster.Bot{}, v.unfound(ctx, words, err)
	}
	return found, nil
}

// unfound returns the no_bot refusal for words that resolved to no bot. A bot that /bots remove took off the roster gets words that say
// it left and how to add it back, so a stream that loses its bot and a client that asks for it later read the same words. Any other
// name gets the lookup words.
func (v *Verbs) unfound(ctx context.Context, words string, err error) error {
	if errors.Is(err, roster.ErrNoBot) {
		if gone, ok, read := v.store.Unlisted(ctx, words); read == nil && ok {
			return refuse(relay.CodeNoBot, "Bot @%s was taken off the roster with /bots remove. Add it again with /bots add %s.",
				gone.Handle, gone.Profile)
		}
	}
	return refuse(relay.CodeNoBot, "%s", strs.Full(err.Error()))
}

// Roster returns local and peer bots with status metadata, unreachable peers, and non-bot profile names.
func (v *Verbs) Roster(ctx context.Context, from From) ([]Listed, []roster.Unreached, []string, error) {
	local, err := v.bots.Local()
	if err != nil {
		return nil, nil, nil, err
	}
	out := make([]Listed, 0, len(local))
	for _, bot := range local {
		listed, err := v.listed(ctx, from, bot, false)
		if err != nil {
			return nil, nil, nil, err
		}
		out = append(out, listed)
	}
	abroad, unreached := v.bots.Abroad(ctx, v.settings(from))
	for _, bot := range abroad {
		out = append(out, Listed{Bot: bot})
	}
	linked, err := v.bots.Linked(ctx, v.settings(from))
	if err != nil {
		return nil, nil, nil, err
	}
	for _, bot := range linked {
		out = append(out, Listed{Bot: bot})
	}
	names, err := v.bots.Profiles()
	if err != nil {
		return nil, nil, nil, err
	}
	others := slices.DeleteFunc(names, func(name string) bool {
		return slices.ContainsFunc(local, func(bot roster.Bot) bool { return bot.Profile == name })
	})
	return out, unreached, others, nil
}

// Populates session, queue standing, and active run details for a bot entry.
func (v *Verbs) listed(ctx context.Context, from From, bot roster.Bot, preview bool) (Listed, error) {
	out := Listed{Bot: bot, Self: bot.Profile != "" && bot.Profile == v.settings(from).Profile()}
	if bot.Peer != "" || bot.Link != "" {
		return out, nil
	}
	// A scoped caller sees another profile's bot without the text of its messages.
	private := from.Scoped && !out.Self
	out.State = v.relay.State(ctx, bot.Profile)
	chat, err := v.relay.Chat(ctx, bot.Profile, false)
	if err != nil {
		return Listed{}, err
	}
	out.Chat = chat
	if out.Standing, err = v.store.Standing(ctx, bot.Profile); err != nil {
		return Listed{}, err
	}
	if private {
		out.Standing.Last = nil
	}
	_, driven := v.host.Driver()
	out.Busy = out.Standing.Running > 0 || chat != nil && driven && !v.host.Idle(chat.GetId())
	for _, record := range slices.Backward(v.host.Live(bot.Profile)) {
		if record.Source != relay.Source {
			out.Working = strs.Filled(record.Title, record.Source)
			break
		}
	}
	if preview && chat != nil && !private {
		out.Preview = v.preview(ctx, bot.Profile, chat.GetId())
	}
	out.Newest = v.newest(ctx, bot.Profile)
	return out, nil
}

// Returns the most recently updated visible session for the named profile, or nil if unavailable.
func (v *Verbs) newest(ctx context.Context, name string) *sessionsv1.Session {
	store, err := v.host.Store(v.config.In(name))
	if err != nil {
		return nil
	}
	listed, _, err := store.List(ctx, &sessionsv1.Filter{Profile: name, Limit: 1})
	if err != nil || len(listed) == 0 {
		return nil
	}
	return listed[0]
}

// Returns the newest non-blank user or assistant message in the session as a single line, or empty string if unavailable.
func (v *Verbs) preview(ctx context.Context, name, session string) string {
	store, err := v.host.Store(v.config.In(name))
	if err != nil {
		return ""
	}
	text, found, err := store.LatestDialogue(ctx, session)
	if err != nil || !found {
		return ""
	}
	return strs.Line(text)
}

// Bot returns details and up to count recent messages for a local or peer bot.
func (v *Verbs) Bot(ctx context.Context, from From, words string, count int) (Listed, []mail.Delivery, error) {
	bot, err := v.named(ctx, from, words)
	if err != nil {
		return Listed{}, nil, err
	}
	listed, err := v.listed(ctx, from, bot, true)
	if err != nil {
		return Listed{}, nil, err
	}
	messages, err := v.store.List(ctx, v.filter(from, bot, cmp.Or(count, shown)))
	return listed, messages, err
}

// Builds a mail filter scoped to a local bot or a peer bot conversation.
func (v *Verbs) filter(from From, bot roster.Bot, limit int) mail.Filter {
	switch {
	case bot.Peer != "":
		return mail.Filter{Profile: v.settings(from).Profile(), Peer: bot.Peer, Bot: bot.There, Limit: limit}
	case bot.Link != "":
		return mail.Filter{Profile: v.settings(from).Profile(), Link: bot.Link, Bot: bot.There, Limit: limit}
	case from.Scoped && bot.Profile != v.settings(from).Profile():
		// A scoped caller reads only what its own profile, or a sender outside this icebath using its credential, exchanged with another
		// profile's bot.
		return mail.Filter{Profile: v.settings(from).Profile(), With: bot.Profile, Bearer: v.bearer(from), Limit: limit}
	}
	return mail.Filter{Profile: bot.Profile, Limit: limit}
}

// Add registers a local profile as a bot (or updates its title) and returns its state and whether it was already a bot.
func (v *Verbs) Add(ctx context.Context, from From, name string, title *string) (Listed, bool, error) {
	canon, err := profile.Normalize(name)
	if err != nil {
		return Listed{}, false, refuse(relay.CodeInvalid, "%s", err.Error())
	}
	canon = mail.ProfileOf(canon)
	if err := v.reach(from, canon); err != nil {
		return Listed{}, false, err
	}
	if canon != profile.Default && !v.config.Exists(canon) {
		return Listed{}, false, refuse(relay.CodeNoBot, "Profile %s does not exist. Create it with /profiles create %s before adding "+
			"it as a bot.", canon, canon)
	}
	if title != nil && utf8.RuneCountInString(strings.TrimSpace(*title)) > roster.TitleChars {
		return Listed{}, false, refuse(relay.CodeInvalid, "Bot titles cannot exceed %d characters.", roster.TitleChars)
	}
	_, existed := v.bots.Here(canon)
	if err := v.store.Relist(ctx, canon); err != nil {
		return Listed{}, false, err
	}
	yes := true
	if err := profile.WriteMeta(v.config.ProfileDir(canon), profile.MetaUpdate{Bot: &yes, BotTitle: title}); err != nil {
		return Listed{}, false, fmt.Errorf("Could not register profile %s as a bot: %s", canon, strs.Sentence(err.Error()))
	}
	bot, ok := v.bots.Here(canon)
	if !ok {
		return Listed{}, false, fmt.Errorf("Saved profile %s as a bot, but its bot metadata is invalid. Check its profile.yaml.", canon)
	}
	v.relay.Changed()
	v.moved.tell()
	listed, err := v.listed(ctx, from, bot, false)
	return listed, existed, err
}

// Remove unregisters a local bot from the roster while preserving its profile and Bot Session.
func (v *Verbs) Remove(ctx context.Context, from From, words string) (roster.Bot, error) {
	bot, err := v.local(ctx, words)
	if err != nil {
		return roster.Bot{}, err
	}
	if err := v.reach(from, bot.Profile); err != nil {
		return roster.Bot{}, err
	}
	// Remembered first, so whoever asks for the bot later learns that it was taken off the roster. A record for a profile that is still
	// a bot is never read.
	if err := v.store.Unlist(ctx, bot.Profile, bot.Handle); err != nil {
		return roster.Bot{}, err
	}
	no := false
	if err := profile.WriteMeta(v.config.ProfileDir(bot.Profile), profile.MetaUpdate{Bot: &no}); err != nil {
		return roster.Bot{}, fmt.Errorf("Could not remove bot %s from the roster: %s", bot.Handle, strs.Sentence(err.Error()))
	}
	v.relay.Changed()
	v.moved.tell()
	return bot, nil
}

// Chat returns the local bot's Bot Session, creating one if it does not exist.
func (v *Verbs) Chat(ctx context.Context, from From, words string) (roster.Bot, *sessionsv1.Session, error) {
	bot, err := v.local(ctx, words)
	if err != nil {
		return roster.Bot{}, nil, err
	}
	if err := v.reach(from, bot.Profile); err != nil {
		return roster.Bot{}, nil, err
	}
	chat, err := v.relay.Chat(ctx, bot.Profile, true)
	v.moved.tell()
	return bot, chat, err
}

// Fresh archives the local bot's current Bot Session so the next message starts a new one.
func (v *Verbs) Fresh(ctx context.Context, from From, words string) (roster.Bot, bool, error) {
	bot, err := v.local(ctx, words)
	if err != nil {
		return roster.Bot{}, false, err
	}
	if err := v.reach(from, bot.Profile); err != nil {
		return roster.Bot{}, false, err
	}
	had, err := v.relay.Fresh(ctx, bot.Profile)
	v.moved.tell()
	return bot, had, err
}

// Send dispatches a user message to the target bot and optionally waits up to wait for completion.
func (v *Verbs) Send(ctx context.Context, from From, words, text, id string, wait time.Duration) (mail.Delivery, bool, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return mail.Delivery{}, false, refuse(relay.CodeInvalid, "Provide a message after the bot name.")
	}
	if id != "" && !mail.Shaped(id) {
		return mail.Delivery{}, false, refuse(relay.CodeInvalid, "Message IDs must be 32 to 64 lowercase hex digits.")
	}
	bot, err := v.named(ctx, from, words)
	if err != nil {
		return mail.Delivery{}, false, err
	}
	asker := v.settings(from).Profile()
	message := relay.Compose(mail.Author{Kind: mail.FromPerson, Profile: asker, Handle: mail.HandleOf(asker), Name: "You"}, bot, text)
	if id != "" {
		message.ID = id
	}
	sent, replayed, err := v.relay.Send(ctx, message)
	if err != nil || wait <= 0 || mail.Ended(sent.Status) {
		return sent, replayed, err
	}
	sent, err = v.relay.Wait(ctx, sent.ID, wait)
	return sent, replayed, err
}

// Messages lists bot messages filtered by bot, status, and cursor, newest first.
// Scoped API callers see only messages involving their own profile.
func (v *Verbs) Messages(ctx context.Context, from From, words string, statuses []string, limit int, before time.Time) ([]mail.Delivery,
	error) {
	filter := mail.Filter{Limit: limit}
	if words != "" {
		bot, err := v.named(ctx, from, words)
		if err != nil {
			return nil, err
		}
		filter = v.filter(from, bot, limit)
	} else if from.Scoped {
		filter.Profile, filter.Bearer = v.settings(from).Profile(), v.bearer(from)
	}
	filter.Statuses, filter.Before = statuses, before
	return v.store.List(ctx, filter)
}

// Message fetches a delivery by ID, optionally waiting for completion.
func (v *Verbs) Message(ctx context.Context, from From, id string, wait time.Duration) (mail.Delivery, error) {
	found, err := v.owned(ctx, from, id)
	if err != nil || wait <= 0 || mail.Ended(found.Status) {
		return found, err
	}
	return v.relay.Wait(ctx, id, wait)
}

// Loads a delivery by ID and enforces profile scoping for scoped HTTP API callers.
func (v *Verbs) owned(ctx context.Context, from From, id string) (mail.Delivery, error) {
	id = strings.TrimSpace(id)
	if !mail.Shaped(id) {
		return mail.Delivery{}, refuse(relay.CodeInvalid, "Message IDs must be 32 to 64 lowercase hex digits.")
	}
	found, err := v.store.Delivery(ctx, id)
	if err != nil {
		return mail.Delivery{}, err
	}
	// A scoped caller reaches a delivery sent to its profile, sent by its profile, or admitted from outside through its own credential.
	if asker := v.settings(from).Profile(); from.Scoped && found.Target != asker && found.Author.Profile != asker &&
		found.Author.Bearer != asker {
		return mail.Delivery{}, mail.ErrNoDelivery
	}
	return found, nil
}

// bearer returns the profile behind the credential that a scoped caller uses, or empty when the caller reaches every profile. It
// confines the relayed messages a caller takes to other connections and is recorded on the messages a caller admits from outside this
// icebath.
func (v *Verbs) bearer(from From) string {
	if from.Scoped {
		return v.settings(from).Profile()
	}
	return ""
}

// Stop cancels an active or queued delivery.
func (v *Verbs) Stop(ctx context.Context, from From, id, why string) (mail.Delivery, error) {
	found, err := v.owned(ctx, from, id)
	if err != nil {
		return mail.Delivery{}, err
	}
	if mail.Ended(found.Status) {
		return found, refuse(relay.CodeRefused, "That message has already ended (%s).", found.Status)
	}
	return v.relay.Cancel(ctx, found.ID, strs.Filled(why, "You stopped the message."))
}

// Resend re-enqueues an undelivered or failed message under a new ID.
func (v *Verbs) Resend(ctx context.Context, from From, id string) (mail.Delivery, error) {
	found, err := v.owned(ctx, from, id)
	if err != nil {
		return mail.Delivery{}, err
	}
	sent, err := v.relay.Resend(ctx, found.ID)
	if err != nil && Code(err) == "" {
		return mail.Delivery{}, refuse(relay.CodeRefused, "%s", err.Error())
	}
	return sent, err
}

// Unpause lifts an active loop-guard cooldown on the local bot and returns whether one was active.
func (v *Verbs) Unpause(ctx context.Context, from From, words string) (roster.Bot, bool, error) {
	bot, err := v.local(ctx, words)
	if err != nil {
		return roster.Bot{}, false, err
	}
	if err := v.reach(from, bot.Profile); err != nil {
		return roster.Bot{}, false, err
	}
	paused, err := v.store.Unpause(ctx, bot.Profile)
	v.moved.tell()
	return bot, paused, err
}

// Roll returns the local bot roster formatted for remote peer discovery.
func (v *Verbs) Roll(ctx context.Context, from From) (roster.Roll, error) {
	icebath, err := v.store.Icebath(ctx)
	if err != nil {
		return roster.Roll{}, err
	}
	local, err := v.bots.Local()
	if err != nil {
		return roster.Roll{}, err
	}
	asker := v.settings(from).Profile()
	roll := roster.Roll{Icebath: icebath, Bots: make([]roster.Told, 0, len(local))}
	for _, bot := range local {
		roll.Bots = append(roll.Bots, roster.Told{Handle: bot.Handle, Name: bot.Name, Title: bot.Title, Role: bot.Role,
			Description: bot.Description, Own: bot.Profile == asker})
	}
	return roll, nil
}

// Validates and converts an incoming peer letter into a local mail.Mail delivery.
func (v *Verbs) letter(ctx context.Context, from From, handle string, letter mail.Letter) (mail.Mail, error) {
	if !mail.Shaped(letter.ID) {
		return mail.Mail{}, refuse(relay.CodeInvalid, "Message IDs must be 32 to 64 lowercase hex digits.")
	}
	sender := strings.ToLower(strings.TrimSpace(letter.From.Handle))
	if !roster.Handled(sender) {
		return mail.Mail{}, refuse(relay.CodeInvalid, "A bot message requires its sender's handle.")
	}
	bot, ok := v.bots.Here(mail.ProfileOf(strings.ToLower(strings.TrimSpace(handle))))
	if !ok {
		return mail.Mail{}, refuse(relay.CodeNoBot, "This icebath does not have a bot named %s.", strs.Typed(handle))
	}
	origin, _ := v.bots.Kinsman(ctx, v.settings(from), letter.From.Icebath)
	author := mail.Author{Kind: mail.FromPeer, Handle: sender, Name: strs.Filled(letter.From.Name, sender), Origin: origin,
		Bearer: v.bearer(from)}
	if hops := letter.From.Hops; hops > 0 && hops <= tools.MaxHops {
		author.Hops = hops
	}
	if letter.From.Person {
		author.Kind = mail.FromPerson
	}
	message := relay.Compose(author, bot, strings.TrimSpace(letter.Text))
	message.ID = letter.ID
	return message, nil
}

// Receive admits an incoming message from a peer bot under its original ID and optionally waits up to peerWait.
func (v *Verbs) Receive(ctx context.Context, from From, handle string, letter mail.Letter) (mail.Delivery, bool, error) {
	message, err := v.letter(ctx, from, handle, letter)
	if err != nil {
		return mail.Delivery{}, false, err
	}
	sent, replayed, err := v.relay.Send(ctx, message)
	if err != nil || letter.Wait <= 0 || mail.Ended(sent.Status) {
		return sent, replayed, err
	}
	sent, err = v.relay.Wait(ctx, sent.ID, min(time.Duration(letter.Wait)*time.Second, peerWait))
	return sent, replayed, err
}

// Unsent marks a peer delivery ID as never received so it cannot be accepted later.
func (v *Verbs) Unsent(ctx context.Context, from From, handle string, letter mail.Letter) (mail.Delivery, error) {
	message, err := v.letter(ctx, from, handle, letter)
	if err != nil {
		return mail.Delivery{}, err
	}
	return v.store.Unsent(ctx, message)
}
