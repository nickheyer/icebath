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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Roster dialog listing the bots on this icebath first, then the bots on each peer, each with its status. The roster is read again every
// two seconds while it is the view on top, and Enter opens a bot page
type lobby struct {
	d    *desk
	hub  *cards.Hub
	list *cards.List
	// Focused window session when the roster opened. Words typed after /bots run against this session
	chat string
	// Roster from the last read: the bots, the peers with unreadable bots and the profiles that are not bots
	bots      []*botsv1.Bot
	unreached []*botsv1.Unreached
	others    []string
	loaded    bool
	err       error
	watching  bool
	// A read passed the list by while another view covered it or the dialog was out of view, so it is read once it is back on top
	stale bool
	// Count of the reads asked, and the newest one shown, so a read that answers after a later one is dropped
	asked, heard int
	// Rows as last made, made again only once a read changed the roster
	rows [][]string
}

// Opens the roster. Words typed after /bots run as a /bots command, and the answer shows on a page over the list. The words open <bot>
// show the page for that bot instead
func (d *desk) lobby(argument string) tea.Cmd {
	l := &lobby{d: d, chat: front(d.kit)}
	t := d.kit.Env.Theme
	l.list = cards.NewList(d.kit.Env, cards.ListSpec{
		Title:   "Bots",
		Glyph:   t.Glyphs.Agent,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{botsContext},
		Primary: "hub.use",
		Columns: []render.Column{{}, {Flex: 1, Rank: render.Stays}, {}, {Flex: 1, Rank: -1}},
		Rows:    func() [][]string { return l.rows },
		Group:   func(i int) string { return l.group(l.bot(i)) },
		Words: func(i int) string {
			bot := l.bot(i)
			return strings.Join([]string{bot.GetProfile(), bot.GetTitle(), bot.GetRole()}, " ")
		},
		Detail: func(i int) []string { return l.detail(l.bot(i)) },
		Facts:  func(i int) []render.Fact { return l.facts(l.bot(i)) },
		Empty: func() string {
			if !l.loaded {
				return ""
			}
			return tui.Waiting(l.loaded, l.err, "No bots yet.")
		},
		OnFocus: func(*cards.List) tea.Cmd {
			if !l.stale {
				return l.watch()
			}
			l.stale = false
			return tea.Batch(l.watch(), l.load(nil))
		},
		Free: map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if l.bot(i) == nil {
				return []wm.Hint{{Action: "hub.add", Label: "add"}}
			}
			return nil
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": l.with(l.open),
			"hub.add": func(*cards.List, int) tea.Cmd { return l.add() },
			"hub.rename": l.with(func(bot *botsv1.Bot) tea.Cmd {
				return l.title(bot)
			}),
			"hub.remove":   l.with(l.remove),
			"bots.send":    l.with(func(bot *botsv1.Bot) tea.Cmd { return d.send(l.hub, bot, l.reload) }),
			"bots.chat":    l.with(func(bot *botsv1.Bot) tea.Cmd { return d.chat(l.hub, bot) }),
			"bots.fresh":   l.with(func(bot *botsv1.Bot) tea.Cmd { return d.fresh(l.hub, l.list, bot, l.reload) }),
			"bots.unpause": l.with(func(bot *botsv1.Bot) tea.Cmd { return d.unpause(l.hub, bot, l.reload) }),
			"hub.refresh":  func(*cards.List, int) tea.Cmd { return l.reread() },
		},
	})
	l.list.ToggleDetail()
	hub, cmd := d.kit.Show(Screen, l.list)
	l.hub = hub
	l.hub.OnClose(d.opened)
	l.hub.Busy("Reading the bots...")
	var then func() tea.Cmd
	words := strings.TrimSpace(argument)
	switch first, rest, _ := strings.Cut(words, " "); {
	case words == "":
	case first == "open" && strings.TrimSpace(rest) != "":
		then = func() tea.Cmd { return l.d.page(l.hub, strings.TrimSpace(rest)) }
	default:
		then = func() tea.Cmd { return l.command(words) }
	}
	return tea.Batch(cmd, l.load(then), l.watch())
}

