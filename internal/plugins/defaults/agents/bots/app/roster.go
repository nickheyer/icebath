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

// lobby displays the local and peer bot roster, polling every two seconds while visible.
type lobby struct {
	d    *desk
	hub  *cards.Hub
	list *cards.List
	// Active window session ID used when executing /bots commands.
	chat string
	// Latest fetched roster, unreachable peers, and non-bot local profiles.
	bots      []*botsv1.Bot
	unreached []*botsv1.Unreached
	others    []string
	loaded    bool
	err       error
	watching  bool
	// True when a background refresh was skipped while hidden, triggering a reload on focus.
	stale bool
	// Request sequence numbers used to discard out-of-order roster responses.
	asked, heard int
	// Cached table rows rebuilt when the roster changes.
	rows [][]string
}

// lobby opens the bot roster, or runs /bots subcommands or "open <bot>" directly.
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
	l.hub.Busy("Loading bots...")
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

// bot returns the bot at row i, or nil if out of range.
func (l *lobby) bot(i int) *botsv1.Bot {
	if i < 0 || i >= len(l.bots) {
		return nil
	}
	return l.bots[i]
}

// with runs an action on the selected bot row if present.
func (l *lobby) with(do func(bot *botsv1.Bot) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if bot := l.bot(i); bot != nil {
			return do(bot)
		}
		return nil
	}
}

// group returns the section heading for a bot row.
func (l *lobby) group(bot *botsv1.Bot) string {
	switch {
	case bot == nil:
		return ""
	case bot.GetPeer() != "":
		return "Peer " + plain(bot.GetPeer())
	}
	return "This icebath"
}

// open pushes the detail page for the selected bot.
func (l *lobby) open(bot *botsv1.Bot) tea.Cmd {
	return l.d.page(l.hub, bot.GetHandle())
}

// unreachedText formats an error summary for peers that failed to return their bots.
func unreachedText(unreached []*botsv1.Unreached) string {
	names := make([]string, len(unreached))
	for i, peer := range unreached {
		names[i] = strs.Filled(peer.GetPeer(), "peers")
	}
	return "Could not load bots from " + strs.And(names) + ": " + strs.Full(unreached[0].GetWhy())
}

// detail formats the header and role lines for the selected bot.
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

// facts builds the labeled metadata list for the selected bot.
func (l *lobby) facts(bot *botsv1.Bot) []render.Fact {
	if bot == nil {
		return nil
	}
	facts := []render.Fact{{Label: "State", Value: state(bot)}}
	if bot.GetPeer() != "" {
		return append(facts, render.Fact{Label: "Location", Value: "Peer " + plain(bot.GetPeer())})
	}
	teammates := "Off"
	if bot.GetTeammate() {
		teammates = "Enabled in Bot Session"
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

// botSession formats the status fact for a bot's Bot Session.
func botSession(bot *botsv1.Bot) render.Fact {
	if chat := bot.GetChat(); chat != nil {
		return render.Fact{Label: "Bot Session", Value: strs.Count(int(chat.GetMessages()), "message") + ", active " + ago(chat.GetActive()) + " ago"}
	}
	return render.Fact{Label: "Bot Session", Value: "Not created yet (created on first message)"}
}

// made builds table rows for all bots in the roster.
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

// load fetches the roster, discards stale responses, preserves selection, and invokes then if provided.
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
				// Show an error toast only on initial failure or newly unreachable peers.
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

// reload refreshes the roster after a mutation.
func (l *lobby) reload() tea.Cmd { return l.load(nil) }

// reread performs a user-triggered roster refresh with a busy indicator.
func (l *lobby) reread() tea.Cmd {
	l.hub.Busy("Loading bots...")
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

// watch starts periodic polling while the roster is the active view.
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

// add prompts the user to select a non-bot profile and set its bot title.
func (l *lobby) add() tea.Cmd {
	if !l.loaded {
		return l.hub.Fail("Still loading bots. Try again in a moment.")
	}
	if len(l.others) == 0 {
		return l.hub.Fail("Every profile on this icebath is already a bot. Create another profile in /profiles first.")
	}
	choices := make([]tui.Choice, len(l.others))
	for i, name := range l.others {
		choices[i] = tui.Choice{ID: name, Title: plain(name)}
	}
	return l.d.kit.PickFrom(l.hub, "Create bot", []string{"Select a profile to enable as a bot:"}, "Next", choices, "",
		func(choice tui.Choice) tea.Cmd {
			field := cards.Field{Label: "Title", Value: choice.Title, Select: true, Help: "Name shown to teammates and on this screen."}
			return l.d.kit.AskAny(l.hub, "Bot title", field, "Create",
				func(title string) tea.Cmd {
					return act(l.d, l.hub, "Creating bot...", func(ctx context.Context) (*botsv1.AddResponse, error) {
						return l.d.service.Add(ctx, &botsv1.AddRequest{Name: choice.ID, Title: &title})
					}, func(got *botsv1.AddResponse) string {
						return "@" + got.GetBot().GetHandle() + " is now a bot (" + got.GetBot().GetName() + ")."
					}, l.reload)
				})
		})
}

// title prompts to rename the bot's display title.
func (l *lobby) title(bot *botsv1.Bot) tea.Cmd {
	if bot.GetPeer() != "" {
		return l.hub.Fail("A peer bot's title can only be changed on that icebath.")
	}
	return l.d.kit.AskAny(l.hub, "Title for @"+plain(bot.GetHandle()), cards.Field{Label: "Title", Value: plain(bot.GetTitle()), Select: true,
		Help: "Name shown to teammates and on this screen."}, "Save",
		func(title string) tea.Cmd {
			return act(l.d, l.hub, "Saving...", func(ctx context.Context) (*botsv1.AddResponse, error) {
				return l.d.service.Add(ctx, &botsv1.AddRequest{Name: bot.GetProfile(), Title: &title})
			}, func(got *botsv1.AddResponse) string {
				return "@" + got.GetBot().GetHandle() + " renamed to " + got.GetBot().GetName() + "."
			}, l.reload)
		})
}

// remove confirms and removes a bot from the roster without deleting its profile or Bot Session.
func (l *lobby) remove(bot *botsv1.Bot) tea.Cmd {
	if bot.GetPeer() != "" {
		return l.hub.Fail("A peer bot can only be removed on that icebath.")
	}
	l.list.Confirm(cards.Question{Text: "Remove @" + plain(bot.GetHandle()) + " from the bot roster? Its profile and Bot Session remain intact.",
		Verb: "Remove"}, func() tea.Cmd {
		return act(l.d, l.hub, "Removing bot...", func(ctx context.Context) (*botsv1.RemoveResponse, error) {
			return l.d.service.Remove(ctx, &botsv1.RemoveRequest{Bot: bot.GetHandle()})
		}, func(*botsv1.RemoveResponse) string {
			return "Removed @" + bot.GetHandle() + " from the roster."
		}, l.reload)
	})
	return nil
}

// command executes a /bots command against the active session and displays the output.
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

// answered sanitizes and renders command output as wrapped markdown lines.
func (l *lobby) answered(md *render.Markdown, output string, w int) []string {
	return strings.Split(md.Render(drawable(output), max(w, 1), l.d.kit.Env.Theme), "\n")
}
