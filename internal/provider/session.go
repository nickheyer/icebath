package provider

import "context"

// What the session of a request does for a provider that runs a turn of its own, such as an agent program that runs commands and changes
// files itself: its asks go through the session as the agent's own steps would, its approvals deciding and its questions waiting for the
// person, and the guidance the user sends while the reply runs reaches it as it comes
type Session struct {
	// Folder the session works in
	Folder string
	// Whether the command may run from the folder, the session's when empty, as the session's rules and approvals decide before the
	// agent's own commands: whether the user was asked, and nil when it may run, otherwise the refusal as the model reads it
	Command func(ctx context.Context, command, cwd string) (bool, error)
	// Whether the action may go ahead, asked through the session's approvals unless an answer of theirs or the session's mode settles it:
	// nil when it may, otherwise the refusal as the model reads it
	Approve func(ctx context.Context, action Action) error
	// The user's answers to the questions by the id of each, an error when nobody can answer them here
	Ask func(ctx context.Context, questions []Question) (map[string][]string, error)
	// Guidance the user sent since it was last asked, each text as the model reads it, stored in the session as it is handed over; none
	// when none waits
	Guidance func(ctx context.Context) ([]string, error)
}

// An action a provider asks the user's leave for
type Action struct {
	// Name the answer is remembered under, for the session or always. The description when empty
	Key string
	// What it is, as the user reads it
	Description string
	// What would run or change, as shown to the user
	Target string
	// Changes to files the action makes, which a surface that draws changes shows as such
	Edits []Edit
}

// One change to a file an action makes: what the file holds before, nil for one that is not there, and what it would hold, nil for one
// that goes
type Edit struct {
	Path          string
	Before, After *string
}

// A question a provider asks the user
type Question struct {
	// Stable within the set, the key of its answer
	ID string
	// Short heading of the question, and the question itself
	Header, Text string
	// Choices to pick from, none for an open question that takes typed text
	Choices []string
	// Any number of the choices may be picked
	Many bool
	// The answer is a secret, such as a password: masked as it is typed and never shown again
	Secret bool
}
