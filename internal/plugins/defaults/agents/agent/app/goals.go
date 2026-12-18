package app

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentslash "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/slash"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// goalScreen is the screen ID for the Goals list.
const goalScreen = "goals"

// goalWord returns a short status label for goal.
func goalWord(goal *agentv1.Goal) string {
	switch {
	case goal.GetStatus() == agentconfig.GoalActive && goal.GetWaiting() != "":
		return "Waiting"
	case goal.GetStatus() == agentconfig.GoalActive:
		return "Active"
	case goal.GetStatus() == agentconfig.GoalPaused:
		return "Paused"
	case goal.GetStatus() == agentconfig.GoalCleared:
		return "Cleared"
	}
	return "Reached"
}

// goalHeld reports whether goal is active or paused.
func goalHeld(goal *agentv1.Goal) bool {
	return goal.GetStatus() == agentconfig.GoalActive || goal.GetStatus() == agentconfig.GoalPaused
}

// goalJudged formats the last judge verdict and sanitized reason, or "" if unjudged.
func goalJudged(goal *agentv1.Goal) string {
	found := map[string]string{"done": "done", "continue": "not done yet", "blocked": "blocked", "wait": "waiting on something"}[goal.GetLastVerdict()]
	switch reason := safeLine(goal.GetLastReason()); {
	case found != "" && reason != "":
		return "The judge found it " + found + ": " + strs.Sentence(reason)
	case found != "":
		return "The judge found it " + found + "."
	case reason != "":
		return "Last judge note: " + strs.Sentence(reason)
	}
	return ""
}

// goalTimes formats creation and update timestamps for goal details.
func goalTimes(goal *agentv1.Goal) string {
	var parts []string
	if at := goal.GetCreated(); at != nil && at.GetSeconds() > 0 {
		parts = append(parts, "Set "+at.AsTime().Local().Format("Jan 2 15:04"))
	}
	if at := goal.GetUpdated(); at != nil && at.GetSeconds() > 0 {
		parts = append(parts, "last changed "+at.AsTime().Local().Format("Jan 2 15:04"))
	}
	return strs.Capital(strings.Join(parts, " · "))
}

// goalCounts summarizes turn usage, subgoals, and quality gates.
func goalCounts(goal *agentv1.Goal) string {
	parts := []string{fmt.Sprintf("%d of %d turns", goal.GetTurnsUsed(), goal.GetMaxTurns())}
	if n := len(goal.GetSubgoals()); n > 0 {
		parts = append(parts, strs.Count(n, "subgoal"))
	}
	if n := len(goal.GetGates()); n > 0 {
		parts = append(parts, strs.Count(n, "gate"))
	}
	return strings.Join(parts, " · ")
}

// goalLine caches the rendered goal header row above the composer.
type goalLine struct {
	goal  *agentv1.Goal
	width int
	look  theme.ID
	rows  []string
}

// goalRow renders the goal summary row above the composer, caching by goal, width, and theme.
func (c *chat) goalRow(w int) []string {
	goal := c.log.state.GetGoal()
	if goal == nil {
		c.goalRows = nil
		return nil
	}
	t := c.kit.Env.Theme
	if kept := c.goalRows; kept != nil && kept.goal == goal && kept.width == w && kept.look == t.ID() {
		return kept.rows
	}
	// Sanitize stored goal text and status reasons.
	line := goalWord(goal) + " goal · " + goalCounts(goal)
	switch {
	case goal.GetWaiting() != "":
		line += " · waits on " + safeLine(goal.GetWaiting())
	case goal.GetStatus() == agentconfig.GoalPaused && goal.GetPausedReason() != "":
		line += " · " + safeLine(goal.GetPausedReason())
	}
	rows := atLead(render.Cool(t.Glyphs.Bullet, t), render.Cool(line+" · ", t)+safeLine(goal.GetText()), w, nil)
	c.goalRows = &goalLine{goal: goal, width: w, look: t.ID(), rows: rows}
	return rows
}

// goalList returns the Goals screen definition.
func (d *desk) goalList() tui.Screen {
	return tui.Screen{
		ID:    goalScreen,
		Group: tui.GroupSessions,
		Order: 30,
		Title: "Goals",
		Short: "See the goals your sessions work toward",
		Slash: []string{"goals"},
		Usage: "[@profile]",
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, _ := pageArgument(argument)
			if name == "" {
				if from, ok := kit.Focused().(*chat); ok {
					name = from.menuProfile()
				}
			}
			return (&goalBoard{desk: d.at(kit), profile: name}).open()
		},
	}
}

