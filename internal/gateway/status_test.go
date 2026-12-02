package gateway

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// How the connection of each app stands is told as the connection has it, with what it waits on the person for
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
	// An app that is turned off is listed as one the profile does not want, with what a person calls it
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
