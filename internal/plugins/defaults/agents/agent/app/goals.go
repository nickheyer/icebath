package app

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the standing goals of the profile's sessions
const goalScreen = "goals"

// The goal's state in a word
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

// Whether the goal is still worked on, active or paused, rather than reached or cleared
func goalHeld(goal *agentv1.Goal) bool {
	return goal.GetStatus() == agentconfig.GoalActive || goal.GetStatus() == agentconfig.GoalPaused
}

// What the judge found the last time it checked the goal, with why, empty before its first check
func goalJudged(goal *agentv1.Goal) string {
	found := map[string]string{"done": "done", "continue": "not done yet", "blocked": "blocked", "wait": "waiting on something"}[goal.GetLastVerdict()]
	switch reason := goal.GetLastReason(); {
	case found != "" && reason != "":
		return "The judge found it " + found + ": " + strs.Sentence(reason)
	case found != "":
		return "The judge found it " + found + "."
	case reason != "":
		return "The judge said last: " + strs.Sentence(reason)
	}
	return ""
}

// When the goal was set and when it last changed, as a line of its detail; empty when neither is known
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

// What a goal carries, in words: turns, subgoals, gates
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

// The goal line of a window as last drawn: the goal it shows, as the session's state last held it, with the width and the look it was drawn
// at
type goalLine struct {
	goal  *agentv1.Goal
	width int
	look  theme.ID
	rows  []string
}

// The row above the prompt that shows the session's goal, none while it has no goal set. The dock asks for it on every frame, so it is
// drawn again only once the state names another goal, the width or the look changed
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
	line := goalWord(goal) + " goal · " + goalCounts(goal)
	switch {
	case goal.GetWaiting() != "":
		line += " · waits on " + goal.GetWaiting()
	case goal.GetStatus() == agentconfig.GoalPaused && goal.GetPausedReason() != "":
		line += " · " + goal.GetPausedReason()
	}
	rows := []string{"  " + render.Truncate(render.Cool(t.Glyphs.Bullet+" "+line+" · ", t)+strs.Line(goal.GetText()), max(w-2, 8), t)}
	c.goalRows = &goalLine{goal: goal, width: w, look: t.ID(), rows: rows}
	return rows
}

// The Goals screen: every standing goal of the profile's sessions, each opening a page to see it whole, change it, pause, resume or clear
// it, change its subgoals and gates, and open its session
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
	// Process that runs the session of each goal, as the session store names it, read with the goals
	owners map[string]*sessionsv1.Owner
	all    bool
	loaded bool
	failed error
	// Count that moves with every change of what the rows show, and of the reads asked for, an answer to an older read dropped
	moved uint64
	asked int
	// The note under the list says the goals are being read again, until the read asked for last is in
	noted bool
}

func (b *goalBoard) open() tea.Cmd {
	kit := b.desk.kit
	b.list = pageList(kit, pageSpec{
		title: "Goals",
		key:   goalScreen,
		intro: func() []string {
			return []string{"Goals set with /goal. After each reply a judge model checks whether the goal is done, and the agent goes on until it is."}
		},
		rows: func() []pageRow {
			var rows []pageRow
			for _, goal := range b.goals {
				rows = append(rows, b.row(goal))
			}
			if b.loaded {
				shown, about := "Hidden", "List the goals that were reached or cleared too."
				if b.all {
					shown, about = "Shown", "List only the goals still worked on."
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
		empty: func() string {
			return tui.Waiting(b.loaded, b.failed, "No goals yet. Type /goal followed by what the agent should achieve in a session.")
		},
		refresh: b.reread,
		made:    func() uint64 { return b.moved + b.desk.registry.version },
	})
	b.hub = kit.Hub(goalScreen, b.list)
	// Who runs each session follows what the server runs while the screen shows
	unwatch := b.desk.registry.watch(func() tea.Cmd { return kit.WM.Touch(b.hub) })
	b.hub.OnClose(func() tea.Cmd {
		unwatch()
		return nil
	})
	return tea.Batch(kit.WM.ShowOverlay(b.hub), b.load())
}

// Reads the goals again at the person's asking, the note under the list saying so until they are in
func (b *goalBoard) reread() tea.Cmd {
	b.hub.Busy("Reading the goals...")
	b.noted = true
	return b.load()
}

// Who runs the goal's session when this terminal may not write it, empty when it may
func (b *goalBoard) runBy(goal *agentv1.Goal) string {
	return b.desk.runByOf(goal.GetSessionId(), b.owners[goal.GetSessionId()])
}

func (b *goalBoard) load() tea.Cmd {
	kit := b.desk.kit
	profile, all := b.profile, b.all
	b.asked++
	asked := b.asked
	return tui.Async(func() func() tea.Cmd {
		response, err := b.desk.agents.Goals(kit.Env.Ctx, &agentv1.GoalsRequest{Profile: profile, All: all})
		// The processes that run the sessions of the goals, which a store that can't be read leaves unsaid
		owners := map[string]*sessionsv1.Owner{}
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
				}
			}
		}
		return func() tea.Cmd {
			// A read asked for since, such as with past goals switched, answers in its place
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
			// Goals already listed stay listed when they could not be read again, the note under the list saying why
			if err != nil && b.goals != nil {
				b.list.Refresh()
				return b.hub.Fail("The goals could not be read again. " + tui.Reason(err))
			}
			b.loaded, b.failed = err == nil, err
			if err == nil {
				b.goals, b.owners = response.GetGoals(), owners
			}
			b.list.Refresh()
			return nil
		}
	})
}