type goalBoard struct {
	desk    *desk
	profile string
	hub     *cards.Hub
	list    *cards.List
	goals   []*agentv1.Goal
	// Session owners and sources keyed by session ID.
	owners  map[string]*sessionsv1.Owner
	sources map[string]string
	all     bool
	loaded  bool
	failed  error
	// Version counter for row changes and async request counter to drop stale responses.
	moved uint64
	asked int
	// True while a manual refresh status message is active.
	noted bool
}

func (b *goalBoard) open() tea.Cmd {
	kit := b.desk.kit
	b.list = pageList(kit, pageSpec{
		title: "Goals",
		key:   goalScreen,
		intro: func() []string {
			return []string{"Set a goal with /goal. A judge checks progress after each reply, and the agent continues until the goal is complete."}
		},
		rows: func() []pageRow {
			var rows []pageRow
			for _, goal := range b.goals {
				rows = append(rows, b.row(goal))
			}
			if b.loaded {
				shown, about := "Hidden", "Include completed and cleared goals."
				if b.all {
					shown, about = "Shown", "Show active goals only."
				}
				rows = append(rows, pageRow{group: "Options", cells: []string{"Past goals", "", shown}, detail: []string{about}, words: about,
					hints: []wm.Hint{{Action: "hub.use", Label: "switch"}},
					use: func(*cards.List) tea.Cmd {
						b.all = !b.all
						b.moved++
						return b.reread()
					}})
			}
			return rows
		},
		empty:   func() string { return tui.Waiting(b.loaded, b.failed, "No goals yet.") },
		refresh: b.reread,
		made:    func() uint64 { return b.moved + b.desk.registry.version },
	})
	b.hub = kit.Hub(goalScreen, b.list)
	// Refresh owner labels as live sessions change.
	unwatch := b.desk.registry.watch(func() tea.Cmd { return kit.WM.Touch(b.hub) })
	b.hub.OnClose(func() tea.Cmd {
		unwatch()
		return nil
	})
	return tea.Batch(kit.WM.ShowOverlay(b.hub), b.load())
}

// reread triggers a manual reload of the goals list.
func (b *goalBoard) reread() tea.Cmd {
	b.hub.Busy("Refreshing goals...")
	b.noted = true
	return b.load()
}

// runBy returns the owner notice if goal's session is read-only to this terminal, and reports whether it already advises cloning.
func (b *goalBoard) runBy(goal *agentv1.Goal) (string, bool) {
	id := goal.GetSessionId()
	return b.desk.sessionRunBy(id, b.sources[id], b.owners[id])
}

func (b *goalBoard) load() tea.Cmd {
	kit := b.desk.kit
	profile, all := b.profile, b.all
	b.asked++
	asked := b.asked
	return tui.Async(func() func() tea.Cmd {
		response, err := b.desk.agents.Goals(kit.Env.Ctx, &agentv1.GoalsRequest{Profile: profile, All: all})
		// Fetch session owners and sources; omit if the session store query fails.
		owners := map[string]*sessionsv1.Owner{}
		sources := map[string]string{}
		var ids []string
		for _, goal := range response.GetGoals() {
			ids = append(ids, goal.GetSessionId())
		}
		if len(ids) > 0 {
			listed, failed := b.desk.sessions.List(kit.Env.Ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Ids: ids, Profile: profile,
				IncludeArchived: true, IncludeHidden: true, IncludeChildren: true, IncludeEmpty: true, IncludeOwned: true, IncludePinned: true}})
			if failed == nil {
				for _, session := range listed.GetSessions() {
					owners[session.GetId()] = session.GetOwner()
					sources[session.GetId()] = session.GetSource()
				}
			}
		}
		return func() tea.Cmd {
			// Drop stale responses superseded by newer requests.
			if asked != b.asked {
				return nil
			}
			if b.noted {
				b.noted = false
				if b.hub.Waiting() {
					b.hub.Quiet()
				}
			}
			b.moved++
			// Preserve existing rows on refresh failure and display the error in a toast.
			if err != nil && b.goals != nil {
				b.list.Refresh()
				return b.hub.Fail(lang.Reason(err))
			}
			b.loaded, b.failed = err == nil, err
			if err != nil {
				b.list.Refresh()
				return b.hub.Fail(lang.Reason(err))
			}
			b.goals, b.owners, b.sources = response.GetGoals(), owners, sources
			b.list.Refresh()
			return nil
		}
	})
}

