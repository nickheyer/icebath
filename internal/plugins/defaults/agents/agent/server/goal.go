package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// goalKey is the model_config key storing the session's active goal state.
const goalKey = "_goal"

// Default timeouts, retry limits, and judge thresholds for session goals.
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

// goalJudges registers the auxiliary task used to evaluate /goal completion.
type goalJudges struct{}

func (goalJudges) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: agentconfig.GoalJudgeTask, Title: "Goal checks", About: "Model that checks after each reply whether a /goal target is complete",
		Order: 65, Timeout: 30, Settings: []config.Setting{
			{Key: agentconfig.GoalJudgeMaxTokens, Title: "Longest answer", About: "Maximum tokens the model may write for one check.", Default: judgeMaxTokens,
				Counts: "tokens", Least: config.Num(1), Advanced: true},
		}}}
}

// goalContract defines optional completion criteria for a goal.
type goalContract struct {
	Outcome      string `json:"outcome,omitempty"`
	Verification string `json:"verification,omitempty"`
	Constraints  string `json:"constraints,omitempty"`
	Boundaries   string `json:"boundaries,omitempty"`
	StopWhen     string `json:"stop_when,omitempty"`
}

// terms returns all contract fields with their display titles in order.
func (c goalContract) terms() [][2]string {
	return [][2]string{{"Outcome", c.Outcome}, {"Verification", c.Verification}, {"Constraints", c.Constraints}, {"Boundaries", c.Boundaries},
		{"Stop when blocked", c.StopWhen}}
}

// over returns a copy of c with non-empty fields from other overriding c.
func (c goalContract) over(other goalContract) goalContract {
	return goalContract{Outcome: cmp.Or(other.Outcome, c.Outcome), Verification: cmp.Or(other.Verification, c.Verification),
		Constraints: cmp.Or(other.Constraints, c.Constraints), Boundaries: cmp.Or(other.Boundaries, c.Boundaries),
		StopWhen: cmp.Or(other.StopWhen, c.StopWhen)}
}

// keep copies subgoals, reset quality gates, and unset contract fields from previous. If the local user creates a new goal
// over parts written by a chat sender, the goal inherits that sender so continuation prompts keep the sender's permissions.
// If all kept parts belong to the local user, the goal stays local.
func (g *goalState) keep(previous *goalState) {
	g.Subgoals, g.SubgoalsBy = slices.Clone(previous.Subgoals), previous.subgoalsBy()
	for _, gate := range previous.Gates {
		gate.Attempts, gate.ExitCode, gate.Tail = 0, nil, ""
		g.Gates = append(g.Gates, gate)
	}
	merged := previous.Contract.over(g.Contract)
	if merged != g.Contract {
		g.ContractBy = cmp.Or(g.ContractBy, previous.ContractBy)
	}
	g.Contract = merged
	if g.By != (tools.Author{}) {
		return
	}
	writers := append(slices.Clone(g.SubgoalsBy), g.ContractBy)
	for _, gate := range g.Gates {
		writers = append(writers, gate.By)
	}
	g.By = cmp.Or(writers...)
}

// subgoalsBy returns the chat sender who wrote each subgoal, by position, with the local user for a subgoal that records none.
func (g *goalState) subgoalsBy() []tools.Author {
	by := make([]tools.Author, len(g.Subgoals))
	copy(by, g.SubgoalsBy)
	return by
}

func (c goalContract) empty() bool {
	for _, term := range c.terms() {
		if strings.TrimSpace(term[1]) != "" {
			return false
		}
	}
	return true
}

// block formats non-empty contract fields as a markdown bullet list for prompts.
func (c goalContract) block() string {
	var lines []string
	for _, term := range c.terms() {
		if text := strings.TrimSpace(term[1]); text != "" {
			lines = append(lines, "- "+term[0]+": "+text)
		}
	}
	return strings.Join(lines, "\n")
}

