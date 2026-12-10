package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Model settings key where a session keeps its standing goal
const goalKey = "_goal"

// Default values for a goal's quality gates, for pausing the goal when the judge keeps failing, and for watching its waits
const (
	gateTimeout         = 300 * time.Second
	gateRetries         = 3
	gateOutputTail      = 3000
	judgeMaxTokens      = 4096
	judgeResponseChars  = 4000
	judgeParseFailures  = 3
	judgeTransportFails = 5
	goalBarrierLongest  = 30 * time.Minute
	goalBarrierPoll     = 5 * time.Second
	goalRepasteMinChars = 400
	goalRepasteMinShare = 0.8
	userPausedReason    = "you paused it"
	goalAlreadySeenKick = "[Goal set] Continue with the goal you were just given. There is no need to read it again."
)

// Helper task for the goal judge. When its model is not set, the judge uses the session's model
type goalJudges struct{}

func (goalJudges) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: agentconfig.GoalJudgeTask, Title: "Goal checks", About: "The model that checks after each reply whether a goal set with /goal is done",
		Order: 65, Timeout: 60, Settings: []config.Setting{
			{Key: agentconfig.GoalJudgeMaxTokens, Title: "Longest answer", About: "How many tokens the model may write for one check.", Default: judgeMaxTokens,
				Counts: "tokens", Least: config.Num(1), Advanced: true},
		}}}
}

// What must hold for a goal to be done, each part empty when not said
type goalContract struct {
	Outcome      string `json:"outcome,omitempty"`
	Verification string `json:"verification,omitempty"`
	Constraints  string `json:"constraints,omitempty"`
	Boundaries   string `json:"boundaries,omitempty"`
	StopWhen     string `json:"stop_when,omitempty"`
}

// Parts of a contract with their titles, in order
func (c goalContract) terms() [][2]string {
	return [][2]string{{"Outcome", c.Outcome}, {"Verification", c.Verification}, {"Constraints", c.Constraints}, {"Boundaries", c.Boundaries},
		{"Stop when blocked", c.StopWhen}}
}

// The contract with each part that other sets replacing the matching part here
func (c goalContract) over(other goalContract) goalContract {
	return goalContract{Outcome: cmp.Or(other.Outcome, c.Outcome), Verification: cmp.Or(other.Verification, c.Verification),
		Constraints: cmp.Or(other.Constraints, c.Constraints), Boundaries: cmp.Or(other.Boundaries, c.Boundaries),
		StopWhen: cmp.Or(other.StopWhen, c.StopWhen)}
}

// Copies the subgoals, the quality gates with their run results cleared, and the contract from the previous goal that this goal
// replaces. Contract parts this goal sets stay unchanged
func (g *goalState) keep(previous *goalState) {
	g.Subgoals = slices.Clone(previous.Subgoals)
	for _, gate := range previous.Gates {
		gate.Attempts, gate.ExitCode, gate.Tail = 0, nil, ""
		g.Gates = append(g.Gates, gate)
	}
	g.Contract = previous.Contract.over(g.Contract)
}

func (c goalContract) empty() bool {
	for _, term := range c.terms() {
		if strings.TrimSpace(term[1]) != "" {
			return false
		}
	}
	return true
}

// Lines for the contract parts that are set, in the form the model reads
func (c goalContract) block() string {
	var lines []string
	for _, term := range c.terms() {
		if text := strings.TrimSpace(term[1]); text != "" {
			lines = append(lines, "- "+term[0]+": "+text)
		}
	}
	return strings.Join(lines, "\n")
}

// A shell command that must pass before a goal counts as done
type goalGate struct {
	Command    string `json:"command"`
	Timeout    int    `json:"timeout_seconds"`
	MaxRetries int    `json:"max_retries"`
	Attempts   int    `json:"attempts"`
	ExitCode   *int   `json:"last_exit_code,omitempty"`
	Tail       string `json:"last_output_tail,omitempty"`
}

// A session's standing goal, in the form its record keeps it
type goalState struct {
	Goal              string       `json:"goal"`
	Status            string       `json:"status"`
	TurnsUsed         int          `json:"turns_used"`
	MaxTurns          int          `json:"max_turns"`
	Created           time.Time    `json:"created_at"`
	Updated           time.Time    `json:"updated_at,omitzero"`
	LastTurn          time.Time    `json:"last_turn_at,omitzero"`
	LastVerdict       string       `json:"last_verdict,omitempty"`
	LastReason        string       `json:"last_reason,omitempty"`
	PausedReason      string       `json:"paused_reason,omitempty"`
	ParseFailures     int          `json:"consecutive_parse_failures,omitempty"`
	TransportFailures int          `json:"consecutive_transport_failures,omitempty"`
	Subgoals          []string     `json:"subgoals,omitempty"`
	WaitPID           int          `json:"waiting_on_pid,omitempty"`
	WaitProcess       string       `json:"waiting_on_process,omitempty"`
	WaitUntil         time.Time    `json:"waiting_until,omitzero"`
	WaitDelegations   int          `json:"waiting_on_delegations,omitempty"`
	WaitReason        string       `json:"waiting_reason,omitempty"`
	WaitSince         time.Time    `json:"waiting_since,omitzero"`
	Contract          goalContract `json:"contract,omitzero"`
	Gates             []goalGate   `json:"gates,omitempty"`
	// Update time of the goal as read. A write checks that the store still has this time, so a change made meanwhile is never lost
	read time.Time
}

