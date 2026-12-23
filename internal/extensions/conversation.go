package extensions

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// sessionKey tags the context of a call icebath makes into an extension on behalf of one session.
type sessionKey struct{}

// ForSession tags ctx as serving session, so requests the extension makes while handling the call (a tool call, hook, or command run for
// that session) reach that session without naming it.
func ForSession(ctx context.Context, session string) context.Context {
	if session == "" {
		return ctx
	}
	return context.WithValue(ctx, sessionKey{}, session)
}

// SessionServed returns the session ctx serves, or empty when ctx is nil or serves none.
func SessionServed(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	session, _ := ctx.Value(sessionKey{}).(string)
	return session
}

// Refusal is a host request an extension made that icebath turned down with a stable code the extension can branch on.
type Refusal struct {
	Code, Detail string
}

func (r *Refusal) Error() string {
	if r.Detail == "" {
		return r.Code
	}
	return r.Code + ": " + r.Detail
}

// refuse returns a Refusal with a formatted detail.
func refuse(code, format string, args ...any) *Refusal {
	return &Refusal{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// eventName is the shape of an extension event or method segment list: dot-separated segments of letters, digits, dashes, and underscores.
var eventName = lazyRegexp(`^[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*$`)

// mostEventName bounds the length of an extension event name.
const mostEventName = 128

// EventName returns the wire name of an extension event, extension.event, or an error a caller shows the extension.
func EventName(extension, event string) (string, error) {
	if len(event) > mostEventName || !eventName().MatchString(event) {
		return "", fmt.Errorf("Event %q is not a valid name. Use dot-separated segments of letters, digits, dashes, and underscores; the extension "+
			"name already namespaces it.", event)
	}
	return extension + "." + event, nil
}

// stateFolderName is the folder of a profile where icebath keeps its own records about its extensions (stateFolder).
const stateFolderName = "extension-state"

// stateFolder returns the profile-private folder where icebath keeps its own records about extension name, out of the extension's reach:
// no file request of an extension reaches it (Guest.granted).
func stateFolder(cfg *config.Config, name string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), stateFolderName, name)
}

// every returns every registrant implementing T, searching nested registries depth-first.
func every[T any](r *Registry) []T {
	var out []T
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, every[T](nested)...)
			continue
		}
		if found, ok := registrant.(T); ok {
			out = append(out, found)
		}
	}
	return out
}

// Session returns the session the extension's current call serves (a tool call, hook, or command run for it), or empty when the request
// came from the extension's own background work.
func (a Asker) Session() string { return a.session }

// aimed returns session when set, and otherwise the session the extension's current call serves.
func (a Asker) aimed(session string) string {
	if session != "" {
		return session
	}
	return a.session
}

// hosted returns the host requests the extension host serves itself, handing delivery to the Carder, Poster, Viewers, and JobKeeper
// registrants.
func (h *Extensions) hosted() []Answer {
	return []Answer{
		{Request: &protocolv1.PostCard{}, Name: "post_card", Grant: "cards", Noun: "cards in your conversations",
			Trust: "Posts display-only cards into this profile's conversations; a card never starts an agent reply.",
			Limit: 30 * time.Second, Often: 60, Together: 4, Serve: h.postCard},
		{Request: &protocolv1.PostMessage{}, Name: "post_message", Limit: 30 * time.Second, Often: 60, Together: 4, Serve: h.postMessage},
		{Request: &protocolv1.EditMessage{}, Name: "edit_message", Limit: 30 * time.Second, Often: 120, Together: 4, Serve: h.editMessage},
		{Request: &protocolv1.SessionEvent{}, Name: "session_event", Limit: 10 * time.Second, Often: 600, Together: 8, Serve: h.sessionEvent},
		{Request: &protocolv1.BroadcastEvent{}, Name: "broadcast_event", Limit: 10 * time.Second, Often: 600, Together: 8,
			Serve: h.broadcastEvent},
		{Request: &protocolv1.EnsureJob{}, Name: "ensure_job", Grant: "jobs", Noun: "scheduled jobs",
			Trust: "Creates scheduled jobs under names it chooses and reads where scheduled runs deliver their output.",
			Limit: 30 * time.Second, Often: 30, Together: 2, Serve: h.ensureJob},
		{Request: &protocolv1.JobDeliveries{}, Name: "job_deliveries", Grant: "jobs", Noun: "scheduled jobs",
			Trust: "Creates scheduled jobs under names it chooses and reads where scheduled runs deliver their output.",
			Limit: 10 * time.Second, Serve: h.jobDeliveries},
		{Request: &protocolv1.JobScheduling{}, Name: "job_scheduling", Grant: "jobs", Noun: "scheduled jobs",
			Trust: "Creates scheduled jobs under names it chooses and reads where scheduled runs deliver their output.",
			Limit: 10 * time.Second, Serve: h.jobScheduling},
		{Request: &protocolv1.CurrentRun{}, Name: "current_run", Limit: 10 * time.Second, Serve: h.currentRun},
	}
}