// goalGate represents a shell command that must exit 0 before a goal completes.
type goalGate struct {
	Command    string `json:"command"`
	Timeout    int    `json:"timeout_seconds"`
	MaxRetries int    `json:"max_retries"`
	Attempts   int    `json:"attempts"`
	ExitCode   *int   `json:"last_exit_code,omitempty"`
	Tail       string `json:"last_output_tail,omitempty"`
	// Frozen maps each frozen path, relative to the session folder, to the digest taken when the gate was added (frozen.go).
	Frozen map[string]string `json:"frozen,omitempty"`
	// Chat sender who added the gate, or zero when added locally or by a client.
	By tools.Author `json:"by,omitzero"`
}

// goalState persists a session's goal progress, wait state, contract, and quality gates.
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
	// Chat sender who set the goal or changed it last, or zero when only the local user or a client has. Its continuation prompts
	// carry their text, so the turns they start run as that sender.
	By tools.Author `json:"by,omitzero"`
	// Chat sender who wrote each subgoal (by index) and the contract, or zero when written locally or by a client. New goals keeping
	// prior parts inherit their sender from these fields (keep).
	SubgoalsBy []tools.Author `json:"subgoals_by,omitempty"`
	ContractBy tools.Author   `json:"contract_by,omitzero"`
	// Optimistic concurrency timestamp checked on write to detect concurrent updates.
	read time.Time
}

// held reports whether the goal is active or paused.
func (g *goalState) held() bool {
	return g != nil && (g.Status == agentconfig.GoalActive || g.Status == agentconfig.GoalPaused)
}

// goalOf returns the session's non-cleared goal, or nil.
func goalOf(session *sessionsv1.Session) *goalState {
	if g := recordedGoal(session); g != nil && g.Status != agentconfig.GoalCleared {
		return g
	}
	return nil
}

// recordedGoal parses the session's goal state (including cleared goals for history views), or returns nil.
func recordedGoal(session *sessionsv1.Session) *goalState {
	var recorded struct {
		Goal json.RawMessage `json:"_goal"`
	}
	if session.GetModelConfig() == "" || json.Unmarshal([]byte(session.GetModelConfig()), &recorded) != nil {
		return nil
	}
	return goalIn(recorded.Goal)
}

// goalIn unmarshals a stored goal JSON blob and records its optimistic lock timestamp.
func goalIn(raw json.RawMessage) *goalState {
	var g goalState
	if len(raw) == 0 || json.Unmarshal(raw, &g) != nil || strings.TrimSpace(g.Goal) == "" {
		return nil
	}
	g.read = g.Updated
	return &g
}

// goalStamp extracts the updated_at timestamp string from raw goal JSON for optimistic concurrency checks.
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

// errGoalMoved is returned when a goal write detects a concurrent modification since read.
var errGoalMoved = errors.New("The goal changed concurrently and was not saved. Inspect the goal and try again.")

// recordedGoalOf reads the latest goal state from the session's compression-chain tip.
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

// atTip executes read at the compression-chain tip, retrying if a concurrent publish advances the tip during the read.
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

// loadGoal loads the active or paused goal at the session's compression-chain tip, or returns nil.
func (a *Agent) loadGoal(ctx context.Context, id string) (*goalState, error) {
	g, err := a.recordedGoalOf(ctx, id)
	if err != nil || g == nil || g.Status == agentconfig.GoalCleared {
		return nil, err
	}
	return g, nil
}

// saveGoal writes g atomically at the chain tip, failing with errGoalMoved if modified since read. Requires r.goalMu.
func (a *Agent) saveGoal(ctx context.Context, r *run, g *goalState) error {
	return a.swapGoal(ctx, r, g, g)
}

// swapGoal atomically replaces read with g at the chain tip and notifies watchers. Requires r.goalMu.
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
	// The control snapshot is read outside the goal lock, after this write is visible.
	a.aside(func() { a.controlled(r) })
	return nil
}

// goalTurns returns the configured maximum turns per goal.
func goalTurns(settings *config.Config) int {
	return settings.GetInt(agentconfig.GoalsMaxTurns)
}