// Whether the goal is set and has not been reached or cleared
func (g *goalState) held() bool {
	return g != nil && (g.Status == agentconfig.GoalActive || g.Status == agentconfig.GoalPaused)
}

// The goal the session's record keeps, nil when there is none or it was cleared
func goalOf(session *sessionsv1.Session) *goalState {
	if g := recordedGoal(session); g != nil && g.Status != agentconfig.GoalCleared {
		return g
	}
	return nil
}

// The goal the session's record keeps, including a cleared goal, which the Goals screen lists among the goals no longer worked on. nil
// when there is none
func recordedGoal(session *sessionsv1.Session) *goalState {
	var recorded struct {
		Goal json.RawMessage `json:"_goal"`
	}
	if session.GetModelConfig() == "" || json.Unmarshal([]byte(session.GetModelConfig()), &recorded) != nil {
		return nil
	}
	return goalIn(recorded.Goal)
}

// The goal that a stored goal record holds, including a cleared goal, with the update time it was read at. nil when there is no record,
// the record can't be read or it holds no goal text
func goalIn(raw json.RawMessage) *goalState {
	var g goalState
	if len(raw) == 0 || json.Unmarshal(raw, &g) != nil || strings.TrimSpace(g.Goal) == "" {
		return nil
	}
	g.read = g.Updated
	return &g
}

