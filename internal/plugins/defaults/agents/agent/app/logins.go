package app

import (
	"cmp"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/profile"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap context for the question about an exhausted account. It takes list keys: the arrows, enter and a number
const limitContext = "agent.limit"

// One choice in the exhausted-account question: its label, what it does, the word on its button and the function that runs it
type loginAction struct {
	label, does, verb string
	run               func() tea.Cmd
}

// limitSheet is the question in the window after the session's account reached its limit: switch to a ready account, wait for its reset,
// retry now, let the session or the provider rotate accounts, or add an account.
type limitSheet struct {
	chat  *chat
	intro string
	acts  []loginAction
	row   int
	// The failure note from the last choice that did not go through, and whether a choice is running
	note    string
	running bool
	// drawn has the last laid-out rows and their inputs. picks has the choice on each row, or -1 for a row without a choice, so a click picks
	// the choice under the pointer. cursor is the cursor choice's last row, which the sheet keeps visible as the cursor moves.
	drawn  limitLines
	picks  []int
	cursor int
	scroll sheetScroll
}

// limitLines has a limit sheet's last laid-out rows and their inputs: the width, the look, the cursor's row, whether a choice runs and the
// last choice's note. It also has the choice on each row and the cursor choice's last row.
type limitLines struct {
	width, row int
	look       theme.ID
	running    bool
	note       string
	lines      []string
	picks      []int
	cursor     int
}

func (q *limitSheet) Title() string      { return "Account limit reached" }
func (q *limitSheet) Key() string        { return q.chat.key + ":limit" }
func (q *limitSheet) Init() tea.Cmd      { return nil }
func (q *limitSheet) Contexts() []string { return []string{limitContext} }
func (q *limitSheet) ClosesItself() bool { return true }
func (q *limitSheet) Guarded() bool      { return true }
func (q *limitSheet) Sticky() bool       { return true }
func (q *limitSheet) PassesWheel() bool  { return true }

// Grabs reports whether a press on the cell grabs the thumb on the sheet's scrollbar, so the drag moves the thumb.
func (q *limitSheet) Grabs(x, y int) bool { return q.scroll.scroll.Grabs(x, y) }

// Hover lights the part of the sheet's scrollbar under the pointer and reports whether that changed.
func (q *limitSheet) Hover(x, y int) bool { return q.scroll.hover(x, y) }

// Size of the question at the width: the full width and one row per line, up to the available height
func (q *limitSheet) FitIn(w, h int) (int, int) {
	return w, min(len(q.lines(w)), h)
}

func (q *limitSheet) View(w, h int) string {
	lines := q.lines(w)
	return q.scroll.view(lines, q.picks, q.cursor, w, h, q.chat.kit.Env.Theme)
}

// No key reaches the question while a choice runs
func (q *limitSheet) Answers(string) bool {
	return !q.running
}

func (q *limitSheet) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	return q, q.update(msg)
}

// Hints returns the question's buttons: what enter does on the row under the cursor, then putting the question away. A button without
// enter, esc, y or n takes a number past the numbered choices (keyed), so no button shows a choice's number.
func (q *limitSheet) Hints() []wm.Hint {
	if q.running || len(q.acts) == 0 {
		return nil
	}
	return keyed(q.chat.kit.Env.Keys, len(q.acts), []wm.Hint{{Action: "palette.pick", Label: q.acts[q.row].verb},
		{Action: "palette.close", Label: "not now"}})
}

// update takes the sheet's keys and clicks: the arrows move the cursor, enter, a number key or a click runs a choice, and esc puts the
// question away.
func (q *limitSheet) update(msg tea.Msg) tea.Cmd {
	if q.scroll.mouse(msg) {
		return nil
	}
	switch msg := msg.(type) {
	case wm.ActionMsg:
		if q.scroll.act(msg.ID) {
			return nil
		}
		switch msg.ID {
		case "palette.up":
			q.row = (q.row - 1 + len(q.acts)) % len(q.acts)
		case "palette.down":
			q.row = (q.row + 1) % len(q.acts)
		case "palette.pick":
			return q.pick()
		case "palette.close":
			return q.chat.dropLimit()
		}
	case tea.KeyPressMsg:
		if n, err := strconv.Atoi(msg.String()); err == nil && n >= 1 && n <= len(q.acts) {
			q.row = n - 1
			return q.pick()
		}
	case tea.MouseClickMsg:
		// A click on a choice runs it, like its number key
		if row, ok := pickAt(q.picks, q.scroll.top(), msg.Y); ok && msg.Button == tea.MouseLeft {
			q.row = row
			return q.pick()
		}
	}
	return nil
}