// goalMeta summarizes turn budget, subgoals, contract, and quality gates.
func goalMeta(g *goalState) string {
	parts := []string{fmt.Sprintf("%d of %d turns used", g.TurnsUsed, g.MaxTurns)}
	if n := len(g.Subgoals); n > 0 {
		parts = append(parts, strs.Count(n, "subgoal"))
	}
	if !g.Contract.empty() {
		parts = append(parts, "completion contract")
	}
	if n := len(g.Gates); n > 0 {
		parts = append(parts, strs.Count(n, "quality gate"))
	}
	return strings.Join(parts, ", ")
}

// goalStatus formats a one-line status header followed by the goal text.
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

// goalProto converts g and its owning session into the protobuf representation.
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
		shown := &agentv1.GoalGate{Command: gate.Command, Attempts: int32(gate.Attempts), MaxRetries: int32(gate.MaxRetries),
			Frozen: slices.Sorted(maps.Keys(gate.Frozen))}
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

// goalShown loads the active or paused goal from the chain tip for client display, or returns nil.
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

// shownGoal returns the protobuf goal for session if active or paused, or nil.
func shownGoal(session *sessionsv1.Session) *agentv1.Goal {
	if g := goalOf(session); g.held() {
		return goalProto(session, g)
	}
	return nil
}

// Goals returns goals across the profile's sessions sorted newest first, optionally including reached and cleared goals.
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

// goalSessions lists sessions matching filter that store a goal key, falling back to a bare listing if unsupported.
func goalSessions(ctx context.Context, store sessions.Store, filter *sessionsv1.Filter) ([]*sessionsv1.Session, error) {
	if found, err := store.Holding(ctx, filter, goalKey); err == nil {
		return found, nil
	}
	listed, _, err := sessions.ListBare(ctx, store, filter)
	return listed, err
}

// goalTreeWait bounds each store query when checking whether a worktree has an active goal.
const goalTreeWait = 2 * time.Second

// goalTrees protects worktrees with active goals from pruning.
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

// GoalTrees returns the worktree registrant that holds worktrees with active goals.
func (a *Agent) GoalTrees() worktrees.Registrant { return goalTrees{a} }

// goalNext holds the kickoff or continuation prompt to queue after a goal mutation, along with the goal's author.
type goalNext struct {
	prompt, display string
	by              tools.Author
}

// errNoGoal is returned when a goal mutation is attempted without an active or paused goal.
var errNoGoal = errors.New("No goal is set. Set a goal with /goal followed by what the agent should achieve.")

// goOn queues the follow-up prompt after a goal change and starts a turn if idle, returning note.
func (a *Agent) goOn(ctx context.Context, r *run, note string, next goalNext) (string, error) {
	if next.prompt == "" {
		return note, nil
	}
	// Check blocks before acquiring the run lock because store reads may happen.
	if err := a.blocked(ctx, r); err != nil {
		return note + "\n\n" + refused(a.speaking(ctx, r), err), nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	item := queued{text: next.prompt, display: next.display, hidden: next.display == "", goal: next.display == ""}
	// Run kickoffs and continuations under the command sender, falling back to the goal's author.
	by, _ := ctx.Value(sentByKey{}).(sentBy)
	item.author = cmp.Or(by.author, next.by)
	if next.display != "" {
		item.admission = a.admit(r, next.prompt, item.byline)
	}
	// Release queued items so pending messages proceed alongside the updated goal.
	r.release()
	r.push(item)
	r.publishQueue()
	if err := a.kick(r); err != nil {
		return "", err
	}
	return note, nil
}

// withGoal executes step under r.goalMu with the loaded goal, or returns the no-goal status.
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

// changeGoal loads the held goal under r.goalMu, applies change, and saves the updated goal.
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
	// Attribute subsequent goal continuations to the most recent chat sender who modified the goal.
	g.By = cmp.Or(tools.AuthorOf(ctx), g.By)
	next.by = cmp.Or(next.by, g.By)
	if err := a.saveGoal(ctx, r, g); err != nil {
		return "", goalNext{}, err
	}
	if g.Status == agentconfig.GoalActive && g.parked() {
		a.watchGoal(r)
	}
	return note, next, nil
}

// dropContinuations removes queued internal goal continuation prompts.
func (r *run) dropContinuations() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queue = slices.DeleteFunc(r.queue, func(q queued) bool { return q.goal })
	r.publishQueue()
}

