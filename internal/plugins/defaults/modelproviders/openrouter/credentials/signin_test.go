package credentials

import (
	"context"
	"io"
	"net/url"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// TestASignInFollowsWhereTheBrowserIs verifies both ways the OpenRouter sign-in runs. When the browser's return reaches the flow, it
// listens through the prompter, so a pasted or relayed return reaches its listener, and sends the link to open with that listener as
// its callback, asking nothing. When the user's browser is on another computer and nothing relays its return, it sends a link with no
// callback, so OpenRouter shows a code, and asks for that code as a secret.
func TestASignInFollowsWhereTheBrowserIs(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var back *credentials.Callback
	opened := ""
	here := &credentials.Prompter{Ctx: ctx, Out: io.Discard,
		Opened: func(listener *credentials.Callback) { back = listener },
		Show:   func(string, string) {},
		Open: func(link string) error {
			opened = link
			cancel()
			return nil
		},
		Ask: func(label string, _ bool) (string, bool) {
			t.Errorf("the browser flow asked %q", label)
			return "", false
		}}
	if _, err := SignIn.Run(here); !credentials.Cancelled(err) {
		t.Fatalf("browser sign-in ended with %v, want it cancelled while it waits for the browser", err)
	}
	link, err := url.Parse(opened)
	if err != nil || back == nil {
		t.Fatalf("browser sign-in opened %q (listener told: %t), want a link and a listener opened through the prompter", opened, back != nil)
	}
	callback, err := url.Parse(link.Query().Get("callback_url"))
	if err != nil || callback.String() != back.Redirect || !httpx.Loopback(callback.Hostname()) {
		t.Fatalf("browser sign-in callback %q, want the loopback listener %q", link.Query().Get("callback_url"), back.Redirect)
	}

	shown, asked, secret := "", "", false
	elsewhere := &credentials.Prompter{Ctx: t.Context(), Out: io.Discard, Remote: true,
		Opened: func(*credentials.Callback) { t.Error("the code flow opened a listener") },
		Show:   func(link, _ string) { shown = link },
		Open:   func(string) error { return nil },
		Ask: func(label string, hidden bool) (string, bool) {
			asked, secret = label, hidden
			return "", false
		}}
	if _, err := SignIn.Run(elsewhere); !credentials.Cancelled(err) {
		t.Fatalf("code sign-in ended with %v, want it cancelled at its question", err)
	}
	if link, err := url.Parse(shown); err != nil || link.Query().Get("callback_url") != "" || asked != "Code" || !secret {
		t.Fatalf("code sign-in showed %q and asked %q (secret %t), want a link with no callback and a secret question for the code", shown,
			asked, secret)
	}
}
