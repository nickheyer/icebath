package server

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// diagnosticRow marks transcript rows added during a muted turn that are visible to the model but hidden from users.
const diagnosticRow = "diagnostic"

// quiet reports whether background warnings are suppressed for the session's surface.
func (a *Agent) quiet(settings *config.Config, session *sessionsv1.Session) bool {
	surface := platformOf(session)
	if a.chats != nil {
		if platform, chat := a.chats.Platform(settings, surface); chat {
			return gatewayconfig.ShownOn(settings, platform.Name, gatewayconfig.LeafQuietWarnings, false)
		}
	}
	return settings.GetBool(agentconfig.QuietWarnings)
}

// mutes reports whether event belongs to muted turn output and should be suppressed from watchers.
func mutes(event *agentv1.WatchResponse) bool {
	switch e := event.GetEvent().(type) {
	case *agentv1.WatchResponse_Delta, *agentv1.WatchResponse_Progress, *agentv1.WatchResponse_Failure, *agentv1.WatchResponse_Mixture:
		return true
	case *agentv1.WatchResponse_Activity:
		// Always emit empty activity clears so clients do not leave prior lines active.
		return e.Activity != ""
	case *agentv1.WatchResponse_Message:
		return !ownWords(e.Message)
	case *agentv1.WatchResponse_Notice:
		return true
	case *agentv1.WatchResponse_Noted:
		return !answersUser(e.Noted)
	}
	return false
}

// ownWords reports whether message is a user steer input.
func ownWords(message *sessionsv1.Message) bool {
	return message.GetRole() == sessionsv1.Role_ROLE_USER && message.GetDisplay() == "steer"
}

// hideMuted marks muted turn messages as hidden for users while retaining them for the model.
func hideMuted(message *sessionsv1.Message) {
	if ownWords(message) {
		return
	}
	message.Display = "hidden"
	if message.Category == "" {
		message.Category = diagnosticRow
	}
}

// unmute enables live output for the running turn and replays buffered text and activity (r.mu held).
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

// notifyLive emits a notice even while the current turn is muted (r.mu held).
func (a *Agent) notifyLive(r *run, text string) {
	muted := r.muted
	r.muted = false
	a.notify(r, text)
	r.muted = muted
}
