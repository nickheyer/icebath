package app

import (
	"cmp"
	"strconv"
	"strings"
	"time"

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

// limitContext is the keymap context for the account limit recovery sheet.
const limitContext = "agent.limit"

// loginAction represents an option on an account limit or recovery sheet.
type loginAction struct {
	label, does, verb string
	run               func() tea.Cmd
}

// limitSheet prompts the user to recover when the active account hits its usage limit.
type limitSheet struct {
	chat  *chat
	intro string
	acts  []loginAction
	row   int
	// Error message from the last failed action and whether an action is in progress.
	note    string
	running bool
	// Cached layout lines, line-to-action map, and cursor end line.
	drawn  limitLines
	picks  []int
	cursor int
	scroll sheetScroll
}

// limitLines caches rendered lines and layout inputs for a limitSheet.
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

// Grabs reports whether (x, y) is on the scrollbar thumb.
func (q *limitSheet) Grabs(x, y int) bool { return q.scroll.scroll.Grabs(x, y) }

// Hover updates scrollbar hover state and reports whether it changed.
func (q *limitSheet) Hover(x, y int) bool { return q.scroll.hover(x, y) }

// FitIn returns the sheet dimensions constrained to (w, h).
func (q *limitSheet) FitIn(w, h int) (int, int) {
	return w, min(len(q.lines(w)), h)
}

func (q *limitSheet) View(w, h int) string {
	lines := q.lines(w)
	return q.scroll.view(lines, q.picks, q.cursor, w, h, q.chat.kit.Env.Theme)
}

// Answers ignores key actions while an option is executing.
func (q *limitSheet) Answers(string) bool {
	return !q.running
}

func (q *limitSheet) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	return q, q.update(msg)
}

// Hints returns the action hints for the limit sheet.
func (q *limitSheet) Hints() []wm.Hint {
	if q.running || len(q.acts) == 0 {
		return nil
	}
	return keyed(q.chat.kit.Env.Keys, len(q.acts), []wm.Hint{{Action: "palette.pick", Label: q.acts[q.row].verb},
		{Action: "palette.close", Label: "not now"}})
}

// update handles navigation, number shortcuts, clicks, and dismissal.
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
		// Left-clicking a choice executes it.
		if row, ok := pickAt(q.picks, q.scroll.top(), msg.Y); ok && msg.Button == tea.MouseLeft {
			q.row = row
			return q.pick()
		}
	}
	return nil
}

// pick executes the selected action.
func (q *limitSheet) pick() tea.Cmd {
	if q.running || len(q.acts) == 0 {
		return nil
	}
	q.running, q.note = true, ""
	return q.acts[q.row].run()
}

// lines renders and caches the limit sheet rows.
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

// draw lays out the intro, action choices, progress note, and error message.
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

// dropLimit dismisses the active account-limit sheet.
func (c *chat) dropLimit() tea.Cmd {
	c.limitFor = ""
	if c.limit == nil {
		return nil
	}
	sheet := c.limit
	c.limit = nil
	return c.kit.WM.DismissCard(sheet)
}

// exhausted attaches a recovery sheet when the session's account hits its limit.
func (c *chat) exhausted(event *agentv1.AccountExhausted) tea.Cmd {
	if c.readOnly() {
		return nil
	}
	kit, now := c.kit, time.Now()
	id, on := cmp.Or(event.GetSessionId(), c.id), c.on()
	// Use provider ID for RPCs and display title for user-facing text.
	name, at, title := safeLine(event.GetAccount().GetName()), event.GetProvider(), safeLine(cmp.Or(event.GetProviderTitle(), event.GetProvider()))
	reset, hasReset := knownTime(event.GetResets())
	when := ""
	if hasReset {
		when = clockAt(reset, now)
	}
	future := hasReset && reset.After(now)
	q := &limitSheet{chat: c}
	// settle logs the result and closes the sheet. refuse displays an error while keeping it open.
	settle := func(done string) tea.Cmd {
		c.log.note(done)
		return c.dropLimit()
	}
	refuse := func(said string) tea.Cmd {
		q.running, q.note = false, said
		return nil
	}
	// setAccount updates the session account via SetAccount and displays the result.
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
				case response.GetState() == "retried":
					return settle("Retrying last message.")
				case response.GetState() == "idle":
					return refuse("The provider did not report a reset time. Retry now or switch to another account.")
				}
				// Report the server's scheduled retry time, which may differ from the nominal reset time.
				if retryAt, ok := knownTime(response.GetRetryAt()); !now && ok {
					return settle("Retrying last message at " + clockAt(retryAt, time.Now()) + ".")
				}
				return settle(done)
			}
		})
	}
	for _, ready := range event.GetReady() {
		account, other := ready.GetId(), safeLine(cmp.Or(ready.GetName(), ready.GetId()))
		q.acts = append(q.acts, loginAction{"Switch to " + other, "Use this account for this session and retry your last message", "switch",
			func() tea.Cmd {
				return setAccount(&agentv1.SetAccountRequest{SessionId: id, Provider: at, Account: account, Retry: true, Profile: on},
					"Retrying last message.")
			}})
	}
	if future {
		q.acts = append(q.acts, loginAction{"Wait until " + when, "Retry your last message once the account resets", "wait", func() tea.Cmd {
			if !time.Now().Before(reset) {
				return wait(true, "Retrying last message.")
			}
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
	q.acts = append(q.acts, loginAction{"Add an account", "Sign in to another account at " + title, "add", func() tea.Cmd {
		return tea.Batch(c.dropLimit(), kit.Open(providerapp.Screen, profile.Join(c.menuProfile(), providerapp.LoginsOf+at)))
	}})
	shownName := name
	if len(shownName) > 8 && strings.EqualFold(shownName[:8], "account ") {
		shownName = shownName[8:]
	}
	intro := "Your account " + shownName + " at " + title + " reached its limit."
	if reason := safeLine(event.GetReason()); reason != "" {
		intro += " " + reason
	}
	if future {
		intro += " It resets at " + when + "."
	} else if hasReset {
		intro += " The limit reset at " + when + "."
	}
	q.intro = intro
	before := c.dropLimit()
	c.limitFor = at
	c.limit = q
	return tea.Batch(before, kit.WM.Attach(c, q))
}
