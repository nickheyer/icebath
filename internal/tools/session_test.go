package tools

import (
	"testing"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestCommandsAreToldTheChatOfTheirSession verifies SessionVars population across group chats, direct chats,
// sessions of an icebath client in a terminal, which have no chat, and delegated subagents.
func TestCommandsAreToldTheChatOfTheirSession(t *testing.T) {
	group := `{"platform":"telegram","chat_id":"-100","chat_name":"Crew","chat_type":"group","thread_id":"7","scope_id":"s1",` +
		`"user_id":"42","user_name":"Ada"}`
	direct := `{"platform":"telegram","chat_id":"42","chat_name":"Ada","chat_type":"dm","user_id":"42","user_name":"Ada"}`
	for name, c := range map[string]struct {
		env  *Env
		want map[string]string
	}{
		"group chat": {&Env{Platform: "telegram", Peer: &sessionsv1.Peer{SessionKey: "telegram:group:-100:7", ChatId: "-100",
			ChatType: "group", ThreadId: "7", Origin: group}}, map[string]string{"ICEBATH_SESSION_ID": "s", "ICEBATH_SESSION_PLATFORM": "telegram",
			"ICEBATH_SESSION_KEY": "telegram:group:-100:7", "ICEBATH_SESSION_CHAT_ID": "-100", "ICEBATH_SESSION_CHAT_TYPE": "group",
			"ICEBATH_SESSION_CHAT_NAME": "Crew", "ICEBATH_SESSION_THREAD_ID": "7", "ICEBATH_SESSION_SCOPE_ID": "s1"}},
		"direct chat": {&Env{Platform: "telegram", Peer: &sessionsv1.Peer{SessionKey: "telegram:dm:42", ChatId: "42", ChatType: "dm",
			UserId: "42", Origin: direct}}, map[string]string{"ICEBATH_SESSION_ID": "s", "ICEBATH_SESSION_PLATFORM": "telegram",
			"ICEBATH_SESSION_KEY": "telegram:dm:42", "ICEBATH_SESSION_CHAT_ID": "42", "ICEBATH_SESSION_CHAT_TYPE": "dm",
			"ICEBATH_SESSION_CHAT_NAME": "Ada", "ICEBATH_SESSION_USER_ID": "42", "ICEBATH_SESSION_USER_NAME": "Ada"}},
		"client with no chat": {&Env{Platform: "tui", Peer: &sessionsv1.Peer{}},
			map[string]string{"ICEBATH_SESSION_ID": "s", "ICEBATH_SESSION_KEY": "s"}},
		"subagent": {&Env{Platform: "telegram", Peer: &sessionsv1.Peer{ChatId: "-100", ChatType: "group", Origin: "not json"},
			Delegated: &Delegated{}}, map[string]string{"ICEBATH_SESSION_ID": "s", "ICEBATH_SESSION_PLATFORM": "telegram",
			"ICEBATH_SESSION_KEY": "s", "ICEBATH_SESSION_CHAT_ID": "-100", "ICEBATH_SESSION_CHAT_TYPE": "group", DelegatedMarker: "1"}},
	} {
		t.Run(name, func(t *testing.T) {
			vars := SessionVars(&Call{SessionID: "s", Env: c.env})
			if len(vars) != len(SessionNames) {
				t.Fatalf("len(SessionVars) = %d, want %d", len(vars), len(SessionNames))
			}
			for _, variable := range SessionNames {
				if vars[variable] != c.want[variable] {
					t.Errorf("%s = %q, want %q", variable, vars[variable], c.want[variable])
				}
			}
		})
	}
}
