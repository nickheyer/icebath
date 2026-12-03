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
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Screen of the bots
const Screen = "bots"

// Keymap context of the rows of the roster and of the page of a bot
const botsContext = "bots"

// How often the roster is read again while it is the view on top, and the page of a bot while it is
const (
	listEvery = 2 * time.Second
	pageEvery = time.Second
)

// How a message stands, as the service names it
const (
	queued    = "queued"
	running   = "running"
	settled   = "settled"
	failed    = "failed"
	cancelled = "cancelled"
	refused   = "refused"
)

var botsKeys = []keys.Action{
	{ID: "bots.send", Context: botsContext, Label: "message", Doc: "Send the bot in hand a message, which it answers in its Bot Session",
		Default: []string{"m"}},
	{ID: "bots.chat", Context: botsContext, Label: "open session", Doc: "Open the Bot Session of the bot in hand", Default: []string{"o"}},
	{ID: "bots.fresh", Context: botsContext, Label: "new Bot Session",
		Doc: "Put the Bot Session of the bot in hand aside, so its next message starts a new one", Default: []string{"n"}},
	{ID: "bots.unpause", Context: botsContext, Label: "unpause",
		Doc:     "Let the messages of other bots into the Bot Session of the bot in hand again before the pause of its loop guard is over",
		Default: []string{"u"}},
	{ID: "bots.stop", Context: botsContext, Label: "stop", Doc: "Stop the message in hand, which waits or is being answered",
		Default: []string{"s"}},
	{ID: "bots.resend", Context: botsContext, Label: "send again", Doc: "Send the message in hand again, one that did not get through",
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
		Short:   "The profiles that are bots, which message each other, and the bots of your peers",
		Slash:   []string{"bots"},
		Usage:   "[open <bot>|<command> ...]",
		Actions: botsKeys,
		Where:   map[string]string{botsContext: "bots"},
		Open:    func(kit *tui.Kit, argument string) tea.Cmd { return d.at(kit).lobby(argument) },
	}}
}

// What the screens of the bots share: the service, the kit they were opened on, and the session that opens in a window once the dialog
// of the bots left, with the profile it runs on, empty for none
type desk struct {
	kit     *tui.Kit
	service botsv1connect.BotsServiceClient
	opening struct{ profile, id string }
}

// Opens the session named in a window of its own once the dialog of the bots left, so the window takes the keys: called each time the hub
// loses the focus, the session asked for opened once
func (d *desk) opened() tea.Cmd {
	opening := d.opening
	d.opening.profile, d.opening.id = "", ""
	return d.kit.OpenSession(opening.profile, opening.id)
}

// The desk on the kit it was first opened on
func (d *desk) at(kit *tui.Kit) *desk {
	if d.kit == nil {
		d.kit = kit
	}
	return d
}

// Session of the window in front as the screen opens, which words of /bots are run for; empty when no window is open
func front(kit *tui.Kit) string {
	if sessions := kit.Sessions(); len(sessions) > 0 {
		return sessions[0]
	}
	return ""
}

