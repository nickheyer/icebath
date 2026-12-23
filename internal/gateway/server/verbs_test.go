package server

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// TestAChatSenderNeverTurnsOnTurnsOffOrFixesAChatApp verifies that /chatapps on, off and fix, which let people in a chat app message
// the agent, stop it replying there, or write a setting and install a program, are refused to a chat sender and to a person who may
// not lower a protection, before anything changes, while a reconnect runs for a chat sender whose chat app lets them run every command
// and is refused to one it restricts.
func TestAChatSenderNeverTurnsOnTurnsOffOrFixesAChatApp(t *testing.T) {
	cfg := settings(t, "pigeon", "kite", "flag")
	if err := cfg.Set(gatewayconfig.Enabled("flag"), false); err != nil {
		t.Fatal(err)
	}
	host := &fake{statuses: []gateway.Status{
		{Platform: app("pigeon"), Wanted: true, State: gateway.Connected},
		{Platform: app("kite"), Wanted: true, State: gateway.Failed, Needs: "kitectl"},
		{Platform: app("flag")},
	}}
	programs := &installer{}
	v := serving(cfg, host, programs).verbs
	ctx := context.Background()
	const unproven = "icebath cannot verify that you started this client."
	senders := map[string]From{
		"a chat sender":                  {},
		"a chat admin":                   {Guard: "This session answers everyone in this chat."},
		"an unverified client":           {Own: true, Guard: unproven},
		"a restricted chat sender":       {Restricted: true},
		"a restricted unverified client": {Own: true, Guard: unproven, Restricted: true},
	}
	for who, from := range senders {
		for _, words := range [][]string{{"on", "flag"}, {"off", "pigeon", "confirm"}, {"fix", "kite", "confirm"}, {"fix", "kite"}} {
			said, _, err := v.Run(ctx, cfg, from, words[0], words[1:])
			if err == nil {
				t.Errorf("/chatapps %s from %s = %q, want it refused", strings.Join(words, " "), who, said)
				continue
			}
			if from.Own && !strings.Contains(err.Error(), unproven) {
				t.Errorf("/chatapps %s from %s = %v, want the guard named", strings.Join(words, " "), who, err)
			}
			if !from.Own && !strings.Contains(err.Error(), "not from a chat app") {
				t.Errorf("/chatapps %s from %s = %v, want it kept to an icebath client", strings.Join(words, " "), who, err)
			}
		}
	}
	if cfg.GetBool(gatewayconfig.Enabled("flag")) || !cfg.GetBool(gatewayconfig.Enabled("pigeon")) || len(programs.installed) != 0 {
		t.Fatalf("a refused sender changed something: flag %v, pigeon %v, installed %v", cfg.GetBool(gatewayconfig.Enabled("flag")),
			cfg.GetBool(gatewayconfig.Enabled("pigeon")), programs.installed)
	}
	if _, _, err := v.Run(ctx, cfg, From{Restricted: true}, "reconnect", []string{"pigeon"}); err == nil ||
		err.Error() != "Only command admins can run /chatapps reconnect here." {
		t.Errorf("/chatapps reconnect from a restricted chat sender = %v", err)
	}
	if len(host.reconnects()) != 0 {
		t.Fatalf("a restricted chat sender reconnected %v", host.reconnects())
	}
	if said, _, err := v.Run(ctx, cfg, From{}, "reconnect", []string{"pigeon"}); err != nil || said != "The pigeon is reconnecting. /chatapps "+
		"shows how it is doing." || !slices.Equal(host.reconnects(), []string{"default/pigeon"}) {
		t.Errorf("/chatapps reconnect from a chat admin = %q, %v, reconnects %v", said, err, host.reconnects())
	}
}