// pauseGoal pauses the session's active goal and clears any pending continuations.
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

// resumeGoal reactivates a paused goal with a reset turn counter and queues a continuation prompt.
func (a *Agent) resumeGoal(ctx context.Context, r *run) (string, goalNext, error) {
	return a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		g.Status, g.PausedReason, g.TurnsUsed = agentconfig.GoalActive, "", 0
		g.clearWait()
		return fmt.Sprintf("Goal resumed (%d turns remaining): %s", g.MaxTurns, g.Goal), goalNext{prompt: goalPrompt(g), by: g.By}, nil
	})
}

// clearGoal marks the session's goal as cleared and removes pending continuations.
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
	// This keeps GoalCleared records in the store, so /goals all and the Goals RPC still list the cleared goal.
	g.Status, g.PausedReason = agentconfig.GoalCleared, ""
	if err := a.saveGoal(ctx, r, g); err != nil {
		return "", err
	}
	return "Goal cleared.", nil
}

// showGoal formats the full goal summary, completion contract, subgoals, quality gates, and last judge reason.
func (a *Agent) showGoal(r *run, g *goalState) string {
	lines := []string{a.goalStatus(r, g)}
	if !g.Contract.empty() {
		lines = append(lines, "", "**Completion contract**", "", g.Contract.block())
	} else {
		lines = append(lines, "", "No completion contract. Draft one with /goal draft, or add fields such as verify: go test ./...")
	}
	if len(g.Subgoals) > 0 {
		lines = append(lines, "", "**Subgoals**", "", subgoalLines(g.Subgoals, ""))
	}
	if len(g.Gates) > 0 {
		lines = append(lines, "", "**Quality gates**", "", gateLines(g))
	}
	if g.LastReason != "" {
		lines = append(lines, "", "Last judge assessment: "+strs.Sentence(g.LastReason))
	}
	return strings.Join(lines, "\n")
}

// setGoal saves a new goal (with optional contract drafting or preservation of existing subgoals/gates) and returns its kickoff prompt.
func (a *Agent) setGoal(ctx context.Context, r *run, text string, drafting, keep bool) (string, goalNext, error) {
	if strings.TrimSpace(text) == "" {
		return "", goalNext{}, errors.New("Enter what the agent should achieve after /goal.")
	}
	headline, contract := text, goalContract{}
	drafted := false
	if drafting {
		r.waiting("Drafting completion contract...")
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
	g := &goalState{Goal: headline, Status: agentconfig.GoalActive, MaxTurns: goalTurns(a.settings(r)), Created: time.Now(), Contract: contract,
		By: tools.AuthorOf(ctx)}
	if !contract.empty() {
		g.ContractBy = g.By
	}
	if keep && previous.held() {
		g.keep(previous)
	}
	err = a.swapGoal(ctx, r, recorded, g)
	r.goalMu.Unlock()
	if err != nil {
		return "", goalNext{}, err
	}
	r.dropContinuations()
	lines := []string{fmt.Sprintf("Goal set (%d turns max): %s", g.MaxTurns, g.Goal)}
	if previous.held() && previous.Goal != g.Goal {
		lines = append(lines, "", "Replaces previous goal: "+previous.Goal)
	}
	if !g.Contract.empty() {
		lines = append(lines, "", "**Completion contract**", "", g.Contract.block())
	}
	if n := len(g.Subgoals) + len(g.Gates); n > 0 && keep {
		lines = append(lines, "", "Existing subgoals and quality gates were preserved.")
	}
	switch {
	case drafting && drafted:
		lines = append(lines, "", "To edit a field, set the goal again with lines such as verify: go test ./... and review with /goal show.")
	case drafting:
		lines = append(lines, "", "Could not draft a completion contract because the Goal checks model did not respond. The judge will still evaluate the goal after each reply.")
	default:
		lines = append(lines, "", "A judge evaluates progress after each reply. Run /goal status to check progress.")
	}
	return strings.Join(lines, "\n"), goalNext{prompt: kickoff(g.Goal, a.lastUserText(ctx, r)), display: g.Goal, by: g.By}, nil
}

// lastUserText returns the most recent visible user message text in the session.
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

// gateLines formats the numbered list of quality gates and their latest run status.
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
			status = fmt.Sprintf(", failing (exit code %d, attempt %d of %d)", *gate.ExitCode, gate.Attempts, gate.MaxRetries)
		}
		if len(gate.Frozen) > 0 {
			status = " (frozen: " + strings.Join(slices.Sorted(maps.Keys(gate.Frozen)), ", ") + ")" + status
		}
		lines = append(lines, fmt.Sprintf("%d. `%s`%s", i+1, gate.Command, status))
	}
	return strings.Join(lines, "\n")
}

