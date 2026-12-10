package provider

import "context"

// Session exposes session callbacks for providers that execute turns autonomously (such as running commands or editing files).
type Session struct {
	// Folder is the working directory for the session.
	Folder string
	// Command checks whether command may run in cwd (defaulting to Folder), reporting whether the user was prompted.
	Command func(ctx context.Context, command, cwd string) (bool, error)
	// Approve requests permission for action using session approval rules, returning nil if approved.
	Approve func(ctx context.Context, action Action) error
	// Ask prompts the user with questions and returns selected answers by question ID.
	Ask func(ctx context.Context, questions []Question) (map[string][]string, error)
	// Guidance drains and persists any queued user guidance messages since the last check.
	Guidance func(ctx context.Context) ([]string, error)
}

// Action describes a pending provider operation requiring user approval.
type Action struct {
	// Key is the identifier used to remember approval decisions (defaults to Description).
	Key string
	// Description summarizes the action for the user.
	Description string
	// Target shows the command or target path for the pending action.
	Target string
	// Edits lists proposed file diffs for preview.
	Edits []Edit
}

// Edit represents a file content change (nil Before indicates creation, and nil After indicates deletion).
type Edit struct {
	Path          string
	Before, After *string
}

// Question represents an interactive prompt from a provider to the user.
type Question struct {
	// ID uniquely identifies the question within a batch.
	ID string
	// Header is a short heading, and Text is the prompt text.
	Header, Text string
	// Choices lists selectable options, or empty for free-text input.
	Choices []string
	// Many allows selecting multiple choices.
	Many bool
	// Secret masks user input and hides it from transcripts.
	Secret bool
}
