package install

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

func TestUpdateRestartRequiresLiveRequestAtShutdown(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for _, outcome := range []string{"restart", "before answer", "skipped", "updater exited"} {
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
			if outcome != "before answer" {
				p.answer()
				if marks != 0 || p.answered[r.ID].State != Noticed {
					t.Fatalf("acknowledging update gave %d marks and ack %+v", marks, p.answered[r.ID])
				}
			}
			want := 0
			switch outcome {
			case "skipped":
				if err := removeAsk(r.ID); err != nil {
					t.Fatal(err)
				}
			case "updater exited":
				release()
			case "restart", "before answer":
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

func TestAskedWaitAndWaitNoticedWakeOnAckWrite(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	target := Process{PID: 4242, key: "target-4242"}
	release, ok, err := fsx.TryLock(lockPath(target.key))
	if err != nil || !ok {
		t.Fatalf("lock target: %v", err)
	}
	defer release()

	r := record{ID: "wait-watch", By: "requester", State: asking, Reason: Updating, Want: End, Until: time.Now().Add(5 * time.Second)}
	if err := writeAsk(r); err != nil {
		t.Fatal(err)
	}
	defer removeAsk(r.ID)
	asked := &Asked{record: r, processes: []Process{target}}

	writeAck := func(state string) {
		data, err := json.Marshal(Ack{PID: target.PID, Want: End, State: state, At: time.Now()})
		if err != nil {
			t.Errorf("marshal ack: %v", err)
			return
		}
		if err := fsx.Write(filepath.Join(answersDir(r.ID), target.key+".json"), data, 0o600); err != nil {
			t.Errorf("write ack: %v", err)
		}
	}

	go func() {
		time.Sleep(50 * time.Millisecond)
		writeAck(Ready)
	}()
	began := time.Now()
	acks := asked.Wait(t.Context())
	if elapsed := time.Since(began); elapsed >= 3*time.Second {
		t.Fatalf("Wait took %v, want prompt watch wakeup", elapsed)
	}
	if len(acks) != 1 || acks[0].State != Ready {
		t.Fatalf("Wait acks = %+v, want one Ready ack", acks)
	}

	go func() {
		time.Sleep(50 * time.Millisecond)
		writeAck(Noticed)
	}()
	began = time.Now()
	asked.WaitNoticed(t.Context(), 5*time.Second)
	if elapsed := time.Since(began); elapsed >= 3*time.Second {
		t.Fatalf("WaitNoticed took %v, want prompt watch wakeup", elapsed)
	}
	if ack, ok := asked.Ack(target); !ok || ack.State != Noticed {
		t.Fatalf("Ack(target) = (%+v, %v), want Noticed", ack, ok)
	}
}