// addGate appends a quality gate command to the session's goal. Every path in freeze is hashed now, where the gate runs, and a later
// change to any of them fails the gate (frozen.go).
func (a *Agent) addGate(ctx context.Context, r *run, command string, freeze []string) (string, error) {
	if command = strings.TrimSpace(command); command == "" {
		return "", errors.New("Enter a command that must pass, such as go test ./...")
	}
	if err := gateAdmits(ctx); err != nil {
		return "", err
	}
	var frozen map[string]string
	if len(freeze) > 0 {
		paths, err := frozenNames(freeze)
		if err != nil {
			return "", err
		}
		if frozen, err = a.frozenDigests(ctx, r, paths, true); err != nil {
			return "", err
		}
	}
	note, _, err := a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		g.Gates = append(g.Gates, goalGate{Command: command, Timeout: int(gateTimeout / time.Second), MaxRetries: gateRetries, Frozen: frozen,
			By: tools.AuthorOf(ctx)})
		said := fmt.Sprintf("Quality gate added: `%s`. It must pass before the goal completes (%d attempts max, %s timeout per run).", command,
			gateRetries, strs.Span(gateTimeout))
		if len(frozen) > 0 {
			said += " Frozen: " + strings.Join(slices.Sorted(maps.Keys(frozen)), ", ") + ". Any change to them fails the gate."
		}
		return said, goalNext{}, nil
	})
	return note, err
}

// removeGate removes the 1-based quality gate at index n.
func (a *Agent) removeGate(ctx context.Context, r *run, n int) (string, error) {
	note, _, err := a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		if n < 1 || n > len(g.Gates) {
			return "", goalNext{}, fmt.Errorf("Gate %d does not exist. %s", n, gateLines(g))
		}
		removed := g.Gates[n-1]
		g.Gates = slices.Delete(g.Gates, n-1, n)
		return "Quality gate removed: `" + removed.Command + "`.", goalNext{}, nil
	})
	return note, err
}

// clearGates removes all quality gates from the session's goal.
func (a *Agent) clearGates(ctx context.Context, r *run) (string, error) {
	note, _, err := a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		n := len(g.Gates)
		g.Gates = nil
		return "Removed " + strs.Count(n, "quality gate") + ".", goalNext{}, nil
	})
	return note, err
}

// addSubgoal appends a completion criterion to the session's goal.
func (a *Agent) addSubgoal(ctx context.Context, r *run, text string) (string, error) {
	if text = strings.TrimSpace(text); text == "" {
		return "", errors.New("Enter the criterion to add.")
	}
	note, _, err := a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		g.SubgoalsBy = append(g.subgoalsBy(), tools.AuthorOf(ctx))
		g.Subgoals = append(g.Subgoals, text)
		return fmt.Sprintf("Subgoal %d added: %s\n\nThe goal will complete only after this is also met.", len(g.Subgoals), text), goalNext{}, nil
	})
	return note, err
}

// removeSubgoal removes the 1-based subgoal at index n.
func (a *Agent) removeSubgoal(ctx context.Context, r *run, n int) (string, error) {
	note, _, err := a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		if n < 1 || n > len(g.Subgoals) {
			return "", goalNext{}, fmt.Errorf("Subgoal %d does not exist. The goal has %s.", n, strs.Count(len(g.Subgoals), "subgoal"))
		}
		removed := g.Subgoals[n-1]
		g.SubgoalsBy = slices.Delete(g.subgoalsBy(), n-1, n)
		g.Subgoals = slices.Delete(g.Subgoals, n-1, n)
		return "Subgoal removed: " + removed, goalNext{}, nil
	})
	return note, err
}

