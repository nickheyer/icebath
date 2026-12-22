package board

import "slices"

// Column represents a board column status and display label.
type Column struct {
	Key, Label string
}

// Columns lists board columns in display order.
var Columns = []Column{{Triage, "Triage"}, {Todo, "Todo"}, {Scheduled, "Scheduled"}, {Ready, "Ready"}, {Running, "Running"},
	{Blocked, "Blocked"}, {Review, "Review"}, {Done, "Done"}}

// Choice is one value a move field takes, with its label and meaning.
type Choice struct {
	Value, Title, About string
}

// Kinds lists the reasons a blocked task waits on, as the block move offers them.
var Kinds = []Choice{{Value: NeedsInput, Title: "Input", About: "A user's answer"},
	{Value: Dependency, Title: "Dependency", About: "Another task"},
	{Value: Capability, Title: "Capability", About: "An agent able to do it"},
	{Value: Transient, Title: "Retry", About: "A failure that may pass"}}

// Move defines a manual status transition: its verb, target column, effect, the statuses it leaves, and the fields its request takes.
type Move struct {
	Verb, To, About string
	From            []string
	// Whether the move takes a reason, the label of that field, and whether the reason is required.
	Asks   bool
	Reason string
	Needs  bool
	// Whether the move takes a wake time.
	Until bool
	// Block kinds the move takes, empty when it takes none.
	Kinds []Choice
	// Whether the move takes a reviewer profile, a result, and JSON metadata.
	Reviewer, Result, Metadata bool
	// Whether the move can be checked without changing the task.
	DryRun bool
}

// Moves lists all user-accessible status transitions in display order.
var Moves = []Move{
	{Verb: "specify", To: Todo, About: "written up by the helper model, then ready when unblocked", From: []string{Triage}},
	{Verb: "promote", To: Ready, About: "ready for a worker to pick up", From: []string{Todo, Blocked}, Asks: true, Reason: "Why",
		DryRun: true},
	{Verb: "unblock", To: Ready, About: "back to work", From: []string{Blocked, Scheduled}, Asks: true, Reason: "Answer"},
	{Verb: "request-review", To: Review, About: "done, waiting for a review", From: []string{Ready, Running}, Asks: true,
		Reason: "Summary", Reviewer: true, Metadata: true},
	{Verb: "request-changes", To: Ready, About: "back to its implementer with the changes the review asks for", From: []string{Running},
		Asks: true, Reason: "Changes", Needs: true},
	{Verb: "reopen-review", To: Ready, About: "back for changes", From: []string{Review}, Asks: true, Reason: "Changes"},
	{Verb: "block", To: Blocked, About: "waiting on a person", From: []string{Ready, Running}, Asks: true, Reason: "Why", Kinds: Kinds},
	{Verb: "schedule", To: Scheduled, About: "waiting on a time", From: []string{Todo, Ready, Running, Blocked}, Asks: true, Reason: "Why",
		Until: true},
	{Verb: "complete", To: Done, About: "done", From: []string{Ready, Running, Blocked, Review}, Asks: true, Reason: "Resolution",
		Result: true, Metadata: true},
	{Verb: "reopen", To: Ready, About: "back to work", From: []string{Done, Archived}, Asks: true, Reason: "Why"},
	{Verb: "archive", To: Archived, About: "off the board (it can be reopened)",
		From: []string{Triage, Todo, Scheduled, Ready, Running, Blocked, Review, Done}},
}

// MovesFrom returns all transitions valid from status.
func MovesFrom(status string) []Move {
	var moves []Move
	for _, move := range Moves {
		if slices.Contains(move.From, status) {
			moves = append(moves, move)
		}
	}
	return moves
}

// MovesOf returns the transitions valid for task: those of its status, and for a blocked task that holds no block kind and no open run,
// the block move, which records what the task waits on while it stays blocked, as Block does.
func MovesOf(task Task) []Move {
	unclassified := task.Status == Blocked && task.BlockKind == "" && task.Run == 0
	var moves []Move
	for _, move := range Moves {
		switch {
		case slices.Contains(move.From, task.Status):
			moves = append(moves, move)
		case move.Verb == "block" && unclassified:
			move.About, move.From = "what it waits on recorded, staying blocked", []string{Blocked}
			moves = append(moves, move)
		}
	}
	return moves
}

// Allowed returns the moves a task can take now (MovesOf): promote and complete wait while open parents remain, and request-changes
// needs a running review attempt (lane is the lane of the task's open run).
func Allowed(task Task, parents int, lane string) []Move {
	var moves []Move
	for _, move := range MovesOf(task) {
		switch {
		case parents > 0 && (move.Verb == "promote" || move.Verb == "complete"):
		case move.Verb == "request-changes" && lane != Review:
		default:
			moves = append(moves, move)
		}
	}
	return moves
}

// Taking returns the move named verb among moves, and whether it is there.
func Taking(moves []Move, verb string) (Move, bool) {
	at := slices.IndexFunc(moves, func(move Move) bool { return move.Verb == verb })
	if at < 0 {
		return Move{}, false
	}
	return moves[at], true
}
