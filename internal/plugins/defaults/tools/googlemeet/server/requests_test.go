package server

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	meetconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	googlemeetv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/googlemeet/v1"
)

// launcher is a Chromium launcher that launches nothing, so the meeting bot counts as able to join here without a browser.
type launcher struct{}

func (launcher) Providers() []browser.Provider { return nil }

func (launcher) Pages() []browser.Page { return nil }

func (launcher) Launch(context.Context, *config.Config, browser.Launch) (*browser.Launched, error) {
	return nil, errors.New("No browser is launched in a test.")
}

func (launcher) Halt(*config.Config, string) {}

// met returns a Google Meet service over a settings folder of its own whose meeting bot can join here and has no peers.
func met(t *testing.T) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	meetconfig.Register(cfg)
	web := browser.New(cfg, nil)
	web.Register(launcher{})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return &service{config: cfg, calls: meet.New(cfg, web, nil, nil, nil, meet.Helpers{})}, cfg
}

// queued returns how many texts wait to be spoken in call id of cfg's profile.
func queued(t *testing.T, cfg *config.Config, id string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(filepath.Dir(meet.TranscriptPath(cfg, id)), "say.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(data, []byte("\n"))
}

// TestJoinWithARequestIDJoinsOnce verifies that Join sent again with the same request ID answers the call the first one asked for without
// asking for another, and that another request ID or none asks for a call again.
func TestJoinWithARequestIDJoinsOnce(t *testing.T) {
	svc, _ := met(t)
	join := func(id string) *googlemeetv1.CallResponse {
		t.Helper()
		joined, err := svc.Join(t.Context(), &googlemeetv1.JoinRequest{Url: "https://meet.google.com/abc-defg-hij", Mode: meetconfig.Transcribe,
			RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return joined
	}
	first := join("join-a")
	if again := join("join-a"); !proto.Equal(again, first) {
		t.Errorf("Join sent again with its request ID = %v, want the first answer %v", again, first)
	}
	for _, id := range []string{"join-b", ""} {
		if other := join(id); proto.Equal(other.GetCall().GetAsked(), first.GetCall().GetAsked()) {
			t.Errorf("Join with request ID %q answered the call asked for at %v, want a call asked for again", id, first.GetCall().GetAsked())
		}
	}
}

// TestSayWithARequestIDQueuesOnce verifies that Say and a /meet say run by Command, sent again with the same request ID, answer as the
// first one did and queue the text once, and that another request ID or none queues it again.
func TestSayWithARequestIDQueuesOnce(t *testing.T) {
	for _, c := range []struct {
		what string
		say  func(svc *service, id string) (string, error)
	}{
		{"Say", func(svc *service, id string) (string, error) {
			said, err := svc.Say(t.Context(), &googlemeetv1.SayRequest{Text: "Hello there.", RequestId: id})
			return said.GetSaid(), err
		}},
		{"Command", func(svc *service, id string) (string, error) {
			said, err := svc.Command(t.Context(), &googlemeetv1.CommandRequest{Line: "say Hello there.", RequestId: id})
			return said.GetSaid(), err
		}},
	} {
		svc, cfg := met(t)
		call, _, err := svc.calls.Join(cfg, meet.Invite{URL: "https://meet.google.com/abc-defg-hij", Mode: meetconfig.Speak})
		if err != nil {
			t.Fatal(err)
		}
		first, err := c.say(svc, c.what+"-a")
		if err != nil || queued(t, cfg, call.ID) != 1 {
			t.Fatalf("%s = %q, %v with %d texts queued, want one", c.what, first, err, queued(t, cfg, call.ID))
		}
		if again, err := c.say(svc, c.what+"-a"); err != nil || again != first || queued(t, cfg, call.ID) != 1 {
			t.Errorf("%s sent again with its request ID = %q, %v with %d texts queued, want the first answer %q with one", c.what, again, err,
				queued(t, cfg, call.ID), first)
		}
		for want, id := range []string{c.what + "-b", ""} {
			if _, err := c.say(svc, id); err != nil || queued(t, cfg, call.ID) != want+2 {
				t.Errorf("%s with request ID %q = %v with %d texts queued, want %d", c.what, id, err, queued(t, cfg, call.ID), want+2)
			}
		}
	}
}

// TestSignOutWithARequestIDClearsOnce verifies that SignOut sent again with the same request ID answers as the first one did without
// clearing the bot's browser profile again, and that another request ID or none clears it again.
func TestSignOutWithARequestIDClearsOnce(t *testing.T) {
	svc, cfg := met(t)
	browsed := func() {
		t.Helper()
		if err := os.MkdirAll(meet.BrowserFolder(cfg), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	signOut := func(id string) *googlemeetv1.SignInResponse {
		t.Helper()
		out, err := svc.SignOut(t.Context(), &googlemeetv1.ProfileRequest{RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	browsed()
	first := signOut("signout-a")
	if fsx.IsDir(meet.BrowserFolder(cfg)) {
		t.Fatal("SignOut left the bot's browser profile in place")
	}
	browsed()
	if again := signOut("signout-a"); !proto.Equal(again, first) || !fsx.IsDir(meet.BrowserFolder(cfg)) {
		t.Errorf("SignOut sent again with its request ID = %v, want the first answer %v without clearing the browser profile again", again,
			first)
	}
	for _, id := range []string{"signout-b", ""} {
		browsed()
		signOut(id)
		if fsx.IsDir(meet.BrowserFolder(cfg)) {
			t.Errorf("SignOut with request ID %q left the browser profile in place, want it cleared again", id)
		}
	}
}

// TestLeaveWithARequestIDLeavesOnce verifies that Leave sent again with the same request ID answers the call the first one left, where
// leaving again would find no call, and that another request ID or none leaves again and is refused.
func TestLeaveWithARequestIDLeavesOnce(t *testing.T) {
	svc, _ := met(t)
	if _, err := svc.Join(t.Context(), &googlemeetv1.JoinRequest{Url: "https://meet.google.com/abc-defg-hij",
		Mode: meetconfig.Transcribe}); err != nil {
		t.Fatal(err)
	}
	leave := func(id string) (*googlemeetv1.CallResponse, error) {
		return svc.Leave(t.Context(), &googlemeetv1.LeaveRequest{RequestId: id})
	}
	left, err := leave("leave-a")
	if err != nil {
		t.Fatalf("leaving the call: %v", err)
	}
	if again, err := leave("leave-a"); err != nil || !proto.Equal(again, left) {
		t.Errorf("Leave sent again with its request ID = %v, %v, want the first answer %v", again, err, left)
	}
	for _, id := range []string{"leave-b", ""} {
		if _, err := leave(id); err == nil {
			t.Errorf("Leave with request ID %q after the call was left succeeded, want it done again and refused", id)
		}
	}
}