// session returns the display name for goal's session.
func (b *goalBoard) session(goal *agentv1.Goal) string {
	return b.desk.nameFor(goal.GetSessionId(), goal.GetSessionTitle(), "")
}

func (b *goalBoard) row(goal *agentv1.Goal) pageRow {
	group := "Worked on"
	switch goal.GetStatus() {
	case agentconfig.GoalDone:
		group = "Reached"
	case agentconfig.GoalCleared:
		group = "Cleared"
	}
	session := b.session(goal)
	detail := []string{safeLine(goal.GetText()), session + " · " + goalCounts(goal) + "."}
	for _, line := range []string{goalJudged(goal), goalTimes(goal)} {
		if line != "" {
			detail = append(detail, line)
		}
	}
	if said, advised := b.runBy(goal); said != "" {
		note := said
		if !advised {
			note += " You can view it or clone it."
		}
		detail = append(detail, render.Warm(note, b.desk.kit.Env.Theme))
		id := goal.GetSessionId()
		session += ", " + b.desk.sessionRunner(id, b.sources[id], b.owners[id])
	}
	return pageRow{group: group, cells: []string{safeLine(goal.GetText()), goalWord(goal), session}, detail: detail,
		words: goal.GetText() + " " + goal.GetSessionTitle(), hints: []wm.Hint{{Action: "hub.use", Label: "open"}},
		use: func(*cards.List) tea.Cmd { return b.hub.Push(b.page(goal)) }}
}

// goalChange holds the response message, updated goal, and whether to pop the detail subpage on completion.
type goalChange struct {
	said string
	goal *agentv1.Goal
	pop  bool
}