// Calls the service off the UI loop and says what came of it along the bottom of the hub; what follows the change, such as reading the
// roster again, runs after it whether it went through or not, so what shows is what holds
func act[R any](d *desk, hub *cards.Hub, busy string, call func(ctx context.Context) (R, error), said func(got R) string,
	then func() tea.Cmd) tea.Cmd {
	hub.Busy(busy)
	ctx := d.kit.Env.Ctx
	return tui.AsyncTo(hub, func() func() tea.Cmd {
		got, err := call(ctx)
		return func() tea.Cmd {
			var note tea.Cmd
			if err != nil {
				note = hub.Fail(tui.Reason(err))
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

// Opens the Bot Session of the bot in the window, made when it has none: the dialog of the bots leaves and the window goes to the session
func (d *desk) chat(hub *cards.Hub, bot *botsv1.Bot) tea.Cmd {
	if bot.GetPeer() != "" {
		return hub.Fail("The Bot Session of a bot of a peer is on that icebath. Send it a message from here instead.")
	}
	hub.Busy("Opening the Bot Session of @" + bot.GetHandle() + "...")
	ctx := d.kit.Env.Ctx
	return tui.AsyncTo(hub, func() func() tea.Cmd {
		chat, err := d.service.Chat(ctx, &botsv1.ChatRequest{Bot: bot.GetHandle()})
		return func() tea.Cmd {
			if err != nil {
				return hub.Fail(tui.Reason(err))
			}
			hub.Quiet()
			d.opening.profile, d.opening.id = chat.GetProfile(), chat.GetSession()
			return hub.Leave()
		}
	})
}

// Asks for a message to the bot and sends it, saying how it stands once sent
func (d *desk) send(hub *cards.Hub, bot *botsv1.Bot, then func() tea.Cmd) tea.Cmd {
	return d.kit.Ask(hub, "Message to @"+bot.GetHandle(), cards.Field{Label: "Message",
		Help: "What the bot is sent, as though you typed it in its Bot Session. Its answer shows on its page."}, "Send",
		func(text string) tea.Cmd {
			return act(d, hub, "Sending...", func(ctx context.Context) (*botsv1.SendResponse, error) {
				return d.service.Send(ctx, &botsv1.SendRequest{Bot: bot.GetHandle(), Text: text})
			}, func(got *botsv1.SendResponse) string {
				return "Sent to @" + bot.GetHandle() + "; it " + standing(got.GetMessage()) + "."
			}, then)
		})
}

// Puts the Bot Session of the bot aside once the person says yes
func (d *desk) fresh(hub *cards.Hub, list *cards.List, bot *botsv1.Bot, then func() tea.Cmd) tea.Cmd {
	if bot.GetPeer() != "" {
		return hub.Fail("The Bot Session of a bot of a peer is put aside on that icebath.")
	}
	list.Confirm(cards.Question{Text: "Put the Bot Session of @" + bot.GetHandle() + " aside? Its next message starts a new one.",
		Verb: "Put aside"}, func() tea.Cmd {
		return act(d, hub, "Putting it aside...", func(ctx context.Context) (*botsv1.FreshResponse, error) {
			return d.service.Fresh(ctx, &botsv1.FreshRequest{Bot: bot.GetHandle()})
		}, func(got *botsv1.FreshResponse) string {
			if !got.GetExisted() {
				return "@" + bot.GetHandle() + " has no Bot Session yet."
			}
			return "The Bot Session of @" + bot.GetHandle() + " was put aside."
		}, then)
	})
	return nil
}

// Lifts the pause of the loop guard of the bot
func (d *desk) unpause(hub *cards.Hub, bot *botsv1.Bot, then func() tea.Cmd) tea.Cmd {
	if bot.GetPeer() != "" {
		return hub.Fail("The loop guard of a bot of a peer is on that icebath.")
	}
	return act(d, hub, "Lifting the pause...", func(ctx context.Context) (*botsv1.UnpauseResponse, error) {
		return d.service.Unpause(ctx, &botsv1.UnpauseRequest{Bot: bot.GetHandle()})
	}, func(got *botsv1.UnpauseResponse) string {
		if !got.GetPaused() {
			return "The loop guard of @" + bot.GetHandle() + " holds no pause."
		}
		return "@" + bot.GetHandle() + " takes the messages of other bots again."
	}, then)
}

// Time of a stamp, zero for none
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// How long ago a time was, short: minutes, hours or days; empty for none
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

// How a message stands, in a few words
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

// How the bot stands, in a few words: what it does, what waits for it and whether its loop guard holds
func state(bot *botsv1.Bot) string {
	if bot.GetPeer() != "" {
		return "on the peer " + bot.GetPeer()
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
	if working := standing.GetWorking(); working != "" {
		parts = append(parts, "working on "+working)
	}
	return strings.Join(parts, ", ")
}

// Mark of how the bot stands: cool while it answers, warm while a message waits or its loop guard holds, dim at rest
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

// Mark of how a message stands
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
