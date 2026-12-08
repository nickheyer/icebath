package gateway

import (
	"os"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// How the connection of each app stands is told as the connection has it, with what it waits on the user for
func TestHowTheChatAppsStand(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	link.Tell("Enter the code 1234 on your phone.")
	statuses := g.Statuses("default")
	if len(statuses) != 1 {
		t.Fatalf("%d chat apps stand", len(statuses))
	}
	if s := statuses[0]; s.Platform.Name != "testapp" || !s.Wanted || s.State != Connected || s.Note != "Enter the code 1234 on your phone." || s.Profile != "default" {
		t.Errorf("the app stands as %+v", s)
	}
	link.Tell("")
	if s := g.Statuses("default")[0]; s.Note != "" {
		t.Errorf("a connection that needs nothing more still says %q", s.Note)
	}
	// An app that is turned off is listed as one the profile does not want, with what a user calls it
	type listed struct {
		title string
		set   bool
	}
	apps := func() (out []listed) {
		g.Apps(cfg, func(title string, set bool) { out = append(out, listed{title, set}) })
		return out
	}
	if got := apps(); len(got) != 1 || got[0] != (listed{"Test App", true}) {
		t.Errorf("the chat apps are listed as %+v", got)
	}
	if err := cfg.Set(gatewayconfig.Enabled("testapp"), false); err != nil {
		t.Fatal(err)
	}
	if got := apps(); len(got) != 1 || got[0] != (listed{"Test App", false}) {
		t.Errorf("with the app turned off the chat apps are listed as %+v", got)
	}
	if s := g.Statuses("default")[0]; s.Wanted {
		t.Errorf("an app that is turned off stands as %+v", s)
	}
	// What an app says of writing there is the same for every profile unless the app says otherwise
	plain := Platform{Hint: "Write plainly."}
	if plain.Told(cfg) != "Write plainly." {
		t.Errorf("an app's advice is %q", plain.Told(cfg))
	}
	own := Platform{Hint: "never said", HintOf: func(values *config.Config) string { return "Write as " + values.Profile() + "." }}
	if own.Told(cfg) != "Write as default." {
		t.Errorf("an app's advice for a profile is %q", own.Told(cfg))
	}
	if options := g.Options(cfg)(); len(options) != 1 || options[0].Value != "testapp" || options[0].Title != "Test App" {
		t.Errorf("the chat apps as choices are %+v", options)
	}
}

func TestWantedDefaultsOffAndAutoConnectsWithCredentials(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, dir+"/managed")
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	gatewayconfig.Register(cfg)
	ready := false
	cfg.Register(config.Sections{{
		Key:      gatewayconfig.Platform("tg"),
		Parent:   gatewayconfig.Key,
		Title:    "Telegram",
		Settings: gatewayconfig.Common("tg", "Telegram", gatewayconfig.Has{}),
	}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	p := Platform{Name: "tg", Title: "Telegram", Ready: func(*config.Config) bool { return ready }}
	if Wanted(cfg, p) {
		t.Fatal("unconfigured platform should default to off")
	}
	ready = true
	if !Wanted(cfg, p) {
		t.Fatal("configured platform without explicit disable should auto-connect")
	}
	if err := cfg.Set(gatewayconfig.Enabled("tg"), false); err != nil {
		t.Fatal(err)
	}
	if Wanted(cfg, p) {
		t.Fatal("explicitly disabled platform should stay off even with credentials")
	}
}
