package server

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Category of a row a muted turn added, which the transcript keeps for the model and hides from the user
const diagnosticRow = "diagnostic"

// quiet reports whether the session's surface keeps background warnings out of view: the app's own setting for a session on a chat app,
// the agent's setting for a window and any other surface.
func (a *Agent) quiet(settings *config.Config, session *sessionsv1.Session) bool {
	surface := platformOf(session)
	if a.chats != nil {
		if platform, chat := a.chats.Platform(settings, surface); chat {
			return gatewayconfig.ShownOn(settings, platform.Name, gatewayconfig.LeafQuietWarnings, false)
		}
	}
	return settings.GetBool(agentconfig.QuietWarnings)
}

// mutes reports whether the event shows the work of a muted turn, which nobody watching the session gets: what the reply streams and
// stores, its tool progress and activity, its notices and its failure. Prompts for approval, questions, sign-ins, the session's state and
// queue, its subagents, the words a person sent into the turn and the notes that answer what they did stay live.
func mutes(event *agentv1.WatchResponse) bool {
	switch e := event.GetEvent().(type) {
	case *agentv1.WatchResponse_Delta, *agentv1.WatchResponse_Progress, *agentv1.WatchResponse_Failure:
		return true
	case *agentv1.WatchResponse_Activity:
		// The end of an activity always goes out, so no window keeps a line that began before the turn
		return e.Activity != ""
	case *agentv1.WatchResponse_Message:
		return !ownWords(e.Message)
	case *agentv1.WatchResponse_Notice:
		return !answersUser(e.Notice)
	}
	return false
}

// Whether the row holds the words a person sent into the running turn
func ownWords(message *sessionsv1.Message) bool {
	return message.GetRole() == sessionsv1.Role_ROLE_USER && message.GetDisplay() == "steer"
}

// Whether the notice answers what a person did, such as a message they queued, sent into the reply or corrected it with, a command they
// typed or a stop they asked for
func answersUser(notice string) bool {
	switch notice {
	case agentlaunch.Queued, agentlaunch.Stopping, agentlaunch.Redirected, agentlaunch.Stopped:
		return true
	}
	return strings.HasPrefix(notice, agentlaunch.Steered) || strings.HasPrefix(notice, "`") || strings.HasPrefix(notice, "**/")
}

// hideMuted keeps a row the muted turn adds out of the transcript a person reads while the model still reads it, marked diagnostic where
// it has no category of its own. The words a person sent into the turn stay as they are.
func hideMuted(message *sessionsv1.Message) {
	if ownWords(message) {
		return
	}
	message.Display = "hidden"
	if message.Category == "" {
		message.Category = diagnosticRow
	}
}

// unmute lets what the running turn does from here on show, r.mu held, such as when a person's message joins it. The watchers, which got
// nothing of the turn while it was muted, are given the reply it streamed so far and what it waits on now, as a window that opens then is.
func (r *run) unmute() {
	if !r.muted {
		return
	}
	r.muted = false
	if r.text.Len()+r.reasoning.Len() > 0 {
		r.publish(deltaEvent(r.text.String(), r.reasoning.String()))
	}
	if doing := r.activityNow(); doing != "" {
		r.publish(activityEvent(doing))
	}
}

// notifyLive shows and keeps the notice as notify does, also while a muted turn runs, for news from outside that turn, such as the title
// of a background notice that arrives meanwhile, r.mu held.
func (a *Agent) notifyLive(r *run, text string) {
	muted := r.muted
	r.muted = false
	a.notify(r, text)
	r.muted = muted
}
