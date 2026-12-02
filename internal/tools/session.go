package tools

import (
	"cmp"
	"encoding/json"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Variables naming the session a command runs for, which every command a session runs is given anew: those the session binds hold its
// values, the rest are cleared so a value the server's own environment carries never stands in
var SessionNames = []string{
	"ICEBATH_SESSION_PLATFORM", "ICEBATH_SESSION_SOURCE", "ICEBATH_SESSION_CHAT_ID", "ICEBATH_SESSION_CHAT_TYPE", "ICEBATH_SESSION_CHAT_NAME",
	"ICEBATH_SESSION_THREAD_ID", "ICEBATH_SESSION_USER_ID", "ICEBATH_SESSION_USER_ID_ALT", "ICEBATH_SESSION_USER_NAME", "ICEBATH_SESSION_SCOPE_ID",
	"ICEBATH_SESSION_KEY", "ICEBATH_SESSION_ID", "ICEBATH_UI_SESSION_ID", "ICEBATH_SESSION_MESSAGE_ID", "ICEBATH_SESSION_PROFILE",
	"ICEBATH_CRON_SESSION", "ICEBATH_SESSION_PARENT_CHAT_ID", "ICEBATH_CRON_AUTO_DELIVER_PLATFORM", "ICEBATH_CRON_AUTO_DELIVER_CHAT_ID",
	"ICEBATH_CRON_AUTO_DELIVER_THREAD_ID", DelegatedMarker,
}

// Variable a command of a subagent's session carries, so what it starts knows it works for a delegated agent
const DelegatedMarker = "ICEBATH_DELEGATED_CHILD_CONTEXT"

// Surfaces a session is shown on that are no chat platform, whose commands are not told a platform
var local = map[string]bool{"": true, "tui": true, "cli": true, "oneshot": true, "local": true, "desktop": true, "subagent": true, "acp": true}

// Whether the surface is one a front end of icebath shows its sessions on, rather than a chat platform
func Local(surface string) bool { return local[surface] }

// Variables of the session a call works for, by every name of SessionNames: the session's id, its profile, the platform of a session of a
// chat app with the chat and the person it talks with, and the marker of a subagent's session hold values, the other names hold none and
// are cleared; nil outside a session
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

// The chat a session of a chat app talks in as its variables name it: the key the app routes its messages by in place of the session's
// id, the chat with its kind, name and thread, the scope the app keeps it under, and the person when the session is theirs alone, as a
// direct chat's is; the names the session's record does not hold stay cleared
func chat(vars map[string]string, peer *sessionsv1.Peer) {
	// What the chat app said of the chat and the person as the session was made, which a record written without it leaves empty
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
