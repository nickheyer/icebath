package sessions

import (
	"context"
	"encoding/json"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Lifecycle makes, ends, reopens and titles session records and keeps their model settings, beside what Records does. A write to a session
// that another live process runs fails with *Elsewhere, as for Records, unless the verb says otherwise.
type Lifecycle interface {
	// CreateExclusive makes a bare session with the record's id, profile, source, surface, model, model settings and title, and the
	// system prompt when prompt is set, only when no session has the id and no delete retired it, in one write, and returns the stored
	// record. An id that a session has is refused with a *fault.Conflict on that session, an id a delete retired with a *fault.Retired
	// whose reason is session_deleted, and a title another session in the profile holds with a *TitleConflict; each refusal keeps
	// nothing. A title is sanitized with SanitizeTitle, whose refusal of a long title comes back as it is, and is stored as a user title,
	// so no automatic title replaces it.
	CreateExclusive(ctx context.Context, session *sessionsv1.Session, prompt string) (*sessionsv1.Session, error)
	// DiscardUnadmitted removes a session that no input was admitted to and no worker execution ran for, with its messages, without
	// retiring its id, so the id can be created again, and returns the id. A session with an admission or a worker execution is deleted
	// with Delete instead, which retires its ids, and every id that Delete removed is returned. Both fire the delete hooks for the removed
	// ids. A session the store does not have removes nothing and gives an empty list.
	DiscardUnadmitted(ctx context.Context, id string) ([]string, error)
	// Promote ends a session that has not ended with reason, EndReset when reason is empty, and reports whether it wrote the end. An end
	// it writes moves the conversation generation of the session's chat in the same write, as End does. A session that already ended
	// keeps its first end, because no process stamps an end that a reset has to overwrite. A reason that is not a boundary is refused.
	Promote(ctx context.Context, id, reason string) (bool, error)
	// ReopenClosed clears the end of a session that was closed on purpose: an end that is not a compression and not a boundary, an
	// imported end or an end without a reason. It runs only while no continuation follows the session, and as a compare and swap on the
	// end it read. It returns the reason it cleared and true, or false with nothing written. Provenance names the caller in the store's
	// log line. Patience bounds how long the write waits for the store, and a wait that runs out fails with fault.ErrContention; a zero
	// or negative patience still makes one attempt.
	ReopenClosed(ctx context.Context, id, provenance string, patience time.Duration) (string, bool, error)
	// RetireQueued takes the session's active user messages that display metadata marks as queued prompts no turn drained out of the
	// model's view, and returns how many it took. It deletes nothing, leaves the end of the session as it is, and taking the same
	// messages again changes nothing.
	RetireQueued(ctx context.Context, id string) (int, error)
	// Unarchive takes the archive of the idle sweep off the session's conversation when the session is resumed: when the conversation
	// is archived and none of its sessions was archived by hand, every session of it stops being archived. It reports whether it changed
	// a session. A conversation archived by hand stays archived.
	Unarchive(ctx context.Context, id string) (bool, error)

	// SetTitleSource rewrites who set the session title and leaves the title as it is, so a title carried to another session keeps the
	// authority it had. It reports false when the session has no title or the store does not have it. A source other than TitleDerived,
	// TitleLLM and TitleUser is refused.
	SetTitleSource(ctx context.Context, id, source string) (bool, error)
	// RetitleBotChat moves the bot's title off the session: while the session's title is still BotChat, the session takes title as a
	// user title and stops being hidden, in one write. It reports false when the title is no longer BotChat or the store does not have
	// the session. A title another session in the profile holds is refused with a *TitleConflict.
	RetitleBotChat(ctx context.Context, id, title string) (bool, error)
	// TitleHolder returns the id of a session in the profile other than excluding that holds exactly title, or an empty string when
	// none does or title is blank.
	TitleHolder(ctx context.Context, profile, title, excluding string) (string, error)

	// ReplaceConfig replaces the session model settings whole with config, and sets the model too when model is set. An empty config
	// stores no settings.
	ReplaceConfig(ctx context.Context, id string, config map[string]any, model string) error
	// PatchAtTip merges patch into the model settings of the tip of the session's compression chain and returns that tip. A nil value
	// drops its key. Each key is written in a write of its own that finds the tip inside it, so a continuation published between two
	// keys takes the later ones. An empty id, an empty patch or a session the store does not have writes nothing and returns id.
	PatchAtTip(ctx context.Context, id string, patch map[string]any) (string, error)
	// UpdateAtTip finds the tip of the session's compression chain and, in the same write, stores under key what edit returns for the
	// JSON the key holds there, nil when the key is not set, and returns the tip. A nil result drops the key, and an error of edit is
	// returned as it is with nothing written. Edit can run more than once when the store retries the write, so it has no effects of its
	// own. A session the store does not have writes nothing and gives an empty tip.
	UpdateAtTip(ctx context.Context, id, key string, edit func(current json.RawMessage) (any, error)) (string, error)
	// ConfigValue returns the JSON under key in the session model settings, or nil when the key is not set, the settings are not a JSON
	// object or the store does not have the session.
	ConfigValue(ctx context.Context, id, key string) (json.RawMessage, error)
	// Keyed lists every session of the profile, or of every profile when profile is empty, whose model settings hold a value under key,
	// newest started first. Unlike Holding it applies no listing defaults, so archived, hidden, subagent, empty and continued sessions
	// count.
	Keyed(ctx context.Context, profile, key string) ([]string, error)
	// RecentKeyed lists the newest limit sessions of the profile, or of every profile when profile is empty, whose model settings hold
	// a value under key, newest started first. A session that ended for compression is left out, because its continuation holds the
	// conversation and the key. A limit of 0 or less gives an empty list.
	RecentKeyed(ctx context.Context, profile, key string, limit int) ([]string, error)
	// SetModel switches the session to the route. It sets the model, and with a provider the provider, its address and its API mode,
	// keeps the route under ChosenRouteKey with its model so a resume after a fallback finds the chosen route again, and drops the
	// runtime lock under ModelLockKey. A route without a provider leaves the stored provider, address and chosen route as they are.
	SetModel(ctx context.Context, id string, route Route) error
	// SetLock stores the lock under ModelLockKey, with the time it was stored in Updated. A lock with a model also sets the session
	// model.
	SetLock(ctx context.Context, id string, lock RuntimeLock) error
	// PinTools stores the tool definitions the session's prompt was built with, byte for byte, so a later turn sends the same
	// definitions and the provider prompt cache holds. Nil drops the pin.
	PinTools(ctx context.Context, id string, tools json.RawMessage) error
	// PinnedTools returns the tool definitions PinTools stored for the session, byte for byte, or nil when none are pinned.
	PinnedTools(ctx context.Context, id string) (json.RawMessage, error)
	// SetDirectory sets the session working directory and claims the next git generation of the session, which it returns. A new
	// directory, or replace, writes both git facts, an empty one as unknown; the same directory keeps a stored fact unless a new one is
	// given. It returns 0 and writes nothing for an empty id or directory and for a session the store does not have.
	SetDirectory(ctx context.Context, id, dir, branch, root string, replace bool) (int64, error)
	// PublishGit writes the git facts that are not empty, only while the session directory is still dir and its git generation is still
	// generation, so a slow probe of an older directory never overwrites a newer claim. It reports whether it wrote, and writes nothing
	// for an empty id or directory, a generation below 1 or no fact to write.
	PublishGit(ctx context.Context, id, dir string, generation int64, branch, root string) (bool, error)
}

// ModelLockKey and ChosenRouteKey are the model settings keys that hold a session's RuntimeLock and the Route that SetModel chose last,
// each as its JSON object.
const (
	ModelLockKey   = "_model_lock"
	ChosenRouteKey = "_route"
)

// Route is a model route of a session: the model, and the provider, its address and its API mode, verbatim from the settings that supplied
// them with every ${NAME} kept.
type Route struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
	BaseURL  string `json:"base_url"`
	Mode     string `json:"api_mode"`
}