// TestChatappsVerbsAtAnIcebathClient verifies what /chatapps on, off, reconnect and fix do for a person at an icebath client. On turns
// an app on, or answers with its settings section when it misses settings. Off and fix say what they would do until confirmed, and
// then do it.
func TestChatappsVerbsAtAnIcebathClient(t *testing.T) {
	cfg := settings(t, "pigeon", "kite", "flag", "smoke")
	for name, on := range map[string]bool{"flag": false, "smoke": false} {
		if err := cfg.Set(gatewayconfig.Enabled(name), on); err != nil {
			t.Fatal(err)
		}
	}
	unready := app("smoke")
	unready.Ready = func(*config.Config) bool { return false }
	host := &fake{statuses: []gateway.Status{
		{Platform: app("pigeon"), Wanted: true, State: gateway.Connected},
		{Platform: app("kite"), Wanted: true, State: gateway.Failed, Needs: "kitectl"},
		{Platform: app("flag")},
		{Platform: unready},
	}}
	programs := &installer{}
	v := serving(cfg, host, programs).verbs
	ctx := context.Background()
	own := From{Own: true}
	run := func(verb string, words ...string) (string, string) {
		t.Helper()
		said, section, err := v.Run(ctx, cfg, own, verb, words)
		if err != nil {
			t.Fatalf("/chatapps %s %s = %v", verb, strings.Join(words, " "), err)
		}
		return said, section
	}
	if said, _ := run("on", "flag"); !strings.HasPrefix(said, "The flag is turned on") || !cfg.GetBool(gatewayconfig.Enabled("flag")) {
		t.Errorf("/chatapps on flag = %q, enabled %v", said, cfg.GetBool(gatewayconfig.Enabled("flag")))
	}
	if said, section := run("on", "smoke"); section != "gateway.smoke" || !strings.Contains(said, "missing required settings") ||
		cfg.GetBool(gatewayconfig.Enabled("smoke")) {
		t.Errorf("/chatapps on smoke = %q opening %q, want the settings sentence and gateway.smoke", said, section)
	}
	if said, _ := run("off", "pigeon"); !strings.Contains(said, "/chatapps off pigeon confirm") || !cfg.GetBool(gatewayconfig.Enabled("pigeon")) {
		t.Errorf("/chatapps off pigeon without confirm = %q, want a question and no change", said)
	}
	if said, _ := run("off", "pigeon", "confirm"); !strings.HasPrefix(said, "The pigeon is turned off") ||
		cfg.GetBool(gatewayconfig.Enabled("pigeon")) {
		t.Errorf("/chatapps off pigeon confirm = %q, enabled %v", said, cfg.GetBool(gatewayconfig.Enabled("pigeon")))
	}
	if said, _ := run("fix", "kite"); said != "Install kitectl? The kite connects once it is installed. Send /chatapps fix kite confirm to go "+
		"ahead." || len(programs.installed) != 0 {
		t.Errorf("/chatapps fix kite without confirm = %q, installed %v", said, programs.installed)
	}
	if said, _ := run("fix", "kite", "confirm"); said != "Installing kitectl for The kite.\nDownloading kitectl.\nInstalled kitectl.\n"+
		"kitectl is installed, and The kite is reconnecting." {
		t.Errorf("/chatapps fix kite confirm = %q", said)
	}
	if _, _, err := v.Run(ctx, cfg, own, "reconnect", nil); err == nil || !strings.Contains(err.Error(), "Name one chat app") {
		t.Errorf("/chatapps reconnect with no app = %v", err)
	}
	if _, _, err := v.Run(ctx, cfg, own, "reconnect", []string{"semaphore"}); err == nil || !strings.Contains(err.Error(), "Unknown chat app") {
		t.Errorf("/chatapps reconnect of an unknown app = %v", err)
	}
}

// TestSaidHidesNotesFromAChatSender verifies that the /chatapps listing gives a person at an icebath client the note a chat app asks
// them to act on and the verb of the next step, and never gives a chat sender a note, which may hold a code that links an account.
func TestSaidHidesNotesFromAChatSender(t *testing.T) {
	cfg := settings(t, "lantern", "drum")
	host := &fake{statuses: []gateway.Status{
		{Platform: app("lantern"), Wanted: true, State: gateway.Connecting, Note: "Enter the code 1234 on your phone."},
		{Platform: app("drum"), Wanted: true, State: gateway.Failed, Problem: "The token was refused."},
	}}
	v := serving(cfg, host, &installer{}).verbs
	own := v.Said(cfg, From{Own: true})
	if !strings.Contains(own, "Enter the code 1234 on your phone.") || !strings.Contains(own, "/chatapps reconnect drum tries again now.") ||
		!strings.HasPrefix(own, "**Chat apps**: 0 connected, 2 turned on.") {
		t.Errorf("listing at an icebath client = %q", own)
	}
	chat := v.Said(cfg, From{})
	if strings.Contains(chat, "1234") || strings.Contains(chat, "/chatapps reconnect") || !strings.Contains(chat, "Action needed") ||
		!strings.Contains(chat, "The token was refused.") {
		t.Errorf("listing for a chat sender = %q", chat)
	}
}
