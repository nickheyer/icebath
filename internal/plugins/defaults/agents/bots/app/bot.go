package app

import (
	"context"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/proto"

	botsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bots/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Messages of a bot its page reads
const pageMessages = 100

// The page of one bot over the roster: what it is, its Bot Session with its newest message and how its messages stand above, its messages
// to it and from it below, each with its reply or why it got none, read again every second while the page is the view on top
type page struct {
	d    *desk
	hub  *cards.Hub
	list *cards.List
	// The bot as it was named, its handle once read
	named    string
	bot      *botsv1.Bot
	messages []*botsv1.Message
	loaded   bool
	err      error
	watching bool
	asked    int
	heard    int
	rows     [][]string
}

// Opens the page of the bot the words name over the hub
func (d *desk) page(hub *cards.Hub, named string) tea.Cmd {
	p := &page{d: d, hub: hub, named: named}
	t := d.kit.Env.Theme
	p.list = cards.NewList(d.kit.Env, cards.ListSpec{
		Title:   "@" + strings.TrimPrefix(named, "@"),
		Glyph:   t.Glyphs.Agent,
		Key:     Screen + ":bot",
		Context: cards.HubContext,
		Shared:  []string{botsContext},
		Columns: []render.Column{{}, {}, {}, {}, {Flex: 1}},
		// The title shows the bot's name, and the frame's trailer shows its state, so its changes move no row. The roster's detail pane shows
		// its Bot Session and its newest session
		Status: func() string {
			if p.bot == nil {
				return ""
			}
			return strs.Capital(state(p.bot))
		},
		Rows:   func() [][]string { return p.rows },
		Words:  func(i int) string { return p.message(i).GetId() + " " + p.message(i).GetReply() },
		Detail: func(i int) []string { return p.detail(p.message(i)) },
		Empty: func() string {
			if !p.loaded {
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "No messages yet.")
		},
		OnFocus: func(*cards.List) tea.Cmd { return tea.Batch(p.watch(), p.load()) },
		Free:    map[string]bool{"bots.send": true, "bots.chat": true, "bots.fresh": true, "bots.unpause": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			hints := []wm.Hint{{Action: "bots.send"}}
			if p.bot.GetPeer() == "" {
				hints = append(hints, wm.Hint{Action: "bots.chat"})
			}
			if message := p.message(i); going(message) {
				hints = append(hints, wm.Hint{Action: "bots.stop"})
			} else if message != nil && message.GetStatus() != settled {
				hints = append(hints, wm.Hint{Action: "bots.resend"})
			}
			return hints
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"bots.send":    p.with(func(bot *botsv1.Bot) tea.Cmd { return d.send(p.hub, bot, p.load) }),
			"bots.chat":    p.with(func(bot *botsv1.Bot) tea.Cmd { return d.chat(p.hub, bot) }),
			"bots.fresh":   p.with(func(bot *botsv1.Bot) tea.Cmd { return d.fresh(p.hub, p.list, bot, p.load) }),
			"bots.unpause": p.with(func(bot *botsv1.Bot) tea.Cmd { return d.unpause(p.hub, bot, p.load) }),
			"bots.stop":    func(_ *cards.List, i int) tea.Cmd { return p.stop(p.message(i)) },
			"bots.resend":  func(_ *cards.List, i int) tea.Cmd { return p.resend(p.message(i)) },
			"hub.refresh":  func(*cards.List, int) tea.Cmd { p.hub.Busy("Reading the bot..."); return p.load() },
		},
	})
	p.list.ToggleDetail()
	hub.Busy("Reading the bot...")
	return tea.Batch(hub.Push(p.list), p.load(), p.watch())
}

// Message of row i, nil for no row
func (p *page) message(i int) *botsv1.Message {
	if i < 0 || i >= len(p.messages) {
		return nil
	}
	return p.messages[i]
}

// Action on the bot of the page, said to wait while it is still being read
func (p *page) with(do func(bot *botsv1.Bot) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(*cards.List, int) tea.Cmd {
		if p.bot == nil {
			return p.hub.Fail("The bot is still being read. Try again in a moment.")
		}
		return do(p.bot)
	}
}

// detail returns the lines under the messages about one: its sender, recipient and time, its text, and its reply or failure.
func (p *page) detail(message *botsv1.Message) []string {
	if message == nil {
		return nil
	}
	t := p.d.kit.Env.Theme
	lines := []string{render.Heading(message.GetFrom()+" → @"+message.GetTo(), t) + render.Dim(" · "+standing(message)+", sent "+
		ago(message.GetCreated())+" ago, "+message.GetId(), t)}
	lines = append(lines, strings.Split(render.Untab(strings.TrimSpace(message.GetText())), "\n")...)
	switch {
	case message.GetReply() != "":
		return render.Blocks(lines, render.Section("Reply", strings.Split(render.Untab(strings.TrimSpace(message.GetReply())), "\n"), t))
	case message.GetError() != "":
		return render.Blocks(lines, []string{render.Bad(message.GetError(), t)})
	}
	return lines
}

// Cells of every message: the mark of how it stands, how long ago it was sent, who sent it, how it stands and what it said
func (p *page) made() [][]string {
	t := p.d.kit.Env.Theme
	rows := make([][]string, len(p.messages))
	for i, message := range p.messages {
		rows[i] = []string{messageMark(message, t), render.Dim(ago(message.GetCreated()), t), message.GetFrom() + " → @" + message.GetTo(),
			render.Dim(standing(message), t), strs.Line(message.GetText())}
	}
	return rows
}

// Reads the bot and its messages again, the cursor kept on the message it was on. A read that answers after a read asked later is dropped
func (p *page) load() tea.Cmd {
	p.asked++
	at, before := p.asked, p.messages
	named := p.named
	if p.bot != nil {
		named = p.bot.GetHandle()
	}
	ctx := p.d.kit.Env.Ctx
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		read, err := p.d.service.Bot(ctx, &botsv1.BotRequest{Bot: named, Messages: pageMessages})
		same := err == nil && slices.EqualFunc(read.GetMessages(), before, func(a, b *botsv1.Message) bool { return proto.Equal(a, b) })
		return func() tea.Cmd {
			if at <= p.heard {
				return nil
			}
			p.heard = at
			if p.hub.Waiting() {
				p.hub.Quiet()
			}
			first, was := !p.loaded, p.err
			p.loaded, p.err = true, err
			if err != nil {
				p.list.Refresh()
				// The first read's failure and the first failure after a good read raise the reason as a toast, so the watch's reads do not
				// repeat it
				if first || was == nil {
					return p.hub.Fail(tui.Reason(err))
				}
				return nil
			}
			p.bot = read.GetBot()
			p.list.Retitle(p.bot.GetName() + " @" + p.bot.GetHandle())
			if !same || first {
				held := p.message(p.list.Index()).GetId()
				p.messages = read.GetMessages()
				p.rows = p.made()
				if kept := slices.IndexFunc(p.messages, func(m *botsv1.Message) bool { return m.GetId() == held }); kept >= 0 {
					p.list.Select(kept)
				}
			}
			p.list.Refresh()
			return nil
		}
	})
}