// RuntimeLock is the model that a window or an API client locked a session to.
type RuntimeLock struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
	// Options are the model options the lock carries, such as the reasoning effort
	Options map[string]any `json:"model_options"`
	// Source names what chose the route, such as the client's model picker
	Source string `json:"route_source"`
	// Confirmed is set when the client required the lock, so a resume keeps the locked model over the model a fallback wrote
	Confirmed bool `json:"confirmed"`
	// Updated is when SetLock stored the lock, in seconds since the Unix epoch. SetLock sets it
	Updated float64 `json:"updated_at"`
}

// TitleConflict refuses a title that another session in the profile holds. Nothing was written. errors.Is matches it against
// fault.ErrConflict and the kinds above it.
type TitleConflict struct {
	// Title is the title that was refused, and Holder the session that holds it
	Title, Holder string
}

func (e *TitleConflict) Error() string {
	return "The session " + e.Holder + " already has the title " + e.Title + ". Pick another title."
}

// Is reports whether target is fault.ErrConflict or a kind above it.
func (e *TitleConflict) Is(target error) bool { return fault.ErrConflict.Is(target) }

// Cause returns the unknown bucket, because a taken title is not a storage failure.
func (e *TitleConflict) Cause() fault.Cause { return fault.CauseUnknown }

// Unwrap returns the refusal as a connect error with the already exists code.
func (e *TitleConflict) Unwrap() error {
	return connect.NewError(connect.CodeAlreadyExists, e.Error())
}

// BotChatLocked refuses a user rename of a bot's hidden Bot Session, which the bot finds by its title, so a rename would lose the bot's
// conversation. Nothing was written. errors.Is matches it against fault.ErrConflict and the kinds above it.
type BotChatLocked struct {
	Session string
}

func (e *BotChatLocked) Error() string {
	return "This is a bot's Bot Session, which the bot finds by its name, so it can't be renamed. Make a new bot to start fresh."
}

// Is reports whether target is fault.ErrConflict or a kind above it.
func (e *BotChatLocked) Is(target error) bool { return fault.ErrConflict.Is(target) }

// Cause returns the unknown bucket, because the refusal is a rule of the bot and not a storage failure.
func (e *BotChatLocked) Cause() fault.Cause { return fault.CauseUnknown }

// Unwrap returns the refusal as a connect error with the failed precondition code.
func (e *BotChatLocked) Unwrap() error {
	return connect.NewError(connect.CodeFailedPrecondition, e.Error())
}
