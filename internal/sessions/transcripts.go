package sessions

import (
	"context"
	"fmt"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Transcripts reads and writes session messages.
type Transcripts interface {
	Messages(ctx context.Context, id string, view View) ([]*sessionsv1.Message, error)
	// Append appends messages to an owned session, assigning row IDs, timestamps, UIDs, versions, tool-call UIDs, and paired result UIDs.
	Append(ctx context.Context, id string, messages ...*sessionsv1.Message) error
	// Rewind removes message and all subsequent messages in an owned session, returning the removed count. Refuses compression-ended
	// sessions (*fault.CompressionClosed), active foreign summary locks (fault.CompressionInProgress), and turn leases
	// (fault.TurnLeaseLost) while deleting expired locks and leases.
	Rewind(ctx context.Context, id string, message int64) (int, error)
	// Note records a non-message notice positioned after message ID after (or before all messages if 0) for subsequent session opens.
	Note(ctx context.Context, id string, after int64, text string) error
	// Notes returns all notices stored for id, oldest first.
	Notes(ctx context.Context, id string) ([]Note, error)
	// Retract replaces stored content for user messages matching platform ID across id and its branches/compactions, updating quoted
	// lines via reworded and returning modified messages.
	Retract(ctx context.Context, id, platform, text string, reworded map[string]string) ([]*sessionsv1.Message, error)
	Around(ctx context.Context, id string, message int64, window, bookend int, roles []sessionsv1.Role) (Window, error)
	// Prompts returns user messages in id, newest first.
	Prompts(ctx context.Context, id string, limit int) ([]*sessionsv1.Prompt, error)
	Search(ctx context.Context, search *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, error)
	// Indexing returns active search index rebuild progress, or nil when indexing is complete.
	Indexing(ctx context.Context) (*sessionsv1.Indexing, error)
	// Locate returns the owning session ID and message for message ID (including rewound or compacted rows), or ErrNotFound.
	Locate(ctx context.Context, message int64) (string, *sessionsv1.Message, error)
	Export(ctx context.Context, export *sessionsv1.ExportRequest) ([]*sessionsv1.Transcript, error)
	// Import stores transcripts, assigning profile when a transcript omits its profile.
	Import(ctx context.Context, profile string, transcripts []*sessionsv1.Transcript) (*sessionsv1.ImportResponse, error)
	// Shown returns the number of Display-view messages in id, or 0 if not found.
	Shown(ctx context.Context, id string) (int, error)
	// TranscriptMark returns total stored count, highest message ID (0 if empty), and edit revision for id, or ErrNotFound.
	TranscriptMark(ctx context.Context, id string) (count, last, revision int64, err error)
	// Heads maps each existing session ID in ids with messages to its highest stored message ID.
	Heads(ctx context.Context, ids []string) (map[string]int64, error)
}

// Prompts manages cached session system prompts and invalidation counters.
type Prompts interface {
	SystemPrompt(ctx context.Context, id string) (string, error)
	SetSystemPrompt(ctx context.Context, id, prompt string, tools []string) error
	// PromptEpoch returns the invalidation counter incremented whenever a session or profile prompt must be rebuilt.
	PromptEpoch(ctx context.Context, id string) (int64, error)
	// RefreshPrompts invalidates id's cached prompt, returning (1 if stored else 0, new epoch).
	RefreshPrompts(ctx context.Context, id string) (held, epoch int64, err error)
	// RefreshProfile invalidates all cached prompts in profile, returning (stored count, new epoch).
	RefreshProfile(ctx context.Context, profile string) (held, epoch int64, err error)
	// RepairPrompts finds cached prompts missing required tool guidance from expected and clears them when Apply is set.
	RepairPrompts(ctx context.Context, request *sessionsv1.RepairPromptsRequest, expected func(tools []string) []string) (*sessionsv1.RepairPromptsResponse, error)
}

// View selects which transcript rows a read returns.
type View int

const (
	// Model returns only active rows sent to the model.
	Model View = iota
	// Display returns user-visible rows deduplicated per message UID and ordered by initial slot.
	Display
	// All returns all stored rows, including rewound rows.
	All
)

// Window holds messages surrounding a target message plus optional start/end context bookends.
type Window struct {
	Messages      []*sessionsv1.Message
	Before, After int
	// Start ends with the earliest message before window, and End begins with the earliest message after window.
	Start, End []*sessionsv1.Message
}

// Note represents a non-message notice anchored after message ID After (0 if before all messages).
type Note struct {
	After int64
	Text  string
}

// ShownCount returns the Display-view message count for session id.
func ShownCount(ctx context.Context, store Store, id string) (int, error) {
	return store.Shown(ctx, id)
}

// TooLong returns a *ResumeTooLarge error with ScopeLineage.
func TooLong(count, limit int64) error {
	return &ResumeTooLarge{Count: count, Limit: limit, Scope: ScopeLineage}
}

// TooLarge returns a *fault.ExportTooLarge error for session id.
func TooLarge(id string, count, limit int64) error {
	return &fault.ExportTooLarge{Session: id, Count: count, Limit: limit}
}

// ResumeTooLarge indicates a session exceeds the safe message limit for reopening. It matches fault.ErrPersistence.
type ResumeTooLarge struct {
	Count, Limit int64
	// Scope indicates whether Count covers ScopeTip or ScopeLineage.
	Scope string
}

// ResumeTooLarge scope descriptions.
const (
	ScopeTip     = "in its tip segment"
	ScopeLineage = "across its lineage"
)

func (e *ResumeTooLarge) Error() string {
	return fmt.Sprintf("This session has %s messages, exceeding the %s safe reopen limit. Start a new session and export this one in "+
		"/storage, or raise Reopen limit there.", strs.Number(float64(e.Count)), strs.Number(float64(e.Limit)))
}

// Is reports whether target is fault.ErrPersistence.
func (e *ResumeTooLarge) Is(target error) bool { return fault.ErrPersistence.Is(target) }

// Cause returns fault.CauseUnknown.
func (e *ResumeTooLarge) Cause() fault.Cause { return fault.CauseUnknown }

// Unwrap returns a Connect failed-precondition error.
func (e *ResumeTooLarge) Unwrap() error {
	return connect.NewError(connect.CodeFailedPrecondition, e.Error())
}