// Returns the bot on row i, or nil when i is out of range
func (l *lobby) bot(i int) *botsv1.Bot {
	if i < 0 || i >= len(l.bots) {
		return nil
	}
	return l.bots[i]
}

// Wraps an action on the selected row's bot. A row with no bot does nothing
func (l *lobby) with(do func(bot *botsv1.Bot) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if bot := l.bot(i); bot != nil {
			return do(bot)
		}
		return nil
	}
}

// Group heading for a bot: one heading for the bots on this icebath and one per peer
func (l *lobby) group(bot *botsv1.Bot) string {
	switch {
	case bot == nil:
		return ""
	case bot.GetPeer() != "":
		return "Peer " + plain(bot.GetPeer())
	}
	return "This icebath"
}

// Opens the bot page over the roster
func (l *lobby) open(bot *botsv1.Bot) tea.Cmd {
	return l.d.page(l.hub, bot.GetHandle())
}

// Sentence listing the peers with unreadable bots, followed by the first reason
func unreachedText(unreached []*botsv1.Unreached) string {
	names := make([]string, len(unreached))
	for i, peer := range unreached {
		names[i] = strs.Filled(peer.GetPeer(), "the list of peers")
	}
	return "The bots on " + strs.And(names) + " could not be read: " + strs.Full(unreached[0].GetWhy())
}

// Detail pane lines for a bot: its name and handle, then its role. The facts list follows these lines
func (l *lobby) detail(bot *botsv1.Bot) []string {
	if bot == nil {
		return nil
	}
	t := l.d.kit.Env.Theme
	lines := []string{render.Heading(plain(bot.GetName()), t) + render.Dim(" · @"+plain(bot.GetHandle()), t)}
	if role := plain(bot.GetRole()); role != "" {
		lines = append(lines, role)
	}
	return lines
}

// Labeled facts about a bot under the roster: its state, its peer, its teammate rules, its Bot Session, its newest session and its newest
// message
func (l *lobby) facts(bot *botsv1.Bot) []render.Fact {
	if bot == nil {
		return nil
	}
	facts := []render.Fact{{Label: "State", Value: state(bot)}}
	if bot.GetPeer() != "" {
		return append(facts, render.Fact{Label: "Lives on", Value: "The peer " + plain(bot.GetPeer())})
	}
	teammates := "Its teammate rules are off"
	if bot.GetTeammate() {
		teammates = "Its Bot Session knows them and can message them"
	}
	facts = append(facts, render.Fact{Label: "Teammates", Value: teammates}, botSession(bot))
	if newest := bot.GetNewest(); newest != nil {
		facts = append(facts, render.Fact{Label: "Newest session", Value: strs.Filled(plain(newest.GetTitle()), plain(newest.GetPreview()),
			plain(newest.GetSession())) + ", active " + ago(newest.GetActive()) + " ago"})
	}
	if last := bot.GetStanding().GetLast(); last != nil {
		facts = append(facts, render.Fact{Label: "Newest message", Value: plain(last.GetFrom()) + " → @" + plain(last.GetTo()) + ", " +
			standing(last) + ": " + plain(last.GetText())})
	}
	return facts
}

// Fact about a bot's Bot Session: its message count and last activity, or a note that its first message creates the session
func botSession(bot *botsv1.Bot) render.Fact {
	if chat := bot.GetChat(); chat != nil {
		return render.Fact{Label: "Bot Session", Value: strs.Count(int(chat.GetMessages()), "message") + ", active " + ago(chat.GetActive()) + " ago"}
	}
	return render.Fact{Label: "Bot Session", Value: "None yet. Its first message creates it"}
}

