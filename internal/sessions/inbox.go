package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// SourceCron is the source of the sessions scheduled job runs write.
const SourceCron = "cron"

// InboxContinuedKey marks, in a session's model_config, a finished inbox run that a client continued as its own chat. Its turns then
// move the session's activity past its read time without making the inbox item unread again; only an explicit mark-unread does.
const InboxContinuedKey = "cron_inbox_continued"

// ResetFromKey marks, in a session's model_config, a session a chat's reset started, which makes it the chat's own conversation.
const ResetFromKey = "_reset_from"

// DelegateFromKey names, in a session's model_config, the parent session of a subagent's session. It is lineage: compression
// continuations inherit it, so it marks a subagent's conversation even after its relation and source say otherwise.
const DelegateFromKey = "_delegate_from"

// Inboxing is the registrant capability of the plugin that files finished runs into the profile inbox.
type Inboxing interface {
	// Inboxed reports whether session is filed as an item of cfg's inbox.
	Inboxed(ctx context.Context, cfg *config.Config, session string) (bool, error)
}

// Inboxed reports whether a registrant files session as an item of cfg's inbox.
func (r *Registry) Inboxed(ctx context.Context, cfg *config.Config, session string) (bool, error) {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Inboxed(ctx, cfg, session)
	}
	for _, registrant := range r.registrants {
		inboxing, ok := registrant.(Inboxing)
		if !ok {
			continue
		}
		filed, err := inboxing.Inboxed(ctx, cfg, session)
		if err != nil || filed {
			return filed, err
		}
	}
	return false, nil
}

// InboxContinued reports whether session is an inbox run a client already continued as its own chat.
func InboxContinued(session *sessionsv1.Session) bool {
	return configFlag(session, InboxContinuedKey)
}

// ErrInboxRunning refuses continuing an inbox run that is still replying; it stays read-only until the run ends.
var ErrInboxRunning = errors.New("This scheduled run is still working. Wait for it to finish, then reply to continue it as a chat.")

// ContinueInbox turns a finished inbox run into an ordinary chat of surface, once. The run's stored system prompt and tool list are
// cleared so the next turn builds both for surface, the continued mark is stamped, and only then does the session's surface move to the
// continuing client. A stop between those writes leaves the surface on the run, so the next reply finds the run continuable again and
// finishes the job. That rebuild is the one deliberate prompt cache break; afterwards the session is a chat of surface like any other.
// It reports false when session is not a run on its job's surface or was already continued.
func ContinueInbox(ctx context.Context, store Store, session *sessionsv1.Session, surface string) (bool, error) {
	surface = strings.ToLower(strings.TrimSpace(surface))
	if session.GetSource() != SourceCron || Surface(session) != SourceCron || surface == "" || surface == SourceCron {
		return false, nil
	}
	id := session.GetId()
	if _, _, err := store.RefreshPrompts(ctx, id); err != nil {
		return false, err
	}
	if !InboxContinued(session) {
		if err := store.Update(ctx, id, Change{ModelConfig: map[string]any{InboxContinuedKey: true}}); err != nil {
			return false, err
		}
	}
	if err := store.Update(ctx, id, Change{Surface: &surface}); err != nil {
		return false, err
	}
	return true, nil
}

// DelegateChild reports whether session is a subagent's session that no chat owns: a subagent wrote it (its relation or source, or the
// DelegateFromKey lineage a compression continuation keeps), and neither a chat's reset started it nor a user switched a chat onto it.
// Such a session is never a chat's route, so a route left naming one hands the chat back to its own conversation, and an explicit switch
// onto one adopts it with ChatAdoptedKey.
func DelegateChild(session *sessionsv1.Session) bool {
	if session.GetRelation() != RelationSubagent && session.GetSource() != SourceSubagent && !configSet(session, DelegateFromKey) {
		return false
	}
	return !ChatOwned(session)
}

// configSet reports whether key holds a non-empty string or true in session's model_config.
func configSet(session *sessionsv1.Session, key string) bool {
	var settings map[string]json.RawMessage
	if json.Unmarshal([]byte(session.GetModelConfig()), &settings) != nil {
		return false
	}
	var text string
	if json.Unmarshal(settings[key], &text) == nil {
		return strings.TrimSpace(text) != ""
	}
	var on bool
	return json.Unmarshal(settings[key], &on) == nil && on
}

// ChatOwned reports whether session is a chat's own conversation by mark: a reset continuation, or a session a user switched a chat onto.
func ChatOwned(session *sessionsv1.Session) bool {
	var settings map[string]json.RawMessage
	if json.Unmarshal([]byte(session.GetModelConfig()), &settings) != nil {
		return false
	}
	if _, reset := settings[ResetFromKey]; reset {
		return true
	}
	return configFlag(session, ChatAdoptedKey)
}

// configFlag reports whether key is set to true in session's model_config.
func configFlag(session *sessionsv1.Session, key string) bool {
	var settings map[string]json.RawMessage
	if json.Unmarshal([]byte(session.GetModelConfig()), &settings) != nil {
		return false
	}
	var on bool
	return json.Unmarshal(settings[key], &on) == nil && on
}
