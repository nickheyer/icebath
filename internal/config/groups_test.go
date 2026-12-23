package config_test

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// TestAGroupFieldHeldInAnotherCaseIsReadAtItsKey verifies that a field of a group an entry holds in another letter case, as a person
// may write it by hand, is read at its dotted key in any letter case, that a declared field the entry does not hold and a field no entry
// declares read as nothing, and that a needed field of a group counts as filled only when the entry holds text for it under any
// spelling.
func TestAGroupFieldHeldInAnotherCaseIsReadAtItsKey(t *testing.T) {
	cfg, dir := grouped(t)
	handWrite(t, dir, "kit:\n  servers:\n    one:\n      command: run\n      OAuth:\n        Client_ID: me\n")
	for key, want := range map[string]any{
		"kit.servers.one.oauth.client_id": "me",
		"kit.servers.one.OAUTH.CLIENT_ID": "me",
		"kit.servers.one.OAuth.Client_ID": "me",
		"kit.servers.one.command":         "run",
		"kit.servers.one.oauth.port":      nil,
		"kit.servers.one.missing.field":   nil,
	} {
		if got := cfg.Get(key); got != want {
			t.Errorf("Get(%s) = %v, want %v", key, got, want)
		}
	}
	pool := config.Setting{Key: "kit.pool", Title: "Pool", Default: map[string]any{}, Entry: &config.Entry{Noun: "member",
		Fields: []config.Setting{
			{Key: "command", Title: "Command", Default: ""},
			{Key: "oauth.client_id", Title: "Client", Default: "", Need: true},
		}}}
	for _, c := range []struct {
		what    string
		entry   map[string]any
		missing bool
	}{
		{"held in another case", map[string]any{"OAuth": map[string]any{"Client_ID": "me"}}, false},
		{"held as declared", map[string]any{"oauth": map[string]any{"client_id": "me"}}, false},
		{"held as spaces", map[string]any{"OAuth": map[string]any{"Client_ID": "  "}}, true},
		{"group held empty", map[string]any{"OAuth": map[string]any{}}, true},
		{"group not held", map[string]any{"command": "run"}, true},
	} {
		got := pool.Needed(c.entry)
		if len(got) > 1 || (len(got) == 1 && got[0].Key == "oauth.client_id") != c.missing {
			t.Errorf("Needed of an entry with the client %s = %v, want the client missing: %t", c.what, got, c.missing)
		}
	}
}