// Runs the choice under the cursor
func (q *limitSheet) pick() tea.Cmd {
	if q.running || len(q.acts) == 0 {
		return nil
	}
	q.running, q.note = true, ""
	return q.acts[q.row].run()
}

// lines returns the question's rows in a sheet w columns wide: the event, then each choice and its effect, then the running choice or the
// last choice's failure reason, each block space.Gap rows apart from the next, its text from space.Lead to the sheet's last text column and
// the cursor in the mark column. It lays the rows out again only when their inputs change.
func (q *limitSheet) lines(w int) []string {
	look := q.chat.kit.Env.Theme
	now := limitLines{width: w, row: q.row, look: look.ID(), running: q.running, note: q.note}
	if kept := q.drawn; kept.lines != nil && kept.width == now.width && kept.row == now.row && kept.look == now.look &&
		kept.running == now.running && kept.note == now.note {
		q.picks, q.cursor = kept.picks, kept.cursor
		return kept.lines
	}
	now.lines = q.draw(lineWidth(w), look)
	now.picks, now.cursor = q.picks, q.cursor
	q.drawn = now
	return now.lines
}

// draw lays the question's rows out from the mark column, with w columns of text. The intro, the choices and the note quote account names,
// the provider's title, the provider's reason and the server's words, so each goes through safeLine.
func (q *limitSheet) draw(w int, look theme.Theme) []string {
	paint := func(tint func(string, theme.Theme) string) func(string) string {
		return func(text string) string { return tint(text, look) }
	}
	lines := append(atLead("", safeLine(q.intro), w, paint(render.Warm)), make([]string, space.Gap)...)
	labels := make([]string, len(q.acts))
	for r, act := range q.acts {
		labels[r] = safeLine(act.label + " · " + act.does)
	}
	answered, picks, end := choices(labels, q.row, w, look)
	q.picks, q.cursor = append(unpicked(len(lines)), picks...), len(lines)+end
	lines = append(lines, answered...)
	if q.running {
		lines = append(append(lines, make([]string, space.Gap)...), atLead("", "Working on it...", w, paint(render.Dim))...)
	}
	if note := safeLine(q.note); note != "" {
		lines = append(append(lines, make([]string, space.Gap)...), atLead("", note, w, paint(render.Bad))...)
	}
	return lines
}

// Removes the exhausted-account question from the window
func (c *chat) dropLimit() tea.Cmd {
	if c.limit == nil {
		return nil
	}
	sheet := c.limit
	c.limit = nil
	return c.kit.WM.DismissCard(sheet)
}