// The update time that a stored goal record carries, as the record's JSON writes it. Empty when there is no record or it carries none
func goalStamp(raw json.RawMessage) string {
	var stamped struct {
		Updated any `json:"updated_at"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &stamped) != nil {
		return ""
	}
	stamp, _ := stamped.Updated.(string)
	return stamp
}

// The error refusing a goal write when another change to the goal came first, after the goal was read
var errGoalMoved = errors.New("The goal changed while this change was made, so it was not kept. Look at the goal and try again.")

// The goal the conversation keeps now, including a cleared goal, nil when there is none. A new goal is written in its place. The goal
// belongs to the whole conversation, so it is read at the tip of the session's compression chain, where swapGoal writes it, also in the
// moment between compression publishing a continuation and the run moving onto it, and atTip reads it again at the continuation that a
// publish during the read moved it to
func (a *Agent) recordedGoalOf(ctx context.Context, id string) (*goalState, error) {
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	raw, err := atTip(ctx, store, id, func(tip string) (json.RawMessage, error) { return store.ConfigValue(ctx, tip, goalKey) })
	if err != nil {
		return nil, err
	}
	return goalIn(raw), nil
}

// atTip runs read at the tip of the session's compression chain and returns what read gave there. Compression publishes a continuation
// and moves the goal onto it in one write, so a publish between finding the tip and the read leaves the read at a session that no longer
// holds the goal. A read therefore counts only when the tip it was made at is still the tip after it, and is made again at the new tip
// otherwise. A chain that leads back to a session read before ends with the read made last
func atTip[T any](ctx context.Context, store sessions.Store, id string, read func(tip string) (T, error)) (T, error) {
	var none T
	tip, err := store.Tip(ctx, id)
	if err != nil {
		return none, err
	}
	seen := map[string]bool{}
	for {
		seen[tip] = true
		value, err := read(tip)
		if err != nil {
			return none, err
		}
		again, err := store.Tip(ctx, tip)
		if err != nil {
			return none, err
		}
		if again == tip || seen[again] {
			return value, nil
		}
		tip = again
	}
}

// The conversation's current goal, read the way recordedGoalOf reads it, nil when there is none or it was cleared
func (a *Agent) loadGoal(ctx context.Context, id string) (*goalState, error) {
	g, err := a.recordedGoalOf(ctx, id)
	if err != nil || g == nil || g.Status == agentconfig.GoalCleared {
		return nil, err
	}
	return g, nil
}

// Saves the goal with the session, where nil drops the goal read last, and shows the windows the goal status. r.goalMu held. The goal is
// saved only while the stored goal is unchanged since it was read, and a change made meanwhile is refused with errGoalMoved
func (a *Agent) saveGoal(ctx context.Context, r *run, g *goalState) error {
	return a.swapGoal(ctx, r, g, g)
}

// Saves the goal with the session in place of the goal read, where nil drops it, the same way saveGoal saves it. r.goalMu held. The store
// finds the tip of the session's compression chain inside the write and compares the stored goal there, so a continuation published
// after the goal was read takes the change instead of the session it ended, and a session another live process runs refuses it
func (a *Agent) swapGoal(ctx context.Context, r *run, read, g *goalState) error {
	store, err := a.store()
	if err != nil {
		return err
	}
	expected := ""
	if read != nil && !read.read.IsZero() {
		expected = read.read.Format(time.RFC3339Nano)
	}
	var value any
	if g != nil {
		g.Updated = time.Now()
		value = g
	}
	tip, err := store.UpdateAtTip(context.WithoutCancel(ctx), r.sessionID(), goalKey, func(current json.RawMessage) (any, error) {
		if goalStamp(current) != expected {
			return nil, errGoalMoved
		}
		return value, nil
	})
	if err != nil {
		return err
	}
	if tip == "" {
		return sessions.ErrNotFound
	}
	if g != nil {
		g.read = g.Updated
	}
	a.changed(r)
	return nil
}

// Turns a goal may use before it pauses, as the session's settings say
func goalTurns(settings *config.Config) int {
	return settings.GetInt(agentconfig.GoalsMaxTurns)
}

// The goal's turn budget and what it carries, in words
func goalMeta(g *goalState) string {
	parts := []string{fmt.Sprintf("%d of %d turns used", g.TurnsUsed, g.MaxTurns)}
	if n := len(g.Subgoals); n > 0 {
		parts = append(parts, strs.Count(n, "subgoal"))
	}
	if !g.Contract.empty() {
		parts = append(parts, "a completion contract")
	}
	if n := len(g.Gates); n > 0 {
		parts = append(parts, strs.Count(n, "quality gate"))
	}
	return strings.Join(parts, ", ")
}

// One line with the goal status, and the goal under it
func (a *Agent) goalStatus(r *run, g *goalState) string {
	if g == nil {
		return "No goal is set. Set a goal with /goal followed by what the agent should achieve."
	}
	meta := goalMeta(g)
	switch {
	case g.Status == agentconfig.GoalActive && g.parked() && a.goalWaiting(r, g):
		return "Goal waiting on " + goalWaitWords(g) + ". " + strs.Capital(meta) + ".\n\n" + g.Goal
	case g.Status == agentconfig.GoalActive:
		return "Goal active, " + meta + ".\n\n" + g.Goal
	case g.Status == agentconfig.GoalPaused && g.PausedReason != "":
		return "Goal paused because " + strings.TrimSuffix(g.PausedReason, ".") + ". " + strs.Capital(meta) + ".\n\n" + g.Goal
	case g.Status == agentconfig.GoalPaused:
		return "Goal paused, " + meta + ".\n\n" + g.Goal
	}
	return "Goal reached, " + meta + ".\n\n" + g.Goal
}

// The goal in the form the windows and the Goals screen show, nil when there is none
func goalProto(session *sessionsv1.Session, g *goalState) *agentv1.Goal {
	if g == nil {
		return nil
	}
	out := &agentv1.Goal{SessionId: session.GetId(), SessionTitle: session.GetTitle(), Text: g.Goal, Status: g.Status, TurnsUsed: int32(g.TurnsUsed),
		MaxTurns: int32(g.MaxTurns), Subgoals: g.Subgoals, PausedReason: g.PausedReason, LastVerdict: g.LastVerdict, LastReason: g.LastReason,
		Created: timestamppb.New(g.Created)}
	if g.Status == agentconfig.GoalActive && g.parked() {
		out.Waiting = goalWaitWords(g)
	}
	if !g.Updated.IsZero() {
		out.Updated = timestamppb.New(g.Updated)
	}
	for _, gate := range g.Gates {
		shown := &agentv1.GoalGate{Command: gate.Command, Attempts: int32(gate.Attempts), MaxRetries: int32(gate.MaxRetries)}
		if gate.ExitCode != nil {
			shown.ExitCode = new(int32(*gate.ExitCode))
		}
		out.Gates = append(out.Gates, shown)
	}
	for _, term := range g.Contract.terms() {
		if text := strings.TrimSpace(term[1]); text != "" {
			out.Contract = append(out.Contract, &agentv1.GoalTerm{Title: term[0], Text: text})
		}
	}
	return out
}

// The session's goal for its windows, nil while no goal is set. It is read from the record at the tip of the session's compression chain,
// where swapGoal wrote it, the way recordedGoalOf reads it, so a goal changed in the moment between compression publishing a continuation
// and the run moving onto it is shown as it was kept
func (a *Agent) goalShown(r *run) *agentv1.Goal {
	store, err := a.store()
	if err != nil {
		return nil
	}
	session, err := atTip(a.ctx, store, r.sessionID(), func(tip string) (*sessionsv1.Session, error) { return store.Get(a.ctx, tip) })
	if err != nil {
		return nil
	}
	return shownGoal(session)
}

// The recorded session's goal for its windows, nil while no goal is set or there is no record
func shownGoal(session *sessionsv1.Session) *agentv1.Goal {
	if g := goalOf(session); g.held() {
		return goalProto(session, g)
	}
	return nil
}

// Goals in the profile's sessions, newest first, from the asking window's profile when profile is empty. It lists the goals that are set
// and, with all, the goals reached or cleared too. The sessions are read in one listing that includes hidden sessions, so every session
// is checked however many the profile has, and no session is read for its preview, which no goal shows
func (a *Agent) Goals(ctx context.Context, profile string, all bool) ([]*agentv1.Goal, error) {
	settings, err := server.Profile(ctx, a.config, profile)
	if err != nil {
		return nil, err
	}
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	listed, err := goalSessions(ctx, store, &sessionsv1.Filter{Profile: settings.Profile(), IncludeArchived: true, IncludeEmpty: true,
		IncludeHidden: true})
	if err != nil {
		return nil, err
	}
	var out []*agentv1.Goal
	for _, session := range listed {
		if g := recordedGoal(session); g != nil && (all || g.held()) {
			out = append(out, goalProto(session, g))
		}
	}
	slices.SortStableFunc(out, func(x, y *agentv1.Goal) int {
		return y.GetUpdated().AsTime().Compare(x.GetUpdated().AsTime())
	})
	return out, nil
}

// The sessions that the filter matches and that may keep a goal, in store order. Where the store can list sessions with the goal key in
// their model settings without reading the others, those sessions. Otherwise, or when that listing failed, every session the filter
// matches
func goalSessions(ctx context.Context, store sessions.Store, filter *sessionsv1.Filter) ([]*sessionsv1.Session, error) {
	if found, err := store.Holding(ctx, filter, goalKey); err == nil {
		return found, nil
	}
	listed, _, err := sessions.ListBare(ctx, store, filter)
	return listed, err
}

// The longest the check of a tree for active goals waits on the session store for each of its reads. A read the store can't answer in
// that time counts as the store being unreadable, which keeps the tree, so a busy store never holds up the upkeep of trees
const goalTreeWait = 2 * time.Second

// goalTrees keeps a worktree while a session working in it holds an active goal, whose next turn runs in the tree
type goalTrees struct{ a *Agent }

func (g goalTrees) Hooks() worktrees.Hooks {
	return worktrees.Hooks{Holds: func(ctx context.Context, tree string) string {
		store, err := g.a.store()
		if err != nil {
			return "unreadable"
		}
		for _, folder := range slices.Compact([]string{filepath.Clean(tree), fsx.Resolved(tree)}) {
			read, cancel := context.WithTimeout(ctx, goalTreeWait)
			found, err := goalSessions(read, store, &sessionsv1.Filter{Directory: folder, IncludeArchived: true, IncludeHidden: true,
				IncludeChildren: true, IncludeEmpty: true, IncludeOwned: true, IncludePinned: true})
			cancel()
			if err != nil {
				return "unreadable"
			}
			for _, session := range found {
				if held := goalOf(session); held != nil && held.Status == agentconfig.GoalActive {
					return "goal"
				}
			}
		}
		return ""
	}}
}

// GoalTrees returns the registrant that keeps the worktrees active goals work in
func (a *Agent) GoalTrees() worktrees.Registrant { return goalTrees{a} }

// The message that starts or continues work toward a goal after a goal change, empty when no message follows. It is shown as display,
// or hidden as a continuation when display is empty
type goalNext struct {
	prompt, display string
}

// The error refusing a goal change when the session has no goal
var errNoGoal = errors.New("No goal is set. Set a goal with /goal followed by what the agent should achieve.")

// Queues the message that starts or goes on toward the goal after the note, starting the turn when none runs. The note alone when no
// message follows
func (a *Agent) goOn(ctx context.Context, r *run, note string, next goalNext) (string, error) {
	if next.prompt == "" {
		return note, nil
	}
	// The store is read before the run's lock
	if err := a.blocked(ctx, r); err != nil {
		return note + "\n\n" + refused(a.speaking(ctx, r), err), nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	item := queued{text: next.prompt, display: next.display, hidden: next.display == "", goal: next.display == ""}
	if next.display != "" {
		// The kickoff a command queues for its sender is written by them, and a continuation is icebath's own
		by, _ := ctx.Value(sentByKey{}).(sentBy)
		item.author = by.author
		item.admission = a.admit(r, next.prompt, item.byline)
	}
	// The user changed the goal, so what the queue held goes in its turn again
	r.release()
	r.push(item)
	r.publishQueue()
	if err := a.kick(r); err != nil {
		return "", err
	}
	return note, nil
}

// Runs the step on the session's goal under its lock, or gives the no-goal status when the session has no goal
func (a *Agent) withGoal(ctx context.Context, r *run, step func(g *goalState) (string, goalNext, error)) (string, goalNext, error) {
	r.goalMu.Lock()
	defer r.goalMu.Unlock()
	g, err := a.loadGoal(ctx, r.sessionID())
	if err != nil {
		return "", goalNext{}, err
	}
	if g == nil {
		return a.goalStatus(r, nil), goalNext{}, nil
	}
	return step(g)
}

// Changes the session's goal, which must be active or paused, and keeps it
func (a *Agent) changeGoal(ctx context.Context, r *run, change func(g *goalState) (string, goalNext, error)) (string, goalNext, error) {
	r.goalMu.Lock()
	defer r.goalMu.Unlock()
	g, err := a.loadGoal(ctx, r.sessionID())
	if err != nil {
		return "", goalNext{}, err
	}
	if !g.held() {
		return "", goalNext{}, errNoGoal
	}
	note, next, err := change(g)
	if err != nil {
		return "", goalNext{}, err
	}
	if err := a.saveGoal(ctx, r, g); err != nil {
		return "", goalNext{}, err
	}
	if g.Status == agentconfig.GoalActive && g.parked() {
		a.watchGoal(r)
	}
	return note, next, nil
}

// Takes the messages that would go on toward the goal out of the queue, for a goal cleared, paused or replaced before they ran
func (r *run) dropContinuations() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queue = slices.DeleteFunc(r.queue, func(q queued) bool { return q.goal })
	r.publishQueue()
}

// Pauses the session's goal until it is resumed
func (a *Agent) pauseGoal(ctx context.Context, r *run) (string, goalNext, error) {
	note, next, err := a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		g.Status, g.PausedReason = agentconfig.GoalPaused, userPausedReason
		g.clearWait()
		return "Goal paused: " + g.Goal + "\n\nUse /goal resume to continue.", goalNext{}, nil
	})
	if err == nil {
		r.dropContinuations()
	}
	return note, next, err
}

// Goes on toward the session's goal with all its turns again
func (a *Agent) resumeGoal(ctx context.Context, r *run) (string, goalNext, error) {
	return a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		g.Status, g.PausedReason, g.TurnsUsed = agentconfig.GoalActive, "", 0
		g.clearWait()
		return fmt.Sprintf("Goal resumed, with %d turns to reach it: %s", g.MaxTurns, g.Goal), goalNext{prompt: goalPrompt(g)}, nil
	})
}

// Drops the session's goal
func (a *Agent) clearGoal(ctx context.Context, r *run) (string, error) {
	r.goalMu.Lock()
	defer r.goalMu.Unlock()
	g, err := a.loadGoal(ctx, r.sessionID())
	if err != nil {
		return "", err
	}
	r.dropContinuations()
	if !g.held() {
		return "No goal is set.", nil
	}
	// The record keeps the goal as cleared, so the Goals screen still lists it among those no longer worked on
	g.Status, g.PausedReason = agentconfig.GoalCleared, ""
	if err := a.saveGoal(ctx, r, g); err != nil {
		return "", err
	}
	return "Goal cleared.", nil
}

// The goal status and contract, with its subgoals and gates
func (a *Agent) showGoal(r *run, g *goalState) string {
	lines := []string{a.goalStatus(r, g)}
	if !g.Contract.empty() {
		lines = append(lines, "", "**Completion contract**", "", g.Contract.block())
	} else {
		lines = append(lines, "", "No completion contract. Draft one with /goal draft, or give its parts as lines such as verify: go test ./...")
	}
	if len(g.Subgoals) > 0 {
		lines = append(lines, "", "**Subgoals**", "", subgoalLines(g.Subgoals, ""))
	}
	if len(g.Gates) > 0 {
		lines = append(lines, "", "**Quality gates**", "", gateLines(g))
	}
	if g.LastReason != "" {
		lines = append(lines, "", "The judge said last: "+strs.Sentence(g.LastReason))
	}
	return strings.Join(lines, "\n")
}

// Sets a new goal from the text, its contract from field lines in it or drafted by the judge's model, and the message that starts it
func (a *Agent) setGoal(ctx context.Context, r *run, text string, drafting, keep bool) (string, goalNext, error) {
	if strings.TrimSpace(text) == "" {
		return "", goalNext{}, errors.New("Type what the agent should achieve after /goal.")
	}
	headline, contract := text, goalContract{}
	drafted := false
	if drafting {
		r.waiting("Drafting a completion contract...")
		if c := a.draftContract(ctx, r, text); c != nil {
			contract, drafted = *c, true
		}
		r.waiting("")
	} else {
		headline, contract = parseContract(text)
	}
	headline = strs.Filled(headline, text)
	r.goalMu.Lock()
	recorded, err := a.recordedGoalOf(ctx, r.sessionID())
	if err != nil {
		r.goalMu.Unlock()
		return "", goalNext{}, err
	}
	var previous *goalState
	if recorded != nil && recorded.Status != agentconfig.GoalCleared {
		previous = recorded
	}
	g := &goalState{Goal: headline, Status: agentconfig.GoalActive, MaxTurns: goalTurns(a.settings(r)), Created: time.Now(), Contract: contract}
	if keep && previous.held() {
		g.keep(previous)
	}
	err = a.swapGoal(ctx, r, recorded, g)
	r.goalMu.Unlock()
	if err != nil {
		return "", goalNext{}, err
	}
	r.dropContinuations()
	lines := []string{fmt.Sprintf("Goal set, with %d turns to reach it: %s", g.MaxTurns, g.Goal)}
	if previous.held() && previous.Goal != g.Goal {
		lines = append(lines, "", "It replaces the goal you had: "+previous.Goal)
	}
	if !g.Contract.empty() {
		lines = append(lines, "", "**Completion contract**", "", g.Contract.block())
	}
	if n := len(g.Subgoals) + len(g.Gates); n > 0 && keep {
		lines = append(lines, "", "Its subgoals and quality gates are not changed.")
	}
	switch {
	case drafting && drafted:
		lines = append(lines, "", "To change a part, set the goal again with lines such as verify: go test ./... and review it with /goal show.")
	case drafting:
		lines = append(lines, "", "No contract could be drafted, because the model for Goal checks could not answer. The judge still checks the goal "+
			"after each reply.")
	default:
		lines = append(lines, "", "A judge checks after each reply whether it is done. /goal status shows its progress.")
	}
	return strings.Join(lines, "\n"), goalNext{prompt: kickoff(g.Goal, a.lastUserText(ctx, r)), display: g.Goal}, nil
}

// Text of the newest message the user sent in the session
func (a *Agent) lastUserText(ctx context.Context, r *run) string {
	store, err := a.store()
	if err != nil {
		return ""
	}
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		return ""
	}
	for _, m := range slices.Backward(history) {
		if m.GetRole() == sessionsv1.Role_ROLE_USER && m.GetDisplay() != "hidden" {
			return sentText(m)
		}
	}
	return ""
}

// The goal's gates, numbered, each with its last result
func gateLines(g *goalState) string {
	if len(g.Gates) == 0 {
		return "No quality gates. Add a gate with /goal gate add followed by a command that must pass."
	}
	var lines []string
	for i, gate := range g.Gates {
		status := ""
		switch {
		case gate.ExitCode != nil && *gate.ExitCode == 0:
			status = ", passing"
		case gate.ExitCode != nil:
			status = fmt.Sprintf(", failing with exit code %d, try %d of %d", *gate.ExitCode, gate.Attempts, gate.MaxRetries)
		}
		lines = append(lines, fmt.Sprintf("%d. `%s`%s", i+1, gate.Command, status))
	}
	return strings.Join(lines, "\n")
}

// Adds a command that must pass before the goal counts as done
func (a *Agent) addGate(ctx context.Context, r *run, command string) (string, error) {
	if command = strings.TrimSpace(command); command == "" {
		return "", errors.New("Type the command that must pass, such as go test ./...")
	}
	note, _, err := a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		g.Gates = append(g.Gates, goalGate{Command: command, Timeout: int(gateTimeout / time.Second), MaxRetries: gateRetries})
		return fmt.Sprintf("Quality gate added: `%s`. It must pass before the goal counts as done, with %d tries and %s for each run.", command,
			gateRetries, strs.Span(gateTimeout)), goalNext{}, nil
	})
	return note, err
}

// Removes gate n from the goal, counting from 1
func (a *Agent) removeGate(ctx context.Context, r *run, n int) (string, error) {
	note, _, err := a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		if n < 1 || n > len(g.Gates) {
			return "", goalNext{}, fmt.Errorf("There is no gate %d. %s", n, gateLines(g))
		}
		removed := g.Gates[n-1]
		g.Gates = slices.Delete(g.Gates, n-1, n)
		return "Quality gate removed: `" + removed.Command + "`.", goalNext{}, nil
	})
	return note, err
}

// Removes every gate from the goal
func (a *Agent) clearGates(ctx context.Context, r *run) (string, error) {
	note, _, err := a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		n := len(g.Gates)
		g.Gates = nil
		return "Removed " + strs.Count(n, "quality gate") + ".", goalNext{}, nil
	})
	return note, err
}

// Adds a criterion the goal must also meet
func (a *Agent) addSubgoal(ctx context.Context, r *run, text string) (string, error) {
	if text = strings.TrimSpace(text); text == "" {
		return "", errors.New("Type the criterion the goal must also meet.")
	}
	note, _, err := a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		g.Subgoals = append(g.Subgoals, text)
		return fmt.Sprintf("Subgoal %d added: %s\n\nThe goal is done only once this is met too.", len(g.Subgoals), text), goalNext{}, nil
	})
	return note, err
}

// Removes subgoal n from the goal, counting from 1
func (a *Agent) removeSubgoal(ctx context.Context, r *run, n int) (string, error) {
	note, _, err := a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		if n < 1 || n > len(g.Subgoals) {
			return "", goalNext{}, fmt.Errorf("There is no subgoal %d. The goal has %s.", n, strs.Count(len(g.Subgoals), "subgoal"))
		}
		removed := g.Subgoals[n-1]
		g.Subgoals = slices.Delete(g.Subgoals, n-1, n)
		return "Subgoal removed: " + removed, goalNext{}, nil
	})
	return note, err
}

// Removes every subgoal from the goal
func (a *Agent) clearSubgoals(ctx context.Context, r *run) (string, error) {
	note, _, err := a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		n := len(g.Subgoals)
		g.Subgoals = nil
		return "Removed " + strs.Count(n, "subgoal") + ".", goalNext{}, nil
	})
	return note, err
}

// Runs a change to the session's goal on a screen's request, then sends the message that follows the change. Returns the note and the
// goal after the change
func (a *Agent) onGoal(ctx context.Context, id string, change func(r *run) (string, goalNext, error)) (string, *agentv1.Goal, error) {
	r, err := a.run(id)
	if err != nil {
		return "", nil, err
	}
	note, next, err := change(r)
	if err != nil {
		return "", nil, err
	}
	if note, err = a.goOn(ctx, r, note, next); err != nil {
		return "", nil, err
	}
	return note, a.goalShown(r), nil
}

// Runs a change to one part of the session's goal. No message is sent after the change
func (a *Agent) onPart(ctx context.Context, id string, change func(r *run) (string, error)) (string, *agentv1.Goal, error) {
	return a.onGoal(ctx, id, func(r *run) (string, goalNext, error) {
		note, err := change(r)
		return note, goalNext{}, err
	})
}

// The lines the read gives about the session's goal, or the no-goal status when the session has no goal
func (a *Agent) readGoal(ctx context.Context, id string, read func(r *run, g *goalState) string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	note, _, err := a.withGoal(ctx, r, func(g *goalState) (string, goalNext, error) { return read(r, g), goalNext{}, nil })
	return note, err
}

// The session's goal status in one line, with the goal under it
func (a *Agent) GoalStatus(ctx context.Context, id string) (string, error) {
	return a.readGoal(ctx, id, a.goalStatus)
}

// The full session goal: its status, its contract, subgoals and gates, and the judge's last verdict
func (a *Agent) ShowGoal(ctx context.Context, id string) (string, error) {
	return a.readGoal(ctx, id, a.showGoal)
}

// The session goal's gates, numbered, each with its last result
func (a *Agent) Gates(ctx context.Context, id string) (string, error) {
	return a.readGoal(ctx, id, func(_ *run, g *goalState) string { return gateLines(g) })
}

// The session goal's subgoals, numbered
func (a *Agent) Subgoals(ctx context.Context, id string) (string, error) {
	return a.readGoal(ctx, id, func(_ *run, g *goalState) string {
		if len(g.Subgoals) == 0 {
			return "The goal has no subgoals. Add a subgoal with /subgoal followed by a criterion it must also meet."
		}
		return subgoalLines(g.Subgoals, "")
	})
}

// The changes to a session's goal that the commands and the Goals screen share. Each returns the note and the goal after the change, and
// sends the message that starts or continues work toward the goal when the change produces such a message

func (a *Agent) SetGoal(ctx context.Context, id, text string, draft, keep bool) (string, *agentv1.Goal, error) {
	return a.onGoal(ctx, id, func(r *run) (string, goalNext, error) { return a.setGoal(ctx, r, text, draft, keep) })
}

func (a *Agent) PauseGoal(ctx context.Context, id string) (string, *agentv1.Goal, error) {
	return a.onGoal(ctx, id, func(r *run) (string, goalNext, error) { return a.pauseGoal(ctx, r) })
}

func (a *Agent) ResumeGoal(ctx context.Context, id string) (string, *agentv1.Goal, error) {
	return a.onGoal(ctx, id, func(r *run) (string, goalNext, error) { return a.resumeGoal(ctx, r) })
}

func (a *Agent) ClearGoal(ctx context.Context, id string) (string, error) {
	note, _, err := a.onPart(ctx, id, func(r *run) (string, error) { return a.clearGoal(ctx, r) })
	return note, err
}

func (a *Agent) UnwaitGoal(ctx context.Context, id string) (string, *agentv1.Goal, error) {
	return a.onGoal(ctx, id, func(r *run) (string, goalNext, error) { return a.unwaitGoal(ctx, r) })
}

func (a *Agent) AddSubgoal(ctx context.Context, id, text string) (string, *agentv1.Goal, error) {
	return a.onPart(ctx, id, func(r *run) (string, error) { return a.addSubgoal(ctx, r, text) })
}

func (a *Agent) RemoveSubgoal(ctx context.Context, id string, n int) (string, *agentv1.Goal, error) {
	return a.onPart(ctx, id, func(r *run) (string, error) { return a.removeSubgoal(ctx, r, n) })
}

func (a *Agent) ClearSubgoals(ctx context.Context, id string) (string, *agentv1.Goal, error) {
	return a.onPart(ctx, id, func(r *run) (string, error) { return a.clearSubgoals(ctx, r) })
}

func (a *Agent) AddGate(ctx context.Context, id, command string) (string, *agentv1.Goal, error) {
	return a.onPart(ctx, id, func(r *run) (string, error) { return a.addGate(ctx, r, command) })
}

func (a *Agent) RemoveGate(ctx context.Context, id string, n int) (string, *agentv1.Goal, error) {
	return a.onPart(ctx, id, func(r *run) (string, error) { return a.removeGate(ctx, r, n) })
}

func (a *Agent) ClearGates(ctx context.Context, id string) (string, *agentv1.Goal, error) {
	return a.onPart(ctx, id, func(r *run) (string, error) { return a.clearGates(ctx, r) })
}

func (s *service) Goals(ctx context.Context, request *agentv1.GoalsRequest) (*agentv1.GoalsResponse, error) {
	goals, err := s.agent.Goals(ctx, request.GetProfile(), request.GetAll())
	if err != nil {
		return nil, err
	}
	return &agentv1.GoalsResponse{Goals: goals}, nil
}

func (s *service) SetGoal(ctx context.Context, request *agentv1.SetGoalRequest) (*agentv1.SetGoalResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, goal, err := s.agent.SetGoal(ctx, request.GetSessionId(), request.GetText(), request.GetDraft(), request.GetKeep())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.SetGoalResponse{Said: said, Goal: goal}, nil
}

func (s *service) PauseGoal(ctx context.Context, request *agentv1.PauseGoalRequest) (*agentv1.PauseGoalResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, goal, err := s.agent.PauseGoal(ctx, request.GetSessionId())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.PauseGoalResponse{Said: said, Goal: goal}, nil
}

func (s *service) ResumeGoal(ctx context.Context, request *agentv1.ResumeGoalRequest) (*agentv1.ResumeGoalResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, goal, err := s.agent.ResumeGoal(ctx, request.GetSessionId())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.ResumeGoalResponse{Said: said, Goal: goal}, nil
}

func (s *service) ClearGoal(ctx context.Context, request *agentv1.ClearGoalRequest) (*agentv1.ClearGoalResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, err := s.agent.ClearGoal(ctx, request.GetSessionId())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.ClearGoalResponse{Said: said}, nil
}

func (s *service) UnwaitGoal(ctx context.Context, request *agentv1.UnwaitGoalRequest) (*agentv1.UnwaitGoalResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, goal, err := s.agent.UnwaitGoal(ctx, request.GetSessionId())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.UnwaitGoalResponse{Said: said, Goal: goal}, nil
}

func (s *service) AddSubgoal(ctx context.Context, request *agentv1.AddSubgoalRequest) (*agentv1.AddSubgoalResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, goal, err := s.agent.AddSubgoal(ctx, request.GetSessionId(), request.GetText())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.AddSubgoalResponse{Said: said, Goal: goal}, nil
}

func (s *service) RemoveSubgoal(ctx context.Context, request *agentv1.RemoveSubgoalRequest) (*agentv1.RemoveSubgoalResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, goal, err := s.agent.RemoveSubgoal(ctx, request.GetSessionId(), int(request.GetIndex()))
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.RemoveSubgoalResponse{Said: said, Goal: goal}, nil
}

func (s *service) ClearSubgoals(ctx context.Context, request *agentv1.ClearSubgoalsRequest) (*agentv1.ClearSubgoalsResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, goal, err := s.agent.ClearSubgoals(ctx, request.GetSessionId())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.ClearSubgoalsResponse{Said: said, Goal: goal}, nil
}

func (s *service) AddGate(ctx context.Context, request *agentv1.AddGateRequest) (*agentv1.AddGateResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, goal, err := s.agent.AddGate(ctx, request.GetSessionId(), request.GetCommand())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.AddGateResponse{Said: said, Goal: goal}, nil
}

func (s *service) RemoveGate(ctx context.Context, request *agentv1.RemoveGateRequest) (*agentv1.RemoveGateResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, goal, err := s.agent.RemoveGate(ctx, request.GetSessionId(), int(request.GetIndex()))
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.RemoveGateResponse{Said: said, Goal: goal}, nil
}

func (s *service) ClearGates(ctx context.Context, request *agentv1.ClearGatesRequest) (*agentv1.ClearGatesResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	said, goal, err := s.agent.ClearGates(ctx, request.GetSessionId())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.ClearGatesResponse{Said: said, Goal: goal}, nil
}