// clearSubgoals removes all subgoals from the session's goal.
func (a *Agent) clearSubgoals(ctx context.Context, r *run) (string, error) {
	note, _, err := a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		n := len(g.Subgoals)
		if n == 0 {
			return "The goal has no subgoals to clear.", goalNext{}, nil
		}
		g.Subgoals, g.SubgoalsBy = nil, nil
		return "Removed " + strs.Count(n, "subgoal") + ".", goalNext{}, nil
	})
	return note, err
}

// onGoal runs a goal mutation for session id, queues any follow-up prompt, and returns the note and updated goal.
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

// onPart runs a goal mutation that does not queue a follow-up prompt.
func (a *Agent) onPart(ctx context.Context, id string, change func(r *run) (string, error)) (string, *agentv1.Goal, error) {
	return a.onGoal(ctx, id, func(r *run) (string, goalNext, error) {
		note, err := change(r)
		return note, goalNext{}, err
	})
}

// readGoal evaluates read against the session's current goal, or returns the no-goal status.
func (a *Agent) readGoal(ctx context.Context, id string, read func(r *run, g *goalState) string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	note, _, err := a.withGoal(ctx, r, func(g *goalState) (string, goalNext, error) { return read(r, g), goalNext{}, nil })
	return note, err
}

// GoalStatus returns a concise status summary for the session's goal.
func (a *Agent) GoalStatus(ctx context.Context, id string) (string, error) {
	return a.readGoal(ctx, id, a.goalStatus)
}

// ShowGoal returns the full goal details including contract, subgoals, gates, and last judge reason.
func (a *Agent) ShowGoal(ctx context.Context, id string) (string, error) {
	return a.readGoal(ctx, id, a.showGoal)
}

// Gates returns the formatted list of quality gates for the session's goal.
func (a *Agent) Gates(ctx context.Context, id string) (string, error) {
	return a.readGoal(ctx, id, func(_ *run, g *goalState) string { return gateLines(g) })
}

// Subgoals returns the status of the session's goal followed by the numbered list of its subgoals.
func (a *Agent) Subgoals(ctx context.Context, id string) (string, error) {
	return a.readGoal(ctx, id, func(r *run, g *goalState) string {
		lines := "The goal has no subgoals. Add a subgoal with /goal add followed by a criterion."
		if len(g.Subgoals) > 0 {
			lines = subgoalLines(g.Subgoals, "")
		}
		return a.goalStatus(r, g) + "\n\n" + lines
	})
}

// Session goal RPC and slash-command mutations.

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

func (a *Agent) AddGate(ctx context.Context, id, command string, freeze []string) (string, *agentv1.Goal, error) {
	return a.onPart(ctx, id, func(r *run) (string, error) { return a.addGate(ctx, r, command, freeze) })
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

// SetGoal sets the session's standing goal and starts work toward it, once per request ID.
func (s *service) SetGoal(ctx context.Context, request *agentv1.SetGoalRequest) (*agentv1.SetGoalResponse, error) {
	return once(ctx, s.agent, &s.keyed.setGoal, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.SetGoalResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			said, goal, err := s.agent.SetGoal(ctx, r.sessionID(), request.GetText(), request.GetDraft(), request.GetKeep())
			if err != nil {
				return nil, refusal(err)
			}
			return &agentv1.SetGoalResponse{Said: said, Goal: goal}, nil
		})
}

func (s *service) PauseGoal(ctx context.Context, request *agentv1.PauseGoalRequest) (*agentv1.PauseGoalResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	said, goal, err := s.agent.PauseGoal(ctx, r.sessionID())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.PauseGoalResponse{Said: said, Goal: goal}, nil
}

// ResumeGoal resumes the session's paused goal and starts work toward it, once per request ID.
func (s *service) ResumeGoal(ctx context.Context, request *agentv1.ResumeGoalRequest) (*agentv1.ResumeGoalResponse, error) {
	return once(ctx, s.agent, &s.keyed.resumeGoal, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.ResumeGoalResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			said, goal, err := s.agent.ResumeGoal(ctx, r.sessionID())
			if err != nil {
				return nil, refusal(err)
			}
			return &agentv1.ResumeGoalResponse{Said: said, Goal: goal}, nil
		})
}

