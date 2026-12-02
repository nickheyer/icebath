package board

import "slices"

// A column of the board
type Column struct {
	Key, Label string
}

// The columns in board order
var Columns = []Column{{Triage, "Triage"}, {Todo, "Todo"}, {Scheduled, "Scheduled"}, {Ready, "Ready"}, {Running, "Running"},
	{Blocked, "Blocked"}, {Review, "Review"}, {Done, "Done"}}

// A move a person makes: the verb, the column it leads to, what it means, the statuses it is made from, and whether it asks something
// first, such as why or what was done
type Move struct {
	Verb, To, About string
	From            []string
	Asks            bool
}

// Every move, in the order the screen offers them
var Moves = []Move{
	{Verb: "specify", To: Todo, About: "written up by the helper model, then ready when nothing waits", From: []string{Triage}},
	{Verb: "promote", To: Ready, About: "ready for a worker to pick up", From: []string{Todo, Blocked}},
	{Verb: "unblock", To: Ready, About: "back to work", From: []string{Blocked, Scheduled}},
	{Verb: "request-review", To: Review, About: "done, waiting for a review", From: []string{Ready, Running}},
	{Verb: "reopen-review", To: Ready, About: "back for changes", From: []string{Review}},
	{Verb: "block", To: Blocked, About: "waiting on a person", From: []string{Ready, Running}, Asks: true},
	{Verb: "schedule", To: Scheduled, About: "waiting on a time", From: []string{Todo, Ready, Running, Blocked}, Asks: true},
	{Verb: "complete", To: Done, About: "done", From: []string{Ready, Running, Blocked, Review}, Asks: true},
	{Verb: "reopen", To: Ready, About: "back to work", From: []string{Done, Archived}},
	{Verb: "archive", To: Archived, About: "off the board; it can be reopened",
		From: []string{Triage, Todo, Scheduled, Ready, Running, Blocked, Review, Done}},
}

// Moves a task of the status can make
func MovesFrom(status string) []Move {
	var moves []Move
	for _, move := range Moves {
		if slices.Contains(move.From, status) {
			moves = append(moves, move)
		}
	}
	return moves
}