// Name a goal's session is known by
func goalSession(goal *agentv1.Goal) string {
	if goal.GetSessionTitle() != "" {
		return goal.GetSessionTitle()
	}
	return "Session " + goal.GetSessionId()[:min(8, len(goal.GetSessionId()))]
}

func (b *goalBoard) row(goal *agentv1.Goal) pageRow {
	group := "Worked on"
	switch goal.GetStatus() {
	case agentconfig.GoalDone:
		group = "Reached"
	case agentconfig.GoalCleared:
		group = "Cleared"
	}
	detail := []string{strs.Line(goal.GetText()), goalSession(goal) + " · " + goalCounts(goal) + "."}
	for _, line := range []string{goalJudged(goal), goalTimes(goal)} {
		if line != "" {
			detail = append(detail, line)
		}
	}
	session := goalSession(goal)
	if said := b.runBy(goal); said != "" {
		detail = append(detail, render.Warm(said+" You can view it or clone it.", b.desk.kit.Env.Theme))
		session += ", " + b.desk.runnerOf(goal.GetSessionId(), b.owners[goal.GetSessionId()])
	}
	return pageRow{group: group, cells: []string{strs.Line(goal.GetText()), goalWord(goal), session}, detail: detail,
		words: goal.GetText() + " " + goal.GetSessionTitle(), hints: []wm.Hint{{Action: "hub.use", Label: "open"}},
		use: func(*cards.List) tea.Cmd { return b.hub.Push(b.page(goal)) }}
}

// What a change of a goal answers: what the person is told, and the goal as it stands after, nil once it has none
type goalChange struct {
	said string
	goal *agentv1.Goal
}

