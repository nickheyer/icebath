package install

import (
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

func TestUpdateRestartRequiresLiveRequestAtShutdown(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for _, outcome := range []string{"restart", "skipped", "updater exited"} {
		t.Run(outcome, func(t *testing.T) {
			r := record{ID: "update", By: "updater", State: going, Reason: Updating, Want: Spare}
			release, ok, err := fsx.TryLock(lockPath(r.By))
			if err != nil || !ok {
				t.Fatalf("lock updater: %v", err)
			}
			if outcome != "updater exited" {
				defer release()
			}
			if err := writeAsk(r); err != nil {
				t.Fatal(err)
			}
			defer removeAsk(r.ID)
			p := &Presence{
				self:     Process{key: "server", Purpose: Server, Supervisor: Supervisor{Kind: Systemd}},
				answered: map[string]Ack{},
			}
			marks := 0
			p.Restarts(func() { marks++ })
			p.answer()
			if marks != 0 || p.answered[r.ID].State != Noticed {
				t.Fatalf("acknowledging update gave %d marks and ack %+v", marks, p.answered[r.ID])
			}
			want := 0
			switch outcome {
			case "skipped":
				if err := removeAsk(r.ID); err != nil {
					t.Fatal(err)
				}
			case "updater exited":
				release()
			case "restart":
				want = 1
			}
			p.MarkUpdateRestart()
			p.MarkUpdateRestart()
			if marks != want {
				t.Fatalf("got %d restart marks, want %d", marks, want)
			}
		})
	}
}
