package board

import "slices"

// Column represents a board column status and display label.
type Column struct {
	Key, Label string
}

// Columns lists board columns in display order.
var Columns = []Column{{Triage, "Triage"}, {Todo, "Todo"}, {Scheduled, "Scheduled"}, {Ready, "Ready"}, {Running, "Running"},
	{Blocked, "Blocked"}, {Review, "Review"}, {Done, "Done"}}

// Move defines a valid status transition, target column, description, allowed source statuses, and prompt flag.
type Move struct {
	Verb, To, About string
	From            []string
	Asks            bool
}

// Moves lists all user-accessible status transitions in display order.
var Moves = []Move{
	{Verb: "specify", To: Todo, About: "written up by the helper model, then ready when unblocked", From: []string{Triage}},
	{Verb: "promote", To: Ready, About: "ready for a worker to pick up", From: []string{Todo, Blocked}},
	{Verb: "unblock", To: Ready, About: "back to work", From: []string{Blocked, Scheduled}},
	{Verb: "request-review", To: Review, About: "done, waiting for a review", From: []string{Ready, Running}},
	{Verb: "reopen-review", To: Ready, About: "back for changes", From: []string{Review}},
	{Verb: "block", To: Blocked, About: "waiting on a person", From: []string{Ready, Running}, Asks: true},
	{Verb: "schedule", To: Scheduled, About: "waiting on a time", From: []string{Todo, Ready, Running, Blocked}, Asks: true},
	{Verb: "complete", To: Done, About: "done", From: []string{Ready, Running, Blocked, Review}, Asks: true},
	{Verb: "reopen", To: Ready, About: "back to work", From: []string{Done, Archived}},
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
