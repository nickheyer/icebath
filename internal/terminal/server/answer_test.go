package server_test

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	terminalv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1"
)

// TestASudoAnswerSentAgainIsTakenOnce verifies that a sudo password sent again with the same request ID gets the first answer and reaches
// the waiting prompt once, and that the same answer with another request ID, and with none, runs again and finds the prompt gone.
func TestASudoAnswerSentAgainIsTakenOnce(t *testing.T) {
	srv, cfg, tm := setupSudoCapabilityServer(t)
	events, stop := tm.SudoAsks("default", nil, nil)
	defer stop()
	done := make(chan string, 1)
	go func() {
		done <- tm.AskSudo(t.Context(), cfg, "", "apt-get update", nil)
	}()
	var asked string
	select {
	case event := <-events:
		asked = event.Ask.ID
	case <-time.After(10 * time.Second):
		t.Fatal("the sudo prompt was never asked")
	}
	client := sudoClientForWindow(srv, "0000000000000021")
	answering := func(id string) (*terminalv1.AnswerSudoResponse, error) {
		return client.Answer(t.Context(), &terminalv1.AnswerSudoRequest{Profile: "default", Id: asked, Password: "once-password", RequestId: id})
	}
	first, err := answering("request-a")
	if err != nil || first.GetGone() {
		t.Fatalf("the first Answer = (%v, %v), want the prompt answered", first, err)
	}
	if password := <-done; password != "once-password" {
		t.Fatalf("AskSudo() = %q, want once-password", password)
	}
	again, err := answering("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("Answer sent again with its request ID = (%v, %v), want the first answer %v", again, err, first)
	}
	for _, id := range []string{"request-b", ""} {
		if reply, err := answering(id); err != nil || !reply.GetGone() {
			t.Errorf("Answer with request ID %q = (%v, %v), want it run again and the prompt gone", id, reply, err)
		}
	}
}
