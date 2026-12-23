package server_test

import (
	"context"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// heldFolders is a runner registrant holding folders one session's schedules change without asking, as loops do, until tightened.
type heldFolders struct {
	session string
	folders []string
}

func (*heldFolders) Sources() []runs.Source { return nil }

func (h *heldFolders) Tighten(_ context.Context, _ *config.Config, session string) ([]string, error) {
	if session != h.session {
		return nil, nil
	}
	put := h.folders
	h.folders = nil
	return put, nil
}

// TestTighteningASessionClearsWhatItsSchedulesChangeWithoutAsking verifies that moving a session into a shared chat, besides approvals,
// has the runner's registrants clear the folders its schedules change without asking, and reports those folders for the chat notice.
func TestTighteningASessionClearsWhatItsSchedulesChangeWithoutAsking(t *testing.T) {
	agent, cfg, _, _, id := chatting(t)
	host := runs.New(cfg, nil, &sessions.Registry{}, nil)
	t.Cleanup(func() { host.Close() })
	held := &heldFolders{session: id, folders: []string{"/srv/site"}}
	host.Register(held)
	agent.Drives(host)
	put, err := agent.Chats().Tighten(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if put.Asks || !slices.Equal(put.Folders, []string{"/srv/site"}) || len(held.folders) != 0 {
		t.Fatalf("Tighten = %+v with %v still held, want only /srv/site cleared", put, held.folders)
	}
}
