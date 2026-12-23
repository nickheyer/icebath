package runner

import (
	"context"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// chatFront is a registrant that fronts the chat of one session and limits a sender there to /help, /whoami and /status.
type chatFront struct {
	session string
}

func (chatFront) Sources() []Source { return nil }

func (f chatFront) Allows(_ context.Context, _ *config.Config, session string, _ tools.Author) (Allowance, bool) {
	if session != f.session {
		return Allowance{}, false
	}
	return Allowance{Platform: "chatapp-a", Commands: []string{"help", "whoami", "status"}}, true
}

// TestScheduledCommandsAskTheChatThatFrontsTheirSession verifies that Allows answers from the registrant fronting the session's chat,
// that a session no registrant fronts, or a prompt the local user set, gets no answer, and that a sender known only by name is still
// asked about.
func TestScheduledCommandsAskTheChatThatFrontsTheirSession(t *testing.T) {
	rn, cfg := runnerOn(t, settingsOf(t), chatFront{session: "session-a"})
	ctx := t.Context()
	sender := tools.Author{ID: "user-a", Name: "User A"}
	allowed, fronts := rn.Allows(ctx, cfg, "session-a", sender)
	if !fronts || allowed.Platform != "chatapp-a" || !slices.Equal(allowed.Commands, []string{"help", "whoami", "status"}) {
		t.Fatalf("Allows(session-a) = %+v, %v; want the chat's allowance", allowed, fronts)
	}
	if allowed, fronts := rn.Allows(ctx, cfg, "session-b", sender); fronts {
		t.Errorf("Allows(session-b) = %+v, want no chat fronting it", allowed)
	}
	if allowed, fronts := rn.Allows(ctx, cfg, "session-a", tools.Author{}); fronts {
		t.Errorf("Allows for the local user = %+v, want no chat restrictions", allowed)
	}
	if allowed, fronts := rn.Allows(ctx, cfg, "session-a", tools.Author{Name: "User B"}); !fronts || allowed.Platform != "chatapp-a" {
		t.Errorf("Allows for a sender known by name only = %+v, %v; want the chat's allowance", allowed, fronts)
	}
}