// Row cells for every bot: status mark, name with a note when the bot is this profile, handle and status in words
func (l *lobby) made() [][]string {
	t := l.d.kit.Env.Theme
	rows := make([][]string, len(l.bots))
	for i, bot := range l.bots {
		name := plain(bot.GetName())
		if bot.GetSelf() {
			name += render.Dim(" (this profile)", t)
		}
		rows[i] = []string{mark(bot, t), name, render.Dim("@"+plain(bot.GetHandle()), t), render.Dim(state(bot), t)}
	}
	return rows
}

// Reads the roster again and keeps the cursor on the same bot, then runs then when given. The answer to a read older than the newest
// answer already shown changes nothing
func (l *lobby) load(then func() tea.Cmd) tea.Cmd {
	l.asked++
	at, before := l.asked, l.bots
	ctx := l.d.kit.Env.Ctx
	return tui.AsyncTo(l.hub, func() func() tea.Cmd {
		read, err := l.d.service.Roster(ctx, &botsv1.RosterRequest{})
		same := err == nil && slices.EqualFunc(read.GetBots(), before, func(a, b *botsv1.Bot) bool { return proto.Equal(a, b) })
		return func() tea.Cmd {
			var told tea.Cmd
			if at > l.heard {
				l.heard = at
				if !l.loaded {
					l.hub.Quiet()
				}
				changed := !same || !l.loaded || l.err != nil
				// The first failure after a good read, and peers that newly could not be read, raise the reason once as a toast, so the
				// watch's reads do not repeat it
				switch {
				case err != nil && l.err == nil:
					told = l.hub.Fail(lang.Reason(err))
				case err == nil && len(read.GetUnreached()) > 0 && len(l.unreached) == 0:
					told = l.hub.Fail(unreachedText(read.GetUnreached()))
				}
				l.loaded, l.err = true, err
				if err == nil {
					l.unreached, l.others = read.GetUnreached(), read.GetOthers()
				}
				if err == nil && changed {
					held := l.bot(l.list.Index()).GetHandle()
					l.bots = read.GetBots()
					l.rows = l.made()
					if kept := slices.IndexFunc(l.bots, func(bot *botsv1.Bot) bool { return bot.GetHandle() == held }); kept >= 0 {
						l.list.Select(kept)
					}
				}
				l.list.Refresh()
			}
			if then != nil {
				return tea.Batch(told, then())
			}
			return told
		}
	})
}

// Reads the roster again after a change
func (l *lobby) reload() tea.Cmd { return l.load(nil) }

// Reads the roster again on user request and shows a busy note along the bottom until the newest read answers
func (l *lobby) reread() tea.Cmd {
	l.hub.Busy("Reading the bots...")
	asked := 0
	cmd := l.load(func() tea.Cmd {
		if asked == l.asked {
			l.hub.Quiet()
		}
		return nil
	})
	asked = l.asked
	return cmd
}

// Reads the roster again every two seconds while the list is the view on top of the dialog shown. The list coming back on top starts it
// again
func (l *lobby) watch() tea.Cmd {
	if l.watching {
		return nil
	}
	l.watching = true
	return l.tick()
}

func (l *lobby) tick() tea.Cmd {
	return tui.After(l.d.kit.Env.Ctx, listEvery, func() tea.Cmd {
		switch {
		case !l.hub.Shown():
			l.watching, l.stale = false, true
			return nil
		case l.hub.Waiting():
			return l.tick()
		case l.hub.Top() != wm.Card(l.list):
			l.stale = true
			return l.tick()
		}
		return tea.Batch(l.tick(), l.load(nil))
	})
}

