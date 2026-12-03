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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most a wait of a peer for a message it handed over is held in one call, which reads it again after
const peerWait = time.Minute

// Messages of a bot its page shows when the caller names no count
const shown = 20

// Most characters of the preview of the newest message of a Bot Session
const previewChars = 80

// The bots as the screens, /bots, the HTTP API and other icebaths reach them: each verb on the roster, the relay and the messages
type Verbs struct {
	config *config.Config
	store  *mail.Store
	bots   *roster.Roster
	relay  *relay.Relay
	host   *runner.Runner
}

// Who asks: the profile and session a command was typed in, a person a chat app limits to commands that read, words typed in a chat, and a
// program of the HTTP API, which reads the messages of its own profile alone
type From struct {
	Profile, Session string
	Limited, Chat    bool
	Scoped           bool
}

// A bot as a list and a page give it: with its Bot Session, how its messages stand and what its profile works on now
type Listed struct {
	Bot roster.Bot
	// Its Bot Session, nil before it has one and for a bot of a peer
	Chat *sessionsv1.Session
	// A reply runs in its Bot Session, or a message waits for one
	Busy bool
	// Newest message of its Bot Session on one line, given by a page alone
	Preview string
	// The newest session of its profile a person picks from, nil for none and for a bot of a peer
	Newest   *sessionsv1.Session
	Standing mail.Standing
	// Title of what its profile runs now that nobody types into, empty for nothing
	Working string
	// The bot of the profile that asks
	Self bool
}

