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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap context of the question of an account that ran out, which takes the keys of a list: the arrows, enter and a number
const limitContext = "agent.limit"

// One thing the question of an account that ran out offers: its words, what it does, the word on its button and the doing
type loginAction struct {
	label, does, verb string
	run               func() tea.Cmd
}

// Question asked in the window once the account its session is on reached its limit: switch to an account ready now, wait for its reset,
// retry at once, let the session or the provider take turns between accounts, or add an account
type limitSheet struct {
	chat  *chat
	intro string
	acts  []loginAction
	row   int
	// What the last choice came to when it did not go through, and the choice that runs now
	note    string
	running bool
}

func (q *limitSheet) Title() string      { return "Account limit reached" }
func (q *limitSheet) Key() string        { return q.chat.key + ":limit" }
func (q *limitSheet) Init() tea.Cmd      { return nil }
func (q *limitSheet) Contexts() []string { return []string{limitContext} }
func (q *limitSheet) ClosesItself() bool { return true }
func (q *limitSheet) Guarded() bool      { return true }
func (q *limitSheet) Sticky() bool       { return true }
func (q *limitSheet) PassesWheel() bool  { return true }

// Rows the question takes at the width, as many as the room holds
func (q *limitSheet) FitIn(w, h int) (int, int) {
	return w, min(len(q.lines(w)), h)
}

func (q *limitSheet) View(w, h int) string {
	return sheetView(q.lines(w), 0, h)
}

// No key reaches the question while a choice runs
func (q *limitSheet) Answers(string) bool {
	return !q.running
}

func (q *limitSheet) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	return q, q.update(msg)
}

// Buttons of the question: what enter does on the row under the cursor, then putting the question away
func (q *limitSheet) Hints() []wm.Hint {
	if q.running || len(q.acts) == 0 {
		return nil
	}
	return []wm.Hint{{Action: "palette.pick", Label: q.acts[q.row].verb}, {Action: "palette.close", Label: "not now"}}
}

func (q *limitSheet) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case wm.ActionMsg:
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

// Lines of the question at the width: what happened, then each choice with what it does, then the choice that runs or why the last one did
// not go through, each block a row apart from the next, its text at space.Lead and the cursor in the mark column
func (q *limitSheet) lines(w int) []string {
	look := q.chat.kit.Env.Theme
	paint := func(tint func(string, theme.Theme) string) func(string) string {
		return func(text string) string { return tint(text, look) }
	}
	lines := append(atLead("", q.intro, w, paint(render.Warm)), make([]string, space.Gap)...)
	for r, act := range q.acts {
		lines = append(lines, choiceRows(r+1, len(q.acts), act.label+" · "+act.does, r == q.row, w, look)...)
	}
	if q.running {
		lines = append(append(lines, make([]string, space.Gap)...), atLead("", "Working on it...", w, paint(render.Dim))...)
	}
	if q.note != "" {
		lines = append(append(lines, make([]string, space.Gap)...), atLead("", q.note, w, paint(render.Bad))...)
	}
	return lines
}

// Takes the question of an account that ran out away from the window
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
	// The provider by its id in the profile for the server, by the name a user knows it for the words
	name, at, title := event.GetAccount().GetName(), event.GetProvider(), cmp.Or(event.GetProviderTitle(), event.GetProvider())
	when := ""
	if event.GetResets() != nil {
		when = event.GetResets().AsTime().Local().Format("15:04")
	}
	q := &limitSheet{chat: c}
	// What a choice came to: said in the window and the question put away, or said in the question, which stays
	settle := func(done string) tea.Cmd {
		c.log.note(done)
		return c.dropLimit()
	}
	refuse := func(said string) tea.Cmd {
		q.running, q.note = false, said
		return nil
	}
	// Through the server's one function for the account a session is on, saying what it says, then what else was done
	setAccount := func(request *agentv1.SetAccountRequest, then string) tea.Cmd {
		return tui.Async(func() func() tea.Cmd {
			response, err := c.desk.agents.SetAccount(kit.Env.Ctx, request)
			return func() tea.Cmd {
				switch {
				case err != nil:
					return refuse(tui.Reason(err))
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
					return refuse(tui.Reason(err))
				case response.GetState() == "idle":
					return refuse("The provider did not say when the account resets. Retry now, or switch to another account.")
				}
				// The time the server set the retry for, where it differs from the reset the question named
				if at := response.GetRetryAt(); !now && at != nil {
					return settle("Your last message is sent again at " + at.AsTime().Local().Format("15:04") + ".")
				}
				return settle(done)
			}
		})
	}
	for _, ready := range event.GetReady() {
		account, other := ready.GetId(), cmp.Or(ready.GetName(), ready.GetId())
		q.acts = append(q.acts, loginAction{"Switch to " + other, "use this account for this session and send your last message again", "switch",
			func() tea.Cmd {
				return setAccount(&agentv1.SetAccountRequest{SessionId: id, Provider: at, Account: account, Retry: true, Profile: on},
					"Your last message is sent again.")
			}})
	}
	if when != "" {
		q.acts = append(q.acts, loginAction{"Wait until " + when, "send your last message again once the account resets", "wait", func() tea.Cmd {
			return wait(false, "Your last message is sent again at "+when+".")
		}})
	}
	q.acts = append(q.acts, loginAction{"Retry now", "send your last message again with this account", "retry", func() tea.Cmd {
		return wait(true, "Your last message is being sent again.")
	}})
	if event.GetRotation() {
		q.acts = append(q.acts,
			loginAction{"Take turns for this session", "move this session to the next of your accounts that take turns", "rotate", func() tea.Cmd {
				return setAccount(&agentv1.SetAccountRequest{SessionId: id, Provider: at, OnExhausted: providerconfig.Rotate, Retry: true, Profile: on},
					"Your last message is sent again.")
			}},
			loginAction{"Always move on at " + title, "switch to the next account automatically from now on, in every session for the profile", "move on",
				func() tea.Cmd {
					menu := c.menuProfile()
					return tui.Async(func() func() tea.Cmd {
						_, err := c.desk.settings.Set(kit.Env.Ctx, &configv1.SetRequest{Profile: menu, Value: providerconfig.Rotate,
							Key: providerconfig.Key + "." + at + "." + providerconfig.OnExhausted})
						return func() tea.Cmd {
							if err != nil {
								return refuse(tui.Reason(err))
							}
							return wait(true, title+" accounts now switch automatically when one runs out. Your last message is sent again.")
						}
					})
				}})
	}
	q.acts = append(q.acts, loginAction{"Add an account", "sign in to another account at " + title, "add", func() tea.Cmd {
		return tea.Batch(c.dropLimit(), kit.Open(providerapp.Screen, profile.Join(c.menuProfile(), providerapp.LoginsOf+at)))
	}})
	intro := "Your account " + name + " at " + title + " reached its limit."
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
