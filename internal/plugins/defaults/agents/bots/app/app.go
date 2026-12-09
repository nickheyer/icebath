package app

import (
	"context"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/app"
	botsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bots/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bots/v1/botsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Bots screen ID
const Screen = "bots"

// Keymap context for roster rows and bot pages
const botsContext = "bots"

// How often the roster is read again while it is the view on top, and how often a bot page is read again while it is on top
const (
	listEvery = 2 * time.Second
	pageEvery = time.Second
)

// Message status values the service sends
const (
	queued    = "queued"
	running   = "running"
	settled   = "settled"
	failed    = "failed"
	cancelled = "cancelled"
	refused   = "refused"
)

var botsKeys = []keys.Action{
	{ID: "bots.send", Context: botsContext, Label: "message", Doc: "Send a message to the selected bot",
		Default: []string{"m"}},
	{ID: "bots.chat", Context: botsContext, Label: "open", Doc: "Open the selected bot's session", Default: []string{"o"}},
	{ID: "bots.fresh", Context: botsContext, Label: "new",
		Doc: "Start a new session on the bot's next message", Default: []string{"N"}},
	{ID: "bots.unpause", Context: botsContext, Label: "resume",
		Doc:     "Resume incoming bot messages before the loop cooldown ends",
		Default: []string{"u"}},
	{ID: "bots.stop", Context: botsContext, Label: "stop", Doc: "Cancel the selected queued or active message",
		Default: []string{"s"}},
	{ID: "bots.resend", Context: botsContext, Label: "resend", Doc: "Retry the selected failed message",
		Default: []string{"r"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	d := &desk{service: botsv1connect.NewBotsServiceClient(conn)}
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupAutomation,
		Order:   26,
		Title:   "Bots",
		Short:   "Manage local and remote bots and their messages",
		Slash:   []string{"bots"},
		Usage:   "[open <bot>|<command> ...]",
		Actions: botsKeys,
		Where:   map[string]string{botsContext: "bots"},
		Open:    func(kit *tui.Kit, argument string) tea.Cmd { return d.at(kit).lobby(argument) },
	}}
}

// Shared state for the bots screens: the service client, the kit given at the first open, and the session to open in a window once the
// bots dialog closes, with its profile. The session fields stay empty while no session waits to open
type desk struct {
	kit     *tui.Kit
	service botsv1connect.BotsServiceClient
	opening struct{ profile, id string }
}

// Opens the waiting session in its own window after the bots dialog closes, so that window takes the keys. The hub calls this each time it
// loses the focus, and the waiting session opens only once
func (d *desk) opened() tea.Cmd {
	opening := d.opening
	d.opening.profile, d.opening.id = "", ""
	return d.kit.OpenSession(opening.profile, opening.id)
}

// Returns the desk, storing the kit on the first call
func (d *desk) at(kit *tui.Kit) *desk {
	if d.kit == nil {
		d.kit = kit
	}
	return d
}

// Returns the focused window's session when the screen opens. Words typed after /bots run against that session. Empty when no window is
// open
func front(kit *tui.Kit) string {
	if sessions := kit.Sessions(); len(sessions) > 0 {
		return sessions[0]
	}
	return ""
}

// Calls the service off the UI loop and reports the outcome along the bottom of the hub. The follow-up step, such as reading the roster
// again, runs after the call whether it succeeded or failed, so the screen always shows the current state
func act[R any](d *desk, hub *cards.Hub, busy string, call func(ctx context.Context) (R, error), said func(got R) string,
	then func() tea.Cmd) tea.Cmd {
	hub.Busy(busy)
	ctx := d.kit.Env.Ctx
	return tui.AsyncTo(hub, func() func() tea.Cmd {
		got, err := call(ctx)
		return func() tea.Cmd {
			var note tea.Cmd
			if err != nil {
				note = hub.Fail(lang.Reason(err))
			} else {
				note = hub.Done(said(got))
			}
			if then == nil {
				return note
			}
			return tea.Batch(note, then())
		}
	})
}

// Opens the bot's Bot Session in the window. The service creates the session first when needed, then the bots dialog closes and the
// window switches to the session
func (d *desk) chat(hub *cards.Hub, bot *botsv1.Bot) tea.Cmd {
	if bot.GetPeer() != "" {
		return hub.Fail("This bot's session is on the remote icebath. Send it a message from here.")
	}
	hub.Busy("Opening the session for @" + plain(bot.GetHandle()) + "...")
	ctx := d.kit.Env.Ctx
	return tui.AsyncTo(hub, func() func() tea.Cmd {
		chat, err := d.service.Chat(ctx, &botsv1.ChatRequest{Bot: bot.GetHandle()})
		return func() tea.Cmd {
			if err != nil {
				return hub.Fail(lang.Reason(err))
			}
			hub.Quiet()
			d.opening.profile, d.opening.id = chat.GetProfile(), chat.GetSession()
			return hub.Leave()
		}
	})
}

// Asks for a message to the bot and sends it, then reports the message status
func (d *desk) send(hub *cards.Hub, bot *botsv1.Bot, then func() tea.Cmd) tea.Cmd {
	return d.kit.Ask(hub, "Message to @"+plain(bot.GetHandle()), cards.Field{Label: "Message",
		Help: "Sent as if typed in the bot's Bot Session."}, "Send",
		func(text string) tea.Cmd {
			return act(d, hub, "Sending...", func(ctx context.Context) (*botsv1.SendResponse, error) {
				return d.service.Send(ctx, &botsv1.SendRequest{Bot: bot.GetHandle(), Text: text})
			}, func(got *botsv1.SendResponse) string {
				return "Sent to @" + bot.GetHandle() + "; it " + standing(got.GetMessage()) + "."
			}, then)
		})
}

// Archives the bot's Bot Session once the user confirms
func (d *desk) fresh(hub *cards.Hub, list *cards.List, bot *botsv1.Bot, then func() tea.Cmd) tea.Cmd {
	if bot.GetPeer() != "" {
		return hub.Fail("A peer bot's Bot Session can only be archived on that icebath.")
	}
	list.Confirm(cards.Question{Text: "Archive the Bot Session for @" + plain(bot.GetHandle()) + "? Its next message starts a new one.",
		Verb: "Archive"}, func() tea.Cmd {
		return act(d, hub, "Archiving...", func(ctx context.Context) (*botsv1.FreshResponse, error) {
			return d.service.Fresh(ctx, &botsv1.FreshRequest{Bot: bot.GetHandle()})
		}, func(got *botsv1.FreshResponse) string {
			if !got.GetExisted() {
				return "@" + bot.GetHandle() + " has no Bot Session yet."
			}
			return "Archived the Bot Session for @" + bot.GetHandle() + "."
		}, then)
	})
	return nil
}

// Lifts the loop guard pause on the bot
func (d *desk) unpause(hub *cards.Hub, bot *botsv1.Bot, then func() tea.Cmd) tea.Cmd {
	if bot.GetPeer() != "" {
		return hub.Fail("A peer bot's loop guard can only be changed on that icebath.")
	}
	return act(d, hub, "Lifting the pause...", func(ctx context.Context) (*botsv1.UnpauseResponse, error) {
		return d.service.Unpause(ctx, &botsv1.UnpauseRequest{Bot: bot.GetHandle()})
	}, func(got *botsv1.UnpauseResponse) string {
		if !got.GetPaused() {
			return "The loop guard for @" + bot.GetHandle() + " is not paused."
		}
		return "@" + bot.GetHandle() + " accepts messages from other bots again."
	}, then)
}

// drawable returns text from the bots service, a bot, a teammate or a peer that is safe to draw with its line breaks kept.
// term.SanitizeDisplay removes the escape sequences and control characters that could restyle the screen or hide a line behind a
// carriage return, and term.StripToolMetadata removes the bidi controls that would turn the text around and the TAG characters a terminal
// never shows.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain returns such text as one line that is safe to draw, as drawable makes it, with every run of spaces and line breaks as one space.
func plain(text string) string {
	return strs.Line(drawable(text))
}

// Converts a stamp to a time, giving the zero time for a nil stamp
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// How long ago a stamp was, in short form: minutes, hours or days. Empty when the stamp is nil or zero
func ago(stamp *timestamppb.Timestamp) string {
	at := timeOf(stamp)
	if at.IsZero() {
		return ""
	}
	switch since := time.Since(at); {
	case since < time.Hour:
		return strconv.Itoa(max(int(since.Minutes()), 0)) + "m"
	case since < 24*time.Hour:
		return strconv.Itoa(int(since.Hours())) + "h"
	default:
		return strconv.Itoa(int(since.Hours()/24)) + "d"
	}
}

// Describes a message status in a few words
func standing(message *botsv1.Message) string {
	switch message.GetStatus() {
	case queued:
		return "waits"
	case running:
		return "is being answered"
	case settled:
		if message.GetSilent() {
			return "read, nothing to add"
		}
		return "answered"
	case failed:
		return "failed"
	case cancelled:
		return "stopped"
	case refused:
		return "not delivered"
	}
	return "outcome not known"
}

// Whether the message is on its way
func going(message *botsv1.Message) bool {
	return message.GetStatus() == queued || message.GetStatus() == running
}

// Describes the bot status in a few words: whether it is answering, how many messages wait, when its loop guard pause ends and its
// current task. A peer bot gets its peer name instead
func state(bot *botsv1.Bot) string {
	if bot.GetPeer() != "" {
		return "on the peer " + plain(bot.GetPeer())
	}
	standing := bot.GetStanding()
	var parts []string
	if standing.GetRunning() > 0 || bot.GetChat().GetBusy() {
		parts = append(parts, "answering")
	} else {
		parts = append(parts, "idle")
	}
	if n := standing.GetQueued(); n > 0 {
		parts = append(parts, strs.Count(int(n), "message")+" waiting")
	}
	if paused := timeOf(standing.GetPaused()); !paused.IsZero() {
		parts = append(parts, "loop guard holds until "+paused.Local().Format("15:04"))
	}
	if working := plain(standing.GetWorking()); working != "" {
		parts = append(parts, "working on "+working)
	}
	return strings.Join(parts, ", ")
}

// Status mark for the bot: hollow and dim for a peer bot or an idle bot, the alarm color while its loop guard pauses it, cool while it
// answers and warm while messages wait
func mark(bot *botsv1.Bot, t theme.Theme) string {
	g := t.Glyphs
	standing := bot.GetStanding()
	switch {
	case bot.GetPeer() != "":
		return render.Dim(g.Hollow, t)
	case standing.GetPaused() != nil:
		return render.Bad(g.Live, t)
	case standing.GetRunning() > 0 || bot.GetChat().GetBusy():
		return render.Cool(g.Live, t)
	case standing.GetQueued() > 0:
		return render.Warm(g.Live, t)
	}
	return render.Dim(g.Hollow, t)
}

// Status mark for a message
func messageMark(message *botsv1.Message, t theme.Theme) string {
	g := t.Glyphs
	switch message.GetStatus() {
	case queued:
		return render.Warm(g.Live, t)
	case running:
		return render.Cool(g.Live, t)
	case settled:
		return render.Good(g.Done, t)
	case cancelled:
		return render.Dim(g.None, t)
	}
	return render.Bad(g.Fail, t)
}