// Words of the refusals of the verbs, which the routes and the service answer with
type Refusal struct {
	Code    string
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// A refusal of the code, in the words given
func refuse(code, format string, args ...any) error {
	return &Refusal{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Word of the kind of refusal the error is, as the routes and the service answer it; empty for a failure that is no refusal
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
	return ""
}

// Settings of the profile that asks
func (v *Verbs) settings(from From) *config.Config {
	return v.config.In(cmp.Or(from.Profile, v.config.Profile()))
}

// The bot of this icebath the words name: by its handle, its title or the name of its profile
func (v *Verbs) local(words string) (roster.Bot, error) {
	bots, err := v.bots.Local()
	if err != nil {
		return roster.Bot{}, err
	}
	found, err := roster.Find(bots, words)
	if err != nil {
		return roster.Bot{}, refuse(relay.CodeNoBot, "%s", strs.Full(err.Error()))
	}
	return found, nil
}

// The bot the words name, of this icebath or of a peer of the profile that asks
func (v *Verbs) named(ctx context.Context, from From, words string) (roster.Bot, error) {
	found, err := v.bots.Resolve(ctx, v.settings(from), words)
	if err != nil {
		return roster.Bot{}, refuse(relay.CodeNoBot, "%s", strs.Full(err.Error()))
	}
	return found, nil
}

// The bots of this icebath, then those of the peers of the profile that asks, each with its Bot Session and how its messages stand; the peers
// whose bots could not be read; and the profiles of this icebath that are no bot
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
	names, err := v.bots.Profiles()
	if err != nil {
		return nil, nil, nil, err
	}
	others := slices.DeleteFunc(names, func(name string) bool {
		return slices.ContainsFunc(local, func(bot roster.Bot) bool { return bot.Profile == name })
	})
	return out, unreached, others, nil
}

// The bot with its Bot Session, how its messages stand and what its profile runs now; the newest message of its Bot Session too when asked
func (v *Verbs) listed(ctx context.Context, from From, bot roster.Bot, preview bool) (Listed, error) {
	out := Listed{Bot: bot, Self: bot.Profile != "" && bot.Profile == v.settings(from).Profile()}
	if bot.Peer != "" {
		return out, nil
	}
	chat, err := v.relay.Chat(ctx, bot.Profile, false)
	if err != nil {
		return Listed{}, err
	}
	out.Chat = chat
	if out.Standing, err = v.store.Standing(ctx, bot.Profile); err != nil {
		return Listed{}, err
	}
	_, driven := v.host.Driver()
	out.Busy = out.Standing.Running > 0 || chat != nil && driven && !v.host.Idle(chat.GetId())
	for _, record := range slices.Backward(v.host.Live(bot.Profile)) {
		if record.Source != relay.Source {
			out.Working = strs.Filled(record.Title, record.Source)
			break
		}
	}
	if preview && chat != nil {
		out.Preview = v.preview(ctx, bot.Profile, chat.GetId())
	}
	out.Newest = v.newest(ctx, bot.Profile)
	return out, nil
}

// The newest session of the profile a person picks from, nil for none, or when the sessions can't be read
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

// Newest message of the session a person or the bot wrote, on one line and cut to a preview; empty for none, or one that can't be read
func (v *Verbs) preview(ctx context.Context, name, session string) string {
	store, err := v.host.Store(v.config.In(name))
	if err != nil {
		return ""
	}
	messages, err := store.Messages(ctx, session, sessions.Display)
	if err != nil {
		return ""
	}
	for _, message := range slices.Backward(messages) {
		role := message.GetRole()
		if (role == sessionsv1.Role_ROLE_USER || role == sessionsv1.Role_ROLE_ASSISTANT) && strings.TrimSpace(message.GetText()) != "" {
			return strs.Clip(strs.Line(message.GetText()), previewChars)
		}
	}
	return ""
}

// One bot of this icebath or of a peer of the profile that asks, with the newest of its messages, as many as asked for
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

// Which messages are a bot's: those to and from its profile, or those between the profile that asks and the bot of a peer
func (v *Verbs) filter(from From, bot roster.Bot, limit int) mail.Filter {
	if bot.Peer != "" {
		return mail.Filter{Profile: v.settings(from).Profile(), Peer: bot.Peer, Bot: bot.There, Limit: limit}
	}
	return mail.Filter{Profile: bot.Profile, Limit: limit}
}

// Makes the profile of this icebath a bot, with the title given, or gives a bot another title: the bot as it stands, and whether it was
// a bot already. Its teammates are told of it from their next messages
func (v *Verbs) Add(ctx context.Context, from From, name string, title *string) (Listed, bool, error) {
	canon, err := profile.Normalize(name)
	if err != nil {
		return Listed{}, false, refuse(relay.CodeInvalid, "%s", err.Error())
	}
	canon = mail.ProfileOf(canon)
	if canon != profile.Default && !v.config.Exists(canon) {
		return Listed{}, false, refuse(relay.CodeNoBot, "There is no profile named %s. Make it in /profiles, then make it a bot.", canon)
	}
	if title != nil && utf8.RuneCountInString(strings.TrimSpace(*title)) > roster.TitleChars {
		return Listed{}, false, refuse(relay.CodeInvalid, "The title of a bot has %d characters at most.", roster.TitleChars)
	}
	_, existed := v.bots.Here(canon)
	yes := true
	if err := profile.WriteMeta(v.config.ProfileDir(canon), profile.MetaUpdate{Bot: &yes, BotTitle: title}); err != nil {
		return Listed{}, false, fmt.Errorf("The profile %s could not be made a bot: %s", canon, strs.Sentence(err.Error()))
	}
	bot, ok := v.bots.Here(canon)
	if !ok {
		return Listed{}, false, fmt.Errorf("The profile %s was written as a bot, and does not read as one. Check its profile.yaml.", canon)
	}
	v.relay.Changed()
	listed, err := v.listed(ctx, from, bot, false)
	return listed, existed, err
}

// Takes the bot of this icebath off the roster: its profile and its Bot Session stay, and its teammates no longer hear of it
func (v *Verbs) Remove(ctx context.Context, from From, words string) (roster.Bot, error) {
	bot, err := v.local(words)
	if err != nil {
		return roster.Bot{}, err
	}
	no := false
	if err := profile.WriteMeta(v.config.ProfileDir(bot.Profile), profile.MetaUpdate{Bot: &no}); err != nil {
		return roster.Bot{}, fmt.Errorf("The bot %s could not be taken off the roster: %s", bot.Handle, strs.Sentence(err.Error()))
	}
	v.relay.Changed()
	return bot, nil
}

// The Bot Session of the bot of this icebath, made when it has none
func (v *Verbs) Chat(ctx context.Context, from From, words string) (roster.Bot, *sessionsv1.Session, error) {
	bot, err := v.local(words)
	if err != nil {
		return roster.Bot{}, nil, err
	}
	chat, err := v.relay.Chat(ctx, bot.Profile, true)
	return bot, chat, err
}

// Puts the Bot Session of the bot of this icebath aside, so its next message starts a new one; whether it had one
func (v *Verbs) Fresh(ctx context.Context, from From, words string) (roster.Bot, bool, error) {
	bot, err := v.local(words)
	if err != nil {
		return roster.Bot{}, false, err
	}
	had, err := v.relay.Fresh(ctx, bot.Profile)
	return bot, had, err
}

// Sends what the person wrote to the bot, as a message the bot answers in its Bot Session as though it was typed there; under the id given,
// whose message is given again when it was sent before. Waits for its answer as long as asked, ten minutes at most
func (v *Verbs) Send(ctx context.Context, from From, words, text, id string, wait time.Duration) (mail.Delivery, bool, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return mail.Delivery{}, false, refuse(relay.CodeInvalid, "Write the message to send after the bot.")
	}
	if id != "" && !mail.Shaped(id) {
		return mail.Delivery{}, false, refuse(relay.CodeInvalid, "The id of a message is 32 to 64 lower case hex digits.")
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

// Messages to and from the bot the words name, or to and from every bot of this icebath for none, newest first; a program of the HTTP API
// lists those of its own profile alone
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
		filter.Profile = v.settings(from).Profile()
	}
	filter.Statuses, filter.Before = statuses, before
	return v.store.List(ctx, filter)
}

