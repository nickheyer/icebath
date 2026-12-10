package tools

import (
	"cmp"
	"encoding/json"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// SessionNames lists session context environment variables injected into tool commands (unset ones are cleared to avoid server leakage).
var SessionNames = []string{
	"ICEBATH_SESSION_PLATFORM", "ICEBATH_SESSION_SOURCE", "ICEBATH_SESSION_CHAT_ID", "ICEBATH_SESSION_CHAT_TYPE", "ICEBATH_SESSION_CHAT_NAME",
	"ICEBATH_SESSION_THREAD_ID", "ICEBATH_SESSION_USER_ID", "ICEBATH_SESSION_USER_ID_ALT", "ICEBATH_SESSION_USER_NAME", "ICEBATH_SESSION_SCOPE_ID",
	"ICEBATH_SESSION_KEY", "ICEBATH_SESSION_ID", "ICEBATH_UI_SESSION_ID", "ICEBATH_SESSION_MESSAGE_ID", "ICEBATH_SESSION_PROFILE",
	"ICEBATH_CRON_SESSION", "ICEBATH_SESSION_PARENT_CHAT_ID", "ICEBATH_CRON_AUTO_DELIVER_PLATFORM", "ICEBATH_CRON_AUTO_DELIVER_CHAT_ID",
	"ICEBATH_CRON_AUTO_DELIVER_THREAD_ID", DelegatedMarker,
}

// DelegatedMarker marks commands started inside a delegated subagent session.
const DelegatedMarker = "ICEBATH_DELEGATED_CHILD_CONTEXT"

// Non-chat frontend surfaces for which ICEBATH_SESSION_PLATFORM is omitted.
var local = map[string]bool{"": true, "tui": true, "cli": true, "oneshot": true, "local": true, "desktop": true, "subagent": true, "acp": true}

// Local reports whether surface is an icebath frontend rather than an external chat platform.
func Local(surface string) bool { return local[surface] }

// SessionVars returns the full SessionNames environment map for call, clearing unused keys and returning nil outside a session.
func SessionVars(call *Call) map[string]string {
	if call == nil || call.SessionID == "" {
		return nil
	}
	vars := make(map[string]string, len(SessionNames))
	for _, name := range SessionNames {
		vars[name] = ""
	}
	vars["ICEBATH_SESSION_ID"], vars["ICEBATH_SESSION_KEY"] = call.SessionID, call.SessionID
	if env := call.Env; env != nil {
		if env.Config != nil {
			vars["ICEBATH_SESSION_PROFILE"] = env.Config.Profile()
		}
		if !local[env.Platform] {
			vars["ICEBATH_SESSION_PLATFORM"] = env.Platform
		}
		if env.Peer != nil {
			chat(vars, env.Peer)
		}
		if env.Delegated != nil {
			vars[DelegatedMarker] = "1"
		}
	}
	return vars
}

// chat populates chat routing, metadata, and direct-user variables from peer.
func chat(vars map[string]string, peer *sessionsv1.Peer) {
	// Parse gateway-recorded display names and scope ID if present in Origin JSON.
	var origin struct {
		ChatName string `json:"chat_name"`
		ScopeID  string `json:"scope_id"`
		UserName string `json:"user_name"`
	}
	if said := peer.GetOrigin(); said != "" && json.Unmarshal([]byte(said), &origin) != nil {
		origin.ChatName, origin.ScopeID, origin.UserName = "", "", ""
	}
	vars["ICEBATH_SESSION_KEY"] = cmp.Or(peer.GetSessionKey(), vars["ICEBATH_SESSION_KEY"])
	vars["ICEBATH_SESSION_CHAT_ID"], vars["ICEBATH_SESSION_CHAT_TYPE"] = peer.GetChatId(), peer.GetChatType()
	vars["ICEBATH_SESSION_CHAT_NAME"], vars["ICEBATH_SESSION_THREAD_ID"] = origin.ChatName, peer.GetThreadId()
	vars["ICEBATH_SESSION_SCOPE_ID"] = origin.ScopeID
	if user := peer.GetUserId(); user != "" {
		vars["ICEBATH_SESSION_USER_ID"], vars["ICEBATH_SESSION_USER_NAME"] = user, origin.UserName
	}
}
