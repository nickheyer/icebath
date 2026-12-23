package sessions

import (
	"context"
	"encoding/json"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Lifecycle manages session creation, closure, reopening, titles, and model configuration.
// Writes to sessions owned by another live process fail with *Elsewhere unless documented otherwise.
type Lifecycle interface {
	// CreateExclusive atomically creates a bare session (and optional system prompt) if its ID is unused and not retired, sanitizing and storing title as a user title.
	// Returns *fault.Conflict for existing IDs, *fault.Retired for deleted IDs, and *TitleConflict for duplicate titles.
	CreateExclusive(ctx context.Context, session *sessionsv1.Session, prompt string) (*sessionsv1.Session, error)
	// DiscardUnadmitted removes an unadmitted session without retiring its ID, or delegates to Delete if it has admissions or worker executions.
	DiscardUnadmitted(ctx context.Context, id string) ([]string, error)
	// Promote closes an open session with reason (defaulting to EndReset) and advances its chat conversation generation.
	Promote(ctx context.Context, id, reason string) (bool, error)
	// ReopenClosed clears an intentional non-boundary, non-compression close reason via compare-and-swap if no continuation exists, bounded by patience.
	ReopenClosed(ctx context.Context, id, provenance string, patience time.Duration) (string, bool, error)
	// RetireQueued marks active queued-prompt user messages as retired from the model view without deleting them or ending the session.
	RetireQueued(ctx context.Context, id string) (int, error)
	// Unarchive clears automatic idle-sweep archiving on a resumed conversation while preserving manual archives.
	Unarchive(ctx context.Context, id string) (bool, error)

	// SetTitleSource updates a session's title source (TitleDerived, TitleLLM, or TitleUser) without changing the title text.
	SetTitleSource(ctx context.Context, id, source string) (bool, error)
	// RetitleBotChat replaces the placeholder BotChat title with a user title and unhides the session if it still has BotChat.
	RetitleBotChat(ctx context.Context, id, title string) (bool, error)
	// TitleHolder returns the ID of another session in profile with the exact title, or "" if none exists.
	TitleHolder(ctx context.Context, profile, title, excluding string) (string, error)

	// ReplaceConfig replaces the session's model_config map and optionally updates its model.
	ReplaceConfig(ctx context.Context, id string, config map[string]any, model string) error
	// PatchAtTip merges patch keys into the compression chain tip's model_config (nil removes keys), resolving the tip per key.
	PatchAtTip(ctx context.Context, id string, patch map[string]any) (string, error)
	// UpdateAtTip atomically transforms a single model_config key at the compression chain tip using edit (which must be pure for retries).
	UpdateAtTip(ctx context.Context, id, key string, edit func(current json.RawMessage) (any, error)) (string, error)
	// ConfigValue returns the raw JSON value stored under key in the session's model_config, or nil if unset.
	ConfigValue(ctx context.Context, id, key string) (json.RawMessage, error)
	// Keyed returns all session IDs in profile (or all profiles if empty) that have key set in model_config, newest first.
	Keyed(ctx context.Context, profile, key string) ([]string, error)
	// RecentKeyed returns up to limit non-compressed session IDs with key set in model_config, newest first.
	RecentKeyed(ctx context.Context, profile, key string, limit int) ([]string, error)
	// SetModel updates the session's model and route (recording ChosenRouteKey when provider is set) and clears ModelLockKey.
	SetModel(ctx context.Context, id string, route Route) error
	// SetLock stores lock under ModelLockKey with Updated set to the current Unix timestamp, updating the session model if set.
	SetLock(ctx context.Context, id string, lock RuntimeLock) error
	// PinTools stores or clears exact tool definitions bytes for prompt-cache stability.
	PinTools(ctx context.Context, id string, tools json.RawMessage) error
	// PinnedTools returns the pinned tool definitions JSON, or nil if unset.
	PinnedTools(ctx context.Context, id string) (json.RawMessage, error)
	// SetDirectory updates the session working directory and increments its git generation.
	SetDirectory(ctx context.Context, id, dir, branch, root string, replace bool) (int64, error)
	// PublishGit writes non-empty git branch and root if the session's directory and git generation still match.
	PublishGit(ctx context.Context, id, dir string, generation int64, branch, root string) (bool, error)
}

// ModelLockKey and ChosenRouteKey are model_config keys for RuntimeLock and Route JSON objects.
const (
	ModelLockKey   = "_model_lock"
	ChosenRouteKey = "_route"
)

// Route stores a session's model and provider routing fields verbatim from settings.
type Route struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
	BaseURL  string `json:"base_url"`
	Mode     string `json:"api_mode"`
}

// RuntimeLock stores a client-enforced model lock in model_config.
type RuntimeLock struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
	// Options contains model options such as reasoning effort.
	Options map[string]any `json:"model_options"`
	// Source identifies what selected the route (e.g., model picker).
	Source string `json:"route_source"`
	// Confirmed prioritizes the locked model over fallback billing models on resume.
	Confirmed bool `json:"confirmed"`
	// Updated is the Unix timestamp in seconds set by SetLock.
	Updated float64 `json:"updated_at"`
}

// TitleConflict indicates another session in the profile already uses the requested title.
type TitleConflict struct {
	// Title is the conflicting title and Holder is the owning session ID.
	Title, Holder string
}

func (e *TitleConflict) Error() string {
	return "The session " + e.Holder + " already has the title " + e.Title + ". Pick another title."
}

// Is reports whether target is fault.ErrConflict or an ancestor.
func (e *TitleConflict) Is(target error) bool { return fault.ErrConflict.Is(target) }

// Cause returns fault.CauseUnknown because title conflicts are not storage errors.
func (e *TitleConflict) Cause() fault.Cause { return fault.CauseUnknown }

// Unwrap returns a Connect error with CodeAlreadyExists.
func (e *TitleConflict) Unwrap() error {
	return connect.NewError(connect.CodeAlreadyExists, e.Error())
}

// BotChatLocked indicates a hidden bot session cannot be renamed because the bot looks it up by title.
type BotChatLocked struct {
	Session string
}

func (e *BotChatLocked) Error() string {
	return "This is a bot's Bot Session, which the bot finds by its name, so it can't be renamed. Make a new bot to start fresh."
}

// Is reports whether target is fault.ErrConflict or an ancestor.
func (e *BotChatLocked) Is(target error) bool { return fault.ErrConflict.Is(target) }

// Cause returns fault.CauseUnknown because bot chat locks are domain rules, not storage errors.
func (e *BotChatLocked) Cause() fault.Cause { return fault.CauseUnknown }

// Unwrap returns a Connect error with CodeFailedPrecondition.
func (e *BotChatLocked) Unwrap() error {
	return connect.NewError(connect.CodeFailedPrecondition, e.Error())
}