// Turns a profile on this icebath into a bot: the user picks a profile that is not a bot yet, then sets the bot title
func (l *lobby) add() tea.Cmd {
	if !l.loaded {
		return l.hub.Fail("The bots are still being read. Try again in a moment.")
	}
	if len(l.others) == 0 {
		return l.hub.Fail("Every profile on this icebath is already a bot. Create another profile in /profiles first.")
	}
	choices := make([]tui.Choice, len(l.others))
	for i, name := range l.others {
		choices[i] = tui.Choice{ID: name, Title: plain(name)}
	}
	return l.d.kit.PickFrom(l.hub, "Create bot", []string{"Which profile becomes a bot its teammates can message?"}, "Next", choices, "",
		func(choice tui.Choice) tea.Cmd {
			field := cards.Field{Label: "Title", Value: choice.Title, Select: true, Help: "Name shown to teammates and on this screen."}
			return l.d.kit.AskAny(l.hub, "Title of the bot", field, "Create",
				func(title string) tea.Cmd {
					return act(l.d, l.hub, "Making the bot...", func(ctx context.Context) (*botsv1.AddResponse, error) {
						return l.d.service.Add(ctx, &botsv1.AddRequest{Name: choice.ID, Title: &title})
					}, func(got *botsv1.AddResponse) string {
						return "@" + got.GetBot().GetHandle() + " is a bot now, shown as " + got.GetBot().GetName() + "."
					}, l.reload)
				})
		})
}

// Gives the bot another title, or none
func (l *lobby) title(bot *botsv1.Bot) tea.Cmd {
	if bot.GetPeer() != "" {
		return l.hub.Fail("A peer bot's title can only be changed on that icebath.")
	}
	return l.d.kit.AskAny(l.hub, "Title of @"+plain(bot.GetHandle()), cards.Field{Label: "Title", Value: plain(bot.GetTitle()), Select: true,
		Help: "Name shown to teammates and on this screen."}, "Save",
		func(title string) tea.Cmd {
			return act(l.d, l.hub, "Saving...", func(ctx context.Context) (*botsv1.AddResponse, error) {
				return l.d.service.Add(ctx, &botsv1.AddRequest{Name: bot.GetProfile(), Title: &title})
			}, func(got *botsv1.AddResponse) string {
				return "@" + got.GetBot().GetHandle() + " is shown as " + got.GetBot().GetName() + " now."
			}, l.reload)
		})
}

// Takes the bot off the roster once the user says yes
func (l *lobby) remove(bot *botsv1.Bot) tea.Cmd {
	if bot.GetPeer() != "" {
		return l.hub.Fail("A peer bot can only be removed on that icebath.")
	}
	l.list.Confirm(cards.Question{Text: "Take @" + plain(bot.GetHandle()) + " off the roster? Its profile and its Bot Session stay.",
		Verb: "Remove"}, func() tea.Cmd {
		return act(l.d, l.hub, "Taking it off...", func(ctx context.Context) (*botsv1.RemoveResponse, error) {
			return l.d.service.Remove(ctx, &botsv1.RemoveRequest{Bot: bot.GetHandle()})
		}, func(*botsv1.RemoveResponse) string {
			return "@" + bot.GetHandle() + " is off the roster."
		}, l.reload)
	})
	return nil
}

// Runs words typed after /bots against the focused window session and shows the answer on a page over the roster
func (l *lobby) command(words string) tea.Cmd {
	title := "/bots " + plain(words)
	l.hub.Busy("Running " + title + "...")
	ctx := l.d.kit.Env.Ctx
	return tui.AsyncTo(l.hub, func() func() tea.Cmd {
		answer, err := l.d.service.Command(ctx, &botsv1.CommandRequest{Session: l.chat, Words: words})
		return func() tea.Cmd {
			l.hub.Quiet()
			if err != nil {
				return l.hub.Fail(lang.Reason(err))
			}
			md := render.NewMarkdown()
			output := answer.GetOutput()
			page := cards.NewPage(l.d.kit.Env, cards.PageSpec{Title: title, Key: Screen + ":command",
				Lines: func(w int) []string { return l.answered(md, output, w) }})
			return tea.Batch(l.hub.Push(page), l.reload())
		}
	})
}

// answered returns the lines of the answer to a /bots command at the width, drawn as markdown once the answer is safe to draw, since it
// quotes bot names, messages and what peers said
func (l *lobby) answered(md *render.Markdown, output string, w int) []string {
	return strings.Split(md.Render(drawable(output), max(w, 1), l.d.kit.Env.Theme), "\n")
}