// Reads the page again every second while it is the view on top
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

func (p *page) tick() tea.Cmd {
	return tui.After(p.d.kit.Env.Ctx, pageEvery, func() tea.Cmd {
		switch {
		case !p.hub.Shown() || !p.hub.Holds(p.list):
			p.watching = false
			return nil
		case p.hub.Waiting(), p.hub.Top() != wm.Card(p.list):
			return p.tick()
		}
		return tea.Batch(p.tick(), p.load())
	})
}

// Stops the message, one on its way
func (p *page) stop(message *botsv1.Message) tea.Cmd {
	if !going(message) {
		return p.hub.Fail("Only a message on its way can be stopped.")
	}
	return act(p.d, p.hub, "Stopping...", func(ctx context.Context) (*botsv1.StopResponse, error) {
		return p.d.service.Stop(ctx, &botsv1.StopRequest{Id: message.GetId()})
	}, func(got *botsv1.StopResponse) string {
		if going(got.GetMessage()) {
			return "The message to @" + got.GetMessage().GetTo() + " is being stopped."
		}
		return "Stopped the message to @" + got.GetMessage().GetTo() + "."
	}, p.load)
}

// Sends the message again, one that did not get through
func (p *page) resend(message *botsv1.Message) tea.Cmd {
	if message == nil || going(message) || message.GetStatus() == settled {
		return p.hub.Fail("Only a message that did not get through is sent again.")
	}
	return act(p.d, p.hub, "Sending again...", func(ctx context.Context) (*botsv1.ResendResponse, error) {
		return p.d.service.Resend(ctx, &botsv1.ResendRequest{Id: message.GetId()})
	}, func(got *botsv1.ResendResponse) string {
		return "Sent to @" + got.GetMessage().GetTo() + " again; it " + standing(got.GetMessage()) + "."
	}, p.load)
}