// Asks in the window what to do once the account the session is on reached its limit. A newer question replaces the one before
func (c *chat) exhausted(event *agentv1.AccountExhausted) tea.Cmd {
	if c.readOnly() {
		return nil
	}
	kit := c.kit
	id, on := cmp.Or(event.GetSessionId(), c.id), c.on()
	// The server gets the provider ID in the profile, and the words use the provider title a user knows
	name, at, title := event.GetAccount().GetName(), event.GetProvider(), cmp.Or(event.GetProviderTitle(), event.GetProvider())
	when := ""
	if event.GetResets() != nil {
		when = event.GetResets().AsTime().Local().Format("15:04")
	}
	q := &limitSheet{chat: c}
	// Settling a choice notes the result in the window and dismisses the question. Refusing one shows the reason in the question, which
	// stays open
	settle := func(done string) tea.Cmd {
		c.log.note(done)
		return c.dropLimit()
	}
	refuse := func(said string) tea.Cmd {
		q.running, q.note = false, said
		return nil
	}
	// Sets the session account through the server's SetAccount, then notes what the server said and, after a retry, what else was done
	setAccount := func(request *agentv1.SetAccountRequest, then string) tea.Cmd {
		return tui.Async(func() func() tea.Cmd {
			response, err := c.desk.agents.SetAccount(kit.Env.Ctx, request)
			return func() tea.Cmd {
				switch {
				case err != nil:
					return refuse(lang.Reason(err))
				case response.GetWarning() != "":
					return refuse(response.GetWarning())
				case !response.GetRetried():
					return settle(response.GetSaid())
				}
				return settle(strings.TrimSpace(response.GetSaid() + " " + then))
			}
		})
	}
	wait := func(now bool, done string) tea.Cmd {
		return tui.Async(func() func() tea.Cmd {
			response, err := c.desk.agents.WaitAccount(kit.Env.Ctx, &agentv1.WaitAccountRequest{SessionId: id, Provider: at, Now: now, Profile: on})
			return func() tea.Cmd {
				switch {
				case err != nil:
					return refuse(lang.Reason(err))
				case response.GetState() == "idle":
					return refuse("The provider did not say when the account resets. Retry now, or switch to another account.")
				}
				// When waiting, the note gives the retry time the server set, which can differ from the reset time the question named
				if at := response.GetRetryAt(); !now && at != nil {
					return settle("Retrying last message at " + at.AsTime().Local().Format("15:04") + ".")
				}
				return settle(done)
			}
		})
	}
	for _, ready := range event.GetReady() {
		account, other := ready.GetId(), cmp.Or(ready.GetName(), ready.GetId())
		q.acts = append(q.acts, loginAction{"Switch to " + other, "Use this account for this session and retry your last message", "switch",
			func() tea.Cmd {
				return setAccount(&agentv1.SetAccountRequest{SessionId: id, Provider: at, Account: account, Retry: true, Profile: on},
					"Retrying last message.")
			}})
	}
	if when != "" {
		q.acts = append(q.acts, loginAction{"Wait until " + when, "Retry your last message once the account resets", "wait", func() tea.Cmd {
			return wait(false, "Retrying last message at "+when+".")
		}})
	}
	q.acts = append(q.acts, loginAction{"Retry now", "Retry your last message with this account", "retry", func() tea.Cmd {
		return wait(true, "Retrying last message.")
	}})
	if event.GetRotation() {
		q.acts = append(q.acts,
			loginAction{"Rotate for this session", "Switch this session to the next rotating account", "rotate", func() tea.Cmd {
				return setAccount(&agentv1.SetAccountRequest{SessionId: id, Provider: at, OnExhausted: providerconfig.Rotate, Retry: true, Profile: on},
					"Retrying last message.")
			}},
			loginAction{"Always auto-rotate for " + title, "Automatically switch to the next account across sessions in this profile", "move on",
				func() tea.Cmd {
					menu := c.menuProfile()
					return tui.Async(func() func() tea.Cmd {
						_, err := c.desk.settings.Set(kit.Env.Ctx, &configv1.SetRequest{Profile: menu, Value: providerconfig.Rotate,
							Key: providerconfig.Key + "." + at + "." + providerconfig.OnExhausted})
						return func() tea.Cmd {
							if err != nil {
								return refuse(lang.Reason(err))
							}
							return wait(true, title+" accounts will now auto-rotate when exhausted. Retrying last message.")
						}
					})
				}})
	}
	q.acts = append(q.acts, loginAction{"Add an account", "sign in to another account at " + title, "add", func() tea.Cmd {
		return tea.Batch(c.dropLimit(), kit.Open(providerapp.Screen, profile.Join(c.menuProfile(), providerapp.LoginsOf+at)))
	}})
	shownName := name
	if len(shownName) > 8 && strings.EqualFold(shownName[:8], "account ") {
		shownName = shownName[8:]
	}
	intro := "Your account " + shownName + " at " + title + " reached its limit."
	if reason := strings.TrimSpace(event.GetReason()); reason != "" {
		intro += " " + reason
	}
	if when != "" {
		intro += " It resets at " + when + "."
	}
	q.intro = intro
	before := c.dropLimit()
	c.limit = q
	return tea.Batch(before, kit.WM.Attach(c, q))
}