// page builds the detail and action subpage for a single goal.
func (b *goalBoard) page(goal *agentv1.Goal) *cards.List {
	kit := b.desk.kit
	// Query using the board's profile.
	ctx, id, on := kit.Env.Ctx, goal.GetSessionId(), b.profile
	var list *cards.List
	// Increments when the goal is mutated.
	var moved uint64
	// Executes a goal mutation off the UI thread and refreshes the page.
	change := func(call func() (goalChange, error)) tea.Cmd {
		b.hub.Busy("Saving...")
		return tui.Call(b.hub, call, func(changed goalChange) tea.Cmd {
			if changed.goal != nil {
				goal = changed.goal
				moved++
			}
			list.Refresh()
			var pop tea.Cmd
			if changed.pop {
				pop = b.hub.Pop()
			}
			return tea.Batch(pop, b.hub.Done(changed.said), b.load())
		})
	}
	agents := b.desk.agents
	ask := func(title, label, value, help string, done func(text string) func() (goalChange, error)) tea.Cmd {
		field := cards.Field{Label: label, Value: value, Select: value != "", Help: help}
		return kit.Ask(b.hub, title, field, "Save", func(text string) tea.Cmd { return change(done(text)) })
	}
	list = pageList(kit, pageSpec{
		title: safeLine(goal.GetText()),
		key:   goalScreen + ":" + id,
		intro: func() []string { return []string{safe(goal.GetText())} },
		made:  func() uint64 { return moved + b.desk.registry.version },
		rows: func() []pageRow {
			// Goals in read-only sessions cannot be modified.
			said, _ := b.runBy(goal)
			fixed := said != ""
			held := goalHeld(goal) && !fixed
			state := []string{goalState(goal)}
			for _, line := range []string{goalJudged(goal), goalTimes(goal)} {
				if line != "" {
					state = append(state, line)
				}
			}
			rows := []pageRow{{group: "State", cells: []string{"State", goalWord(goal), goalCounts(goal)}, detail: state}}
			// Sanitize user- and model-provided contract terms, subgoals, and gate commands.
			for _, term := range goal.GetContract() {
				rows = append(rows, pageRow{group: "Completion contract", cells: []string{safeLine(term.GetTitle()), safeLine(term.GetText()), ""},
					detail: []string{safe(term.GetText())}, words: term.GetText()})
			}
			for i, text := range goal.GetSubgoals() {
				row := pageRow{group: "Subgoals", cells: []string{fmt.Sprintf("Subgoal %d", i+1), safeLine(text), ""}, detail: []string{safe(text)},
					words: text}
				if held {
					row.hints = []wm.Hint{{Action: "hub.remove", Label: "remove"}}
					row.remove = func(l *cards.List) tea.Cmd {
						l.Confirm(cards.Question{Text: "Remove this subgoal?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
							return change(func() (goalChange, error) {
								response, err := agents.RemoveSubgoal(ctx, &agentv1.RemoveSubgoalRequest{SessionId: id, Index: int32(i + 1), Profile: on})
								return goalChange{said: response.GetSaid(), goal: response.GetGoal()}, err
							})
						})
						return nil
					}
				}
				rows = append(rows, row)
			}
			for i, gate := range goal.GetGates() {
				state := "Not run yet"
				switch {
				case gate.ExitCode != nil && gate.GetExitCode() == 0:
					state = "Passing"
				case gate.ExitCode != nil:
					state = fmt.Sprintf("Failing, try %d of %d", gate.GetAttempts(), gate.GetMaxRetries())
				}
				row := pageRow{group: "Quality gates", cells: []string{fmt.Sprintf("Gate %d", i+1), safeLine(gate.GetCommand()), state},
					detail: []string{"This command must pass before the goal counts as done: " + safe(gate.GetCommand())}, words: gate.GetCommand()}
				if held {
					row.hints = []wm.Hint{{Action: "hub.remove", Label: "remove"}}
					row.remove = func(l *cards.List) tea.Cmd {
						l.Confirm(cards.Question{Text: "Remove this gate?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
							return change(func() (goalChange, error) {
								response, err := agents.RemoveGate(ctx, &agentv1.RemoveGateRequest{SessionId: id, Index: int32(i + 1), Profile: on})
								return goalChange{said: response.GetSaid(), goal: response.GetGoal()}, err
							})
						})
						return nil
					}
				}
				rows = append(rows, row)
			}
			session := openRow(kit, "Session", "", "Open the session that works toward this goal.", func() tea.Cmd {
				return tea.Batch(b.hub.Leave(), b.desk.openSession(on, id))
			})
			action := func(label, verb, about string, use func(*cards.List) tea.Cmd) pageRow {
				return pageRow{group: "Actions", cells: []string{label, "", ""}, detail: []string{about}, words: about,
					hints: []wm.Hint{{Action: "hub.use", Label: verb}}, use: use}
			}
			if fixed {
				session.detail, session.hints = []string{"View the session that works toward this goal."}, []wm.Hint{{Action: "hub.use", Label: "view"}}
				return append(rows, session, action("Clone", "clone", "Clone the session and its goal into a new session in this terminal.",
					func(*cards.List) tea.Cmd { return tea.Batch(b.hub.Leave(), b.desk.cloneSession(on, id)) }))
			}
			rows = append(rows, session)
			switch goal.GetStatus() {
			case agentconfig.GoalActive:
				rows = append(rows, action("Pause", "pause", "Stop working toward the goal until you resume it.", func(*cards.List) tea.Cmd {
					return change(func() (goalChange, error) {
						response, err := agents.PauseGoal(ctx, &agentv1.PauseGoalRequest{SessionId: id, Profile: on})
						return goalChange{said: response.GetSaid(), goal: response.GetGoal()}, err
					})
				}))
				if goal.GetWaiting() != "" {
					rows = append(rows, action("Continue", "continue", "Continue toward the goal now without waiting on "+safeLine(goal.GetWaiting())+".",
						func(*cards.List) tea.Cmd {
							return change(func() (goalChange, error) {
								response, err := agents.UnwaitGoal(ctx, &agentv1.UnwaitGoalRequest{SessionId: id, Profile: on})
								return goalChange{said: response.GetSaid(), goal: response.GetGoal()}, err
							})
						}))
				}
			case agentconfig.GoalPaused:
				rows = append(rows, action("Resume", "resume", "Resume the goal with a fresh turn budget.", func(*cards.List) tea.Cmd {
					return change(func() (goalChange, error) {
						response, err := agents.ResumeGoal(ctx, &agentv1.ResumeGoalRequest{SessionId: id, Profile: on})
						return goalChange{said: response.GetSaid(), goal: response.GetGoal()}, err
					})
				}))
			}
			if !held {
				return rows
			}
			rows = append(rows,
				action("Change", "change", "Reset the goal and turn count while keeping its contract, subgoals, and quality gates.",
					func(*cards.List) tea.Cmd {
						return ask("Goal", "Goal", safe(goal.GetText()), "Completion contract, subgoals, and quality gates remain unchanged.",
							func(text string) func() (goalChange, error) {
								return func() (goalChange, error) {
									response, err := agents.SetGoal(ctx, &agentv1.SetGoalRequest{SessionId: id, Text: text, Profile: on, Keep: true})
									return goalChange{said: response.GetSaid(), goal: response.GetGoal()}, err
								}
							})
					}),
				action("Draft", "draft", "Generate a completion contract and reset the turn count.",
					func(*cards.List) tea.Cmd {
						return change(func() (goalChange, error) {
							response, err := agents.SetGoal(ctx, &agentv1.SetGoalRequest{SessionId: id, Text: goal.GetText(), Draft: true, Profile: on,
								Keep: true})
							return goalChange{said: response.GetSaid(), goal: response.GetGoal()}, err
						})
					}),
				action("Subgoal", "add", "Add a criterion the goal must also meet.", func(*cards.List) tea.Cmd {
					return ask("Subgoal", "Criterion", "", "", func(text string) func() (goalChange, error) {
						return func() (goalChange, error) {
							response, err := agents.AddSubgoal(ctx, &agentv1.AddSubgoalRequest{SessionId: id, Text: text, Profile: on})
							return goalChange{said: response.GetSaid(), goal: response.GetGoal()}, err
						}
					})
				}),
				action("Gate", "add", "Add a command that must pass before the goal counts as done.", func(*cards.List) tea.Cmd {
					return ask("Gate", "Command", "", "Runs in the session's command environment. Start with --freeze <path> to fix the check it runs.",
						func(text string) func() (goalChange, error) {
							return func() (goalChange, error) {
								// Leading --freeze <path> flags fix those files as they are now, as /goal gate add takes them.
								command, freeze, err := agentslash.FrozenPaths(text)
								if err != nil {
									return goalChange{}, err
								}
								response, err := agents.AddGate(ctx, &agentv1.AddGateRequest{SessionId: id, Command: command, Profile: on,
									Freeze: freeze})
								return goalChange{said: response.GetSaid(), goal: response.GetGoal()}, err
							}
						})
				}))
			if len(goal.GetSubgoals()) > 1 {
				rows = append(rows, action("Subgoals", "clear", "Remove all subgoals.", func(l *cards.List) tea.Cmd {
					l.Confirm(cards.Question{Text: "Remove every subgoal?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
						return change(func() (goalChange, error) {
							response, err := agents.ClearSubgoals(ctx, &agentv1.ClearSubgoalsRequest{SessionId: id, Profile: on})
							return goalChange{said: response.GetSaid(), goal: response.GetGoal()}, err
						})
					})
					return nil
				}))
			}
			if len(goal.GetGates()) > 1 {
				rows = append(rows, action("Gates", "clear", "Remove all quality gates.", func(l *cards.List) tea.Cmd {
					l.Confirm(cards.Question{Text: "Remove every gate?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
						return change(func() (goalChange, error) {
							response, err := agents.ClearGates(ctx, &agentv1.ClearGatesRequest{SessionId: id, Profile: on})
							return goalChange{said: response.GetSaid(), goal: response.GetGoal()}, err
						})
					})
					return nil
				}))
			}
			return append(rows, action("Clear", "clear", "Stop pursuing this goal permanently.", func(l *cards.List) tea.Cmd {
				l.Confirm(cards.Question{Text: "Clear the goal? The agent stops working toward it.", Verb: "Clear", Deletes: true}, func() tea.Cmd {
					return change(func() (goalChange, error) {
						response, err := agents.ClearGoal(ctx, &agentv1.ClearGoalRequest{SessionId: id, Profile: on})
						return goalChange{said: response.GetSaid(), pop: true}, err
					})
				})
				return nil
			}))
		},
	})
	return list
}

// goalState returns a human-readable summary of goal's current state.
func goalState(goal *agentv1.Goal) string {
	switch {
	case goal.GetWaiting() != "":
		return "Waiting on " + safeLine(goal.GetWaiting()) + "."
	case goal.GetStatus() == agentconfig.GoalPaused && goal.GetPausedReason() != "":
		return "The goal is paused because " + strs.Sentence(safeLine(goal.GetPausedReason()))
	case goal.GetStatus() == agentconfig.GoalPaused:
		return "The goal is paused."
	case goal.GetStatus() == agentconfig.GoalDone:
		return "The goal was reached."
	case goal.GetStatus() == agentconfig.GoalCleared:
		return "The goal was cleared, so the agent no longer works toward it."
	}
	return "The agent works toward the goal after each reply."
}