func (s *service) ClearGoal(ctx context.Context, request *agentv1.ClearGoalRequest) (*agentv1.ClearGoalResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	said, err := s.agent.ClearGoal(ctx, r.sessionID())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.ClearGoalResponse{Said: said}, nil
}

// UnwaitGoal wakes the session's parked goal and starts work toward it, once per request ID.
func (s *service) UnwaitGoal(ctx context.Context, request *agentv1.UnwaitGoalRequest) (*agentv1.UnwaitGoalResponse, error) {
	return once(ctx, s.agent, &s.keyed.unwaitGoal, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.UnwaitGoalResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			said, goal, err := s.agent.UnwaitGoal(ctx, r.sessionID())
			if err != nil {
				return nil, refusal(err)
			}
			return &agentv1.UnwaitGoalResponse{Said: said, Goal: goal}, nil
		})
}

// AddSubgoal adds a criterion to the session's goal, once per request ID.
func (s *service) AddSubgoal(ctx context.Context, request *agentv1.AddSubgoalRequest) (*agentv1.AddSubgoalResponse, error) {
	return once(ctx, s.agent, &s.keyed.addSubgoal, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.AddSubgoalResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			said, goal, err := s.agent.AddSubgoal(ctx, r.sessionID(), request.GetText())
			if err != nil {
				return nil, refusal(err)
			}
			return &agentv1.AddSubgoalResponse{Said: said, Goal: goal}, nil
		})
}

// RemoveSubgoal removes the criterion at a place of the session's goal, once per request ID.
func (s *service) RemoveSubgoal(ctx context.Context, request *agentv1.RemoveSubgoalRequest) (*agentv1.RemoveSubgoalResponse, error) {
	return once(ctx, s.agent, &s.keyed.removeSubgoal, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.RemoveSubgoalResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			said, goal, err := s.agent.RemoveSubgoal(ctx, r.sessionID(), int(request.GetIndex()))
			if err != nil {
				return nil, refusal(err)
			}
			return &agentv1.RemoveSubgoalResponse{Said: said, Goal: goal}, nil
		})
}

func (s *service) ClearSubgoals(ctx context.Context, request *agentv1.ClearSubgoalsRequest) (*agentv1.ClearSubgoalsResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	said, goal, err := s.agent.ClearSubgoals(ctx, r.sessionID())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.ClearSubgoalsResponse{Said: said, Goal: goal}, nil
}

// AddGate adds a quality gate to the session's goal, once per request ID.
func (s *service) AddGate(ctx context.Context, request *agentv1.AddGateRequest) (*agentv1.AddGateResponse, error) {
	return once(ctx, s.agent, &s.keyed.addGate, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.AddGateResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			said, goal, err := s.agent.AddGate(ctx, r.sessionID(), request.GetCommand(), request.GetFreeze())
			if err != nil {
				return nil, refusal(err)
			}
			return &agentv1.AddGateResponse{Said: said, Goal: goal}, nil
		})
}

// RemoveGate removes the quality gate at a place of the session's goal, once per request ID.
func (s *service) RemoveGate(ctx context.Context, request *agentv1.RemoveGateRequest) (*agentv1.RemoveGateResponse, error) {
	return once(ctx, s.agent, &s.keyed.removeGate, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.RemoveGateResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			said, goal, err := s.agent.RemoveGate(ctx, r.sessionID(), int(request.GetIndex()))
			if err != nil {
				return nil, refusal(err)
			}
			return &agentv1.RemoveGateResponse{Said: said, Goal: goal}, nil
		})
}

func (s *service) ClearGates(ctx context.Context, request *agentv1.ClearGatesRequest) (*agentv1.ClearGatesResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	said, goal, err := s.agent.ClearGates(ctx, r.sessionID())
	if err != nil {
		return nil, refusal(err)
	}
	return &agentv1.ClearGatesResponse{Said: said, Goal: goal}, nil
}