// The message of the id, once it ended or the wait passed: a program of the HTTP API reads those of its own profile, and those a bot of
// another icebath sent, whose id that icebath alone knows
func (v *Verbs) Message(ctx context.Context, from From, id string, wait time.Duration) (mail.Delivery, error) {
	found, err := v.owned(ctx, from, id)
	if err != nil || wait <= 0 || mail.Ended(found.Status) {
		return found, err
	}
	return v.relay.Wait(ctx, id, wait)
}

// The message of the id as the caller may read it
func (v *Verbs) owned(ctx context.Context, from From, id string) (mail.Delivery, error) {
	id = strings.TrimSpace(id)
	if !mail.Shaped(id) {
		return mail.Delivery{}, refuse(relay.CodeInvalid, "The id of a message is 32 to 64 lower case hex digits.")
	}
	found, err := v.store.Delivery(ctx, id)
	if err != nil {
		return mail.Delivery{}, err
	}
	asker := v.settings(from).Profile()
	if from.Scoped && found.Target != asker && found.Author.Profile != asker && found.Author.Kind != mail.FromPeer {
		return mail.Delivery{}, mail.ErrNoDelivery
	}
	return found, nil
}

// Stops the message of the id, as a person asked
func (v *Verbs) Stop(ctx context.Context, from From, id, why string) (mail.Delivery, error) {
	found, err := v.owned(ctx, from, id)
	if err != nil {
		return mail.Delivery{}, err
	}
	if mail.Ended(found.Status) {
		return found, refuse(relay.CodeRefused, "That message ended already: %s.", found.Status)
	}
	return v.relay.Cancel(ctx, found.ID, strs.Filled(why, "You stopped the message."))
}

// Sends the message of the id again under a new id, one that did not get through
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

// Lets the messages of bots into the Bot Session of the bot of this icebath again before the pause of its loop guard is over; whether one
// held
func (v *Verbs) Unpause(ctx context.Context, from From, words string) (roster.Bot, bool, error) {
	bot, err := v.local(words)
	if err != nil {
		return roster.Bot{}, false, err
	}
	paused, err := v.store.Unpause(ctx, bot.Profile)
	return bot, paused, err
}

// The bots of this icebath as another icebath reads them, the one of the profile it reaches marked as the profile's own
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

// The message a bot of another icebath sends to the bot of the handle, as a delivery of this icebath under the same id: the peer it came
// from named as the profile the key is of names that peer
func (v *Verbs) letter(ctx context.Context, from From, handle string, letter mail.Letter) (mail.Mail, error) {
	if !mail.Shaped(letter.ID) {
		return mail.Mail{}, refuse(relay.CodeInvalid, "The id of a message is 32 to 64 lower case hex digits.")
	}
	sender := strings.ToLower(strings.TrimSpace(letter.From.Handle))
	if !roster.Handled(sender) {
		return mail.Mail{}, refuse(relay.CodeInvalid, "A message of a bot names the handle of the bot that sent it.")
	}
	bot, ok := v.bots.Here(mail.ProfileOf(strings.ToLower(strings.TrimSpace(handle))))
	if !ok {
		return mail.Mail{}, refuse(relay.CodeNoBot, "This icebath has no bot %s.", strs.Typed(handle))
	}
	origin, _ := v.bots.Kinsman(ctx, v.settings(from), letter.From.Icebath)
	author := mail.Author{Kind: mail.FromPeer, Handle: sender, Name: strs.Filled(letter.From.Name, sender), Origin: origin}
	if letter.From.Person {
		author.Kind = mail.FromPerson
	}
	message := relay.Compose(author, bot, strings.TrimSpace(letter.Text))
	message.ID = letter.ID
	return message, nil
}

// Takes the message a bot of another icebath sends to the bot of the handle, under the same id: the delivery as it stands, once it ended
// or the wait asked for passed, a minute at most, and whether it was taken before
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

// Settles the id of a message a bot of another icebath could not tell it handed over as never sent, so it is never taken later
func (v *Verbs) Unsent(ctx context.Context, from From, handle string, letter mail.Letter) (mail.Delivery, error) {
	message, err := v.letter(ctx, from, handle, letter)
	if err != nil {
		return mail.Delivery{}, err
	}
	return v.store.Unsent(ctx, message)
}
