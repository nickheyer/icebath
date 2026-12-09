package sessions

import (
	"context"
	"fmt"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Transcripts reads and writes session messages.
type Transcripts interface {
	Messages(ctx context.Context, id string, view View) ([]*sessionsv1.Message, error)
	// Append stores the messages at the end of a session that this process runs and gives each message its id, time, uid and version, each
	// tool call its uid, and a tool result the uid of the call it answers.
	Append(ctx context.Context, id string, messages ...*sessionsv1.Message) error
	// Rewind takes back the user message and everything after it in a session that this process runs, and returns how many messages it
	// removed. A session a summary ended refuses with *fault.CompressionClosed, another holder's live summary lock with
	// fault.CompressionInProgress and a live turn lease on its conversation with fault.TurnLeaseLost, and an expired lock or lease is removed.
	Rewind(ctx context.Context, id string, message int64) (int, error)
	// Note stores a notice that the session this process runs showed its windows outside its messages, placed after the message with the
	// given id, or before every message for 0, so a window that opens the session later shows it in the same place.
	Note(ctx context.Context, id string, after int64, text string) error
	// Notes returns the notices stored for the session, oldest first.
	Notes(ctx context.Context, id string) ([]Note, error)
	// Retract replaces the stored content for the messages that a user sent to the session under the platform message id, and for every
	// copy that a branch or a compaction made. Their text becomes text and the store drops everything else they carried. Reworded maps
	// quoted lines in other user messages to their replacements, for example the line that a group chat showed for a message. Retract
	// returns the changed messages in their current state, or nil when the session has no such message.
	Retract(ctx context.Context, id, platform, text string, reworded map[string]string) ([]*sessionsv1.Message, error)
	Around(ctx context.Context, id string, message int64, window, bookend int, roles []sessionsv1.Role) (Window, error)
	// Prompts returns the messages that the user sent, newest first.
	Prompts(ctx context.Context, id string, limit int) ([]*sessionsv1.Prompt, error)
	Search(ctx context.Context, search *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, error)
	// Indexing returns the active search index rebuild, or nil when the index is complete. Until the rebuild finishes, searches scan the
	// messages that it has not reached.
	Indexing(ctx context.Context) (*sessionsv1.Indexing, error)
	// Locate returns the session that contains the message, and the message itself, also when it was rewound or folded away by
	// compaction. It returns ErrNotFound when no message has that id.
	Locate(ctx context.Context, message int64) (string, *sessionsv1.Message, error)
	Export(ctx context.Context, export *sessionsv1.ExportRequest) ([]*sessionsv1.Transcript, error)
	// Import stores the transcripts. A transcript without a profile goes to the given profile.
	Import(ctx context.Context, profile string, transcripts []*sessionsv1.Transcript) (*sessionsv1.ImportResponse, error)
	// Shown counts the session messages that Messages reads for Display. It returns 0 when no session has the id.
	Shown(ctx context.Context, id string) (int, error)
	// TranscriptMark returns how many messages the session stores, rewound and folded messages included, the highest message id or 0 when
	// the session has no messages, and a revision that every in-place edit to a message moves. Within one database the three values stay
	// the same only while the messages stay the same: a new message gets an id past every id that the database gave before, a removed
	// message lowers the count, and an edit moves the revision. It returns ErrNotFound when no session has the id.
	TranscriptMark(ctx context.Context, id string) (count, last, revision int64, err error)
	// Heads returns, for each given session, the highest message id in that session, rewound and folded messages included. The map
	// leaves out a session without messages and an id without a session.
	Heads(ctx context.Context, ids []string) (map[string]int64, error)
}

// Prompts keeps the session system prompts so that a provider prompt cache can reuse them from run to run.
type Prompts interface {
	SystemPrompt(ctx context.Context, id string) (string, error)
	SetSystemPrompt(ctx context.Context, id, prompt string, tools []string) error
	// PromptEpoch returns a counter that goes up each time the session prompt, or every prompt in its profile, must be built again.
	PromptEpoch(ctx context.Context, id string) (int64, error)
	// RefreshPrompts asks the session to build its prompt again. It returns 1 when the session has a stored prompt and 0 when it has no
	// stored prompt, and the refresh count the request raised.
	RefreshPrompts(ctx context.Context, id string) (held, epoch int64, err error)
	// RefreshProfile asks every session in the profile to build its prompt again and returns how many sessions have a stored prompt and the
	// refresh count the request raised.
	RefreshProfile(ctx context.Context, profile string) (held, epoch int64, err error)
	// RepairPrompts finds stored prompts without the guidance texts that expected returns for their tools, and clears those prompts on
	// apply. It checks the session that the request sets, otherwise every session in the profile that the request sets, otherwise every
	// session.
	RepairPrompts(ctx context.Context, request *sessionsv1.RepairPromptsRequest, expected func(tools []string) []string) (*sessionsv1.RepairPromptsResponse, error)
}

// View selects which session messages a read returns.
type View int

const (
	// Only the active messages, which the model receives
	Model View = iota
	// The messages the user sees: for each message the one row the shown-row rule picks, in the order of the place where the session first
	// stored the message
	Display
	// Every message, rewound ones too
	All
)

// Window lists the messages around one session message.
type Window struct {
	Messages      []*sessionsv1.Message
	Before, After int
	// Session messages before and after the window, when requested. Start ends with the message nearest the window, and End begins with
	// the message nearest the window
	Start, End []*sessionsv1.Message
}

// Note is a line that a session showed its windows outside its messages, such as a refusal or a command's answer. After is the last
// message id shown before it, 0 when it came before every message.
type Note struct {
	After int64
	Text  string
}

// ShownCount returns the number of session messages that a user sees, which Messages reads with the Display view.
func ShownCount(ctx context.Context, store Store, id string) (int, error) {
	return store.Shown(ctx, id)
}

// TooLong refuses to reload a session whose resume lineage has more messages than the resume limit. It returns a *ResumeTooLarge with
// the scope ScopeLineage.
func TooLong(count, limit int64) error {
	return &ResumeTooLarge{Count: count, Limit: limit, Scope: ScopeLineage}
}

// TooLarge refuses to export a session in memory when the session has more messages than the export limit. Count is the number of
// messages the session has to export, and the refusal is a *fault.ExportTooLarge.
func TooLarge(id string, count, limit int64) error {
	return &fault.ExportTooLarge{Session: id, Count: count, Limit: limit}
}

// ResumeTooLarge refuses to reload a session that has more messages than the resume limit. errors.Is matches it against
// fault.ErrPersistence, and its service error has the failed precondition code.
type ResumeTooLarge struct {
	// Count is the number of messages in the session, and Limit is the resume limit
	Count, Limit int64
	// Scope names what was counted: ScopeTip for the active messages of the session alone, ScopeLineage for the messages a display of its
	// resume lineage shows
	Scope string
}

// The scopes a resume count covers, as ResumeTooLarge names them
const (
	ScopeTip     = "in its tip segment"
	ScopeLineage = "across its lineage"
)

func (e *ResumeTooLarge) Error() string {
	return fmt.Sprintf("This session has %s messages, more than the %s that can be reopened safely. Start a new session and keep a copy "+
		"with Export in /storage, or raise Reopen limit there.", strs.Number(float64(e.Count)), strs.Number(float64(e.Limit)))
}

// Is reports whether target is fault.ErrPersistence.
func (e *ResumeTooLarge) Is(target error) bool { return fault.ErrPersistence.Is(target) }

// Cause returns the unknown bucket, because the session size is not a storage failure.
func (e *ResumeTooLarge) Cause() fault.Cause { return fault.CauseUnknown }

// Unwrap returns the refusal as a connect error with the failed precondition code.
func (e *ResumeTooLarge) Unwrap() error {
	return connect.NewError(connect.CodeFailedPrecondition, e.Error())
}
