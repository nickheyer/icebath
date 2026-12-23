package slash

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	ironserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	egressv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/egress/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// parsed runs the /egress argument parser on line.
func parsed(t *testing.T, line string) (*egressv1.TurnRequest, bool, error) {
	t.Helper()
	words, err := strs.Chat(line)
	if err != nil {
		t.Fatal(err)
	}
	given, err := slash.Parse(name, "", usage, slash.Options{}, line, words)
	if err != nil {
		t.Fatal(err)
	}
	return parse(strings.ToLower(given.Words[0]), given.Words[1:], given)
}

// TestEveryEgressVerbSendsTheTurnItNames verifies the turn request each turning verb sends, with the port and stopped words, and that
// the verbs taking nothing after them refuse words.
func TestEveryEgressVerbSendsTheTurnItNames(t *testing.T) {
	for line, want := range map[string]*egressv1.TurnRequest{
		"on":                             {On: true},
		"off":                            {},
		"setup":                          {On: true, Again: true},
		"setup port 9100 stopped":        {On: true, Again: true, TunnelPort: 9100, Stopped: true},
		"rotate":                         {On: true, Again: true},
		"rotate confirm":                 {On: true, Again: true, Rotate: true},
		"rotate CONFIRM stopped":         {On: true, Again: true, Rotate: true, Stopped: true},
		"source env":                     {On: true, Again: true, NoBitwarden: true},
		"source bitwarden port 9200":     {On: true, Again: true, FromBitwarden: true, TunnelPort: 9200},
		"Source Environment stopped":     {On: true, Again: true, NoBitwarden: true, Stopped: true},
		"setup stopped port 65533":       {On: true, Again: true, TunnelPort: 65533, Stopped: true},
		"rotate confirm port 1 stopped":  {On: true, Again: true, Rotate: true, TunnelPort: 1, Stopped: true},
		"rotate stopped":                 {On: true, Again: true, Stopped: true},
		"rotate confirm stopped port 99": {On: true, Again: true, Rotate: true, TunnelPort: 99, Stopped: true},
	} {
		request, tokens, err := parsed(t, line)
		if err != nil || tokens || !proto.Equal(request, want) {
			t.Errorf("/egress %s = %v, %v, %v, want %v", line, request, tokens, err, want)
		}
	}
	for _, line := range []string{"on now", "off here", "setup port", "setup port 0", "setup port 65534", "setup port many", "source",
		"source vault", "start now", "stop it", "restart all", "reload rules", "status all", "rotate please", "frobnicate"} {
		if request, _, err := parsed(t, line); err == nil {
			t.Errorf("/egress %s = %v, want a usage error", line, request)
		}
	}
	if request, tokens, err := parsed(t, "status tokens"); err != nil || !tokens || request != nil {
		t.Errorf("/egress status tokens = %v, %v, %v, want the whole tokens", request, tokens, err)
	}
}

// TestEgressRefusesWhatTheSenderMayNotDo verifies that a restricted chat may only read the status, that a sender who may not lower a
// protection (tools.GuardOf) is refused every verb that can leave sandboxes without the proxy or change their keys, and that whole
// stand-in tokens are refused outside this computer, all before anything runs.
func TestEgressRefusesWhatTheSenderMayNotDo(t *testing.T) {
	c := commands{}
	ctx := context.Background()
	for _, argument := range []string{"on", "off", "setup", "rotate confirm", "source env", "start", "stop", "restart", "reload", "status tokens"} {
		_, err := c.run(ctx, &slash.Call{SessionID: "session-a", Platform: "chatapp-a", Commands: []string{name}, Argument: argument})
		if argument == "status tokens" {
			if err == nil || !strings.Contains(err.Error(), "only to a client on this computer") {
				t.Errorf("/egress %s in a restricted chat = %v, want the tokens refused", argument, err)
			}
			continue
		}
		if err == nil || err.Error() != "Only /egress status is allowed in this chat." {
			t.Errorf("/egress %s in a restricted chat = %v, want it refused", argument, err)
		}
	}
	const why = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	guarded := tools.WithGuard(ctx, why)
	for _, argument := range []string{"on", "off", "setup", "rotate", "rotate confirm", "source bitwarden", "stop", "restart"} {
		if said, err := c.run(guarded, &slash.Call{SessionID: "session-a", Platform: "tui", Argument: argument}); err == nil || err.Error() != why {
			t.Errorf("/egress %s from a guarded sender = %q, %v, want the guard", argument, said, err)
		}
	}
	for _, verb := range []string{"status", "start", "reload"} {
		if lowers[verb] {
			t.Errorf("/egress %s is refused to a guarded sender, but it lowers nothing", verb)
		}
	}
}

// TestATurnIsWordedLineByLine verifies that what a turn said reaches the chat in order with its outcome, and that a failed turn is an
// error carrying the same lines.
func TestATurnIsWordedLineByLine(t *testing.T) {
	lines := []*egressv1.TurnLine{{Text: "Find your provider keys", Tone: egressv1.Tone_TONE_STEP},
		{Text: "Found 2 secrets in Bitwarden.", Tone: egressv1.Tone_TONE_DETAIL}, {Text: "Keys stay inside.", Tone: egressv1.Tone_TONE_WARN}}
	said, err := turned(ironserver.Turned{Lines: lines, Done: &egressv1.TurnDone{Ok: true, Note: "Hide is On."}})
	if err != nil || said != "Find your provider keys:\n  Found 2 secrets in Bitwarden.\n  Warning: Keys stay inside.\nHide is On." {
		t.Errorf("turned(ok) = %q, %v", said, err)
	}
	if said, err := turned(ironserver.Turned{Lines: lines, Done: &egressv1.TurnDone{Note: "No supported provider API keys are configured."}}); err == nil ||
		said != "" || !strings.HasSuffix(err.Error(), "No supported provider API keys are configured.") || !strings.HasPrefix(err.Error(), "Find your") {
		t.Errorf("turned(failed) = %q, %v, want an error with every line", said, err)
	}
	if said, err := startedText(&egressv1.StartResponse{Refusal: "Hide is off. Run /egress on first."}); err == nil || said != "" ||
		err.Error() != "The key proxy did not start. Hide is off. Run /egress on first." {
		t.Errorf("startedText(refused) = %q, %v", said, err)
	}
	if said, err := startedText(&egressv1.StartResponse{Pid: 42, Port: 9090, Listening: true}); err != nil ||
		said != "The key proxy is running as process 42 on port 9090 and is listening." {
		t.Errorf("startedText(running) = %q, %v", said, err)
	}
}