// Page of one goal: what it is and how it stands, its contract, subgoals and gates, and what can be done with it
func (b *goalBoard) page(goal *agentv1.Goal) *cards.List {
	kit := b.desk.kit
	// The goal's session runs on the profile the board lists the goals of
	ctx, id, on := kit.Env.Ctx, goal.GetSessionId(), b.profile
	var list *cards.List
	// Count that moves as the goal the page shows changes
	var moved uint64
	// Runs a change of the goal off the app's loop, the page showing the goal as it stands after
	change := func(call func() (goalChange, error)) tea.Cmd {
		b.hub.Busy("Saving...")
		return tui.Call(b.hub, call, func(changed goalChange) tea.Cmd {
			if changed.goal != nil {
				goal = changed.goal
				moved++
			}
			list.Refresh()
			return tea.Batch(b.hub.Done(changed.said), b.load())
		})
	}
	agents := b.desk.agents
	ask := func(title, label, value, help string, done func(text string) func() (goalChange, error)) tea.Cmd {
		field := cards.Field{Label: label, Value: value, Select: value != "", Help: help}
		return kit.Ask(b.hub, title, field, "Save", func(text string) tea.Cmd { return change(done(text)) })
	}
	list = pageList(kit, pageSpec{
		title: strs.Line(goal.GetText()),
		key:   goalScreen + ":" + id,
		intro: func() []string {
			if said := b.runBy(goal); said != "" {
				return []string{goal.GetText(), render.Warm(said+" Its goal can be read here, and changed in a clone of the session.", kit.Env.Theme)}
			}
			return []string{goal.GetText()}
		},
		made: func() uint64 { return moved + b.desk.registry.version },
		rows: func() []pageRow {
			// A goal of a session this terminal may not write is read, and its session viewed or cloned, never changed
			fixed := b.runBy(goal) != ""
			held := goalHeld(goal) && !fixed
			state := []string{goalState(goal)}
			for _, line := range []string{goalJudged(goal), goalTimes(goal)} {
				if line != "" {
					state = append(state, line)
				}
			}
			rows := []pageRow{{group: "State", cells: []string{"State", goalWord(goal), goalCounts(goal)}, detail: state}}
			for _, term := range goal.GetContract() {
				rows = append(rows, pageRow{group: "Completion contract", cells: []string{term.GetTitle(), strs.Line(term.GetText()), ""},
					detail: []string{term.GetText()}, words: term.GetText()})
			}
			for i, text := range goal.GetSubgoals() {
				row := pageRow{group: "Subgoals", cells: []string{fmt.Sprintf("Subgoal %d", i+1), strs.Line(text), ""}, detail: []string{text}, words: text}
				if held {
					row.hints = []wm.Hint{{Action: "hub.remove", Label: "remove"}}
					row.remove = func(l *cards.List) tea.Cmd {
						l.Confirm(cards.Question{Text: "Remove this subgoal?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
							return change(func() (goalChange, error) {
								response, err := agents.RemoveSubgoal(ctx, &agentv1.RemoveSubgoalRequest{SessionId: id, Index: int32(i + 1), Profile: on})
								return goalChange{response.GetSaid(), response.GetGoal()}, err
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
				row := pageRow{group: "Quality gates", cells: []string{fmt.Sprintf("Gate %d", i+1), gate.GetCommand(), state},
					detail: []string{"This command must pass before the goal counts as done: " + gate.GetCommand()}, words: gate.GetCommand()}
				if held {
					row.hints = []wm.Hint{{Action: "hub.remove", Label: "remove"}}
					row.remove = func(l *cards.List) tea.Cmd {
						l.Confirm(cards.Question{Text: "Remove this gate?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
							return change(func() (goalChange, error) {
								response, err := agents.RemoveGate(ctx, &agentv1.RemoveGateRequest{SessionId: id, Index: int32(i + 1), Profile: on})
								return goalChange{response.GetSaid(), response.GetGoal()}, err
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
				return append(rows, session, action("Clone", "clone", "Clone the session into a new session of this terminal, its goal with it.",
					func(*cards.List) tea.Cmd { return tea.Batch(b.hub.Leave(), b.desk.cloneSession(on, id)) }))
			}
			rows = append(rows, session)
			switch goal.GetStatus() {
			case agentconfig.GoalActive:
				rows = append(rows, action("Pause", "pause", "Stop working toward the goal for now.", func(*cards.List) tea.Cmd {
					return change(func() (goalChange, error) {
						response, err := agents.PauseGoal(ctx, &agentv1.PauseGoalRequest{SessionId: id, Profile: on})
						return goalChange{response.GetSaid(), response.GetGoal()}, err
					})
				}))
				if goal.GetWaiting() != "" {
					rows = append(rows, action("Continue", "continue", "Go on toward the goal now, without waiting on "+goal.GetWaiting()+".",
						func(*cards.List) tea.Cmd {
							return change(func() (goalChange, error) {
								response, err := agents.UnwaitGoal(ctx, &agentv1.UnwaitGoalRequest{SessionId: id, Profile: on})
								return goalChange{response.GetSaid(), response.GetGoal()}, err
							})
						}))
				}
			case agentconfig.GoalPaused:
				rows = append(rows, action("Resume", "resume", "Go on toward the goal, with all its turns again.", func(*cards.List) tea.Cmd {
					return change(func() (goalChange, error) {
						response, err := agents.ResumeGoal(ctx, &agentv1.ResumeGoalRequest{SessionId: id, Profile: on})
						return goalChange{response.GetSaid(), response.GetGoal()}, err
					})
				}))
			}
			if !held {
				return rows
			}
			rows = append(rows,
				action("Change", "change", "Set the goal anew, its turns counted again from the start, its contract, subgoals and gates kept.",
					func(*cards.List) tea.Cmd {
						return ask("Goal", "Goal", goal.GetText(), "Its completion contract, subgoals and quality gates stay as they are.",
							func(text string) func() (goalChange, error) {
								return func() (goalChange, error) {
									response, err := agents.SetGoal(ctx, &agentv1.SetGoalRequest{SessionId: id, Text: text, Profile: on, Keep: true})
									return goalChange{response.GetSaid(), response.GetGoal()}, err
								}
							})
					}),
				action("Draft", "draft", "Have the model for Goal checks write the goal's completion contract, its turns counted again from the start.",
					func(*cards.List) tea.Cmd {
						return change(func() (goalChange, error) {
							response, err := agents.SetGoal(ctx, &agentv1.SetGoalRequest{SessionId: id, Text: goal.GetText(), Draft: true, Profile: on,
								Keep: true})
							return goalChange{response.GetSaid(), response.GetGoal()}, err
						})
					}),
				action("Subgoal", "add", "Add a criterion the goal must also meet.", func(*cards.List) tea.Cmd {
					return ask("Subgoal", "Criterion", "", "", func(text string) func() (goalChange, error) {
						return func() (goalChange, error) {
							response, err := agents.AddSubgoal(ctx, &agentv1.AddSubgoalRequest{SessionId: id, Text: text, Profile: on})
							return goalChange{response.GetSaid(), response.GetGoal()}, err
						}
					})
				}),
				action("Gate", "add", "Add a command that must pass before the goal counts as done.", func(*cards.List) tea.Cmd {
					return ask("Gate", "Command", "", "It runs where the session's commands run.",
						func(text string) func() (goalChange, error) {
							return func() (goalChange, error) {
								response, err := agents.AddGate(ctx, &agentv1.AddGateRequest{SessionId: id, Command: text, Profile: on})
								return goalChange{response.GetSaid(), response.GetGoal()}, err
							}
						})
				}))
			if len(goal.GetSubgoals()) > 1 {
				rows = append(rows, action("Subgoals", "clear", "Take every subgoal out.", func(l *cards.List) tea.Cmd {
					l.Confirm(cards.Question{Text: "Remove every subgoal?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
						return change(func() (goalChange, error) {
							response, err := agents.ClearSubgoals(ctx, &agentv1.ClearSubgoalsRequest{SessionId: id, Profile: on})
							return goalChange{response.GetSaid(), response.GetGoal()}, err
						})
					})
					return nil
				}))
			}
			if len(goal.GetGates()) > 1 {
				rows = append(rows, action("Gates", "clear", "Take every quality gate out.", func(l *cards.List) tea.Cmd {
					l.Confirm(cards.Question{Text: "Remove every gate?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
						return change(func() (goalChange, error) {
							response, err := agents.ClearGates(ctx, &agentv1.ClearGatesRequest{SessionId: id, Profile: on})
							return goalChange{response.GetSaid(), response.GetGoal()}, err
						})
					})
					return nil
				}))
			}
			return append(rows, action("Clear", "clear", "Stop working toward the goal for good.", func(l *cards.List) tea.Cmd {
				l.Confirm(cards.Question{Text: "Clear the goal? The agent stops working toward it.", Verb: "Clear", Deletes: true}, func() tea.Cmd {
					return tea.Batch(change(func() (goalChange, error) {
						response, err := agents.ClearGoal(ctx, &agentv1.ClearGoalRequest{SessionId: id, Profile: on})
						return goalChange{said: response.GetSaid()}, err
					}), b.hub.Pop())
				})
				return nil
			}))
		},
	})
	return list
}

// How the goal stands, in a sentence or two
func goalState(goal *agentv1.Goal) string {
	switch {
	case goal.GetWaiting() != "":
		return "The goal waits on " + goal.GetWaiting() + "."
	case goal.GetStatus() == agentconfig.GoalPaused && goal.GetPausedReason() != "":
		return "The goal is paused because " + strs.Sentence(goal.GetPausedReason())
	case goal.GetStatus() == agentconfig.GoalPaused:
		return "The goal is paused."
	case goal.GetStatus() == agentconfig.GoalDone:
		return "The goal was reached."
	case goal.GetStatus() == agentconfig.GoalCleared:
		return "The goal was cleared, so the agent no longer works toward it."
	}
	return "The agent works toward the goal after each reply."
}
