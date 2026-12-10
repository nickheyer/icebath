package sessions

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// On a file another process holds, the scan lists that process, the count has it, every refusal names it whether forced or not, because
// force waives only what the scan could not inspect, and the store has a live writer
func TestAdminProbesAHeldFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, path := quietStore(t)
	file := reapTestFile(t, path)
	child := reapTestChild(t, file)
	file.Close()
	pid := child.Process.Pid
	a := st.Admin()
	held := a.ForeignHolders()
	if !slices.ContainsFunc(held, func(h sessions.Holder) bool { return h.PID == pid && !h.Unsure }) {
		t.Fatalf("the holders %+v lack the child %d that holds the file", held, pid)
	}
	for _, h := range held {
		if !h.Unsure && h.PID != pid {
			t.Fatalf("the holders %+v name a process other than the child %d", held, pid)
		}
	}
	if count, ok := a.HolderCount(); !ok || count < 1 {
		t.Fatalf("the holder count of a held file is %d, %v", count, ok)
	}
	for _, force := range []bool{false, true} {
		if err := a.HeldRefusal("Testing", force); !errors.Is(err, fault.ErrContention) || !strings.Contains(err.Error(), strconv.Itoa(pid)) {
			t.Fatalf("the refusal with force %v is %v, and it names the child %d", force, err, pid)
		}
		if _, _, err := a.SetJournalMode(ctx, "delete", force); !errors.Is(err, fault.ErrContention) ||
			!strings.Contains(err.Error(), strconv.Itoa(pid)) {
			t.Fatalf("the journal mode switch of a held file with force %v answered %v, and it names the child %d", force, err, pid)
		}
	}
	if mode, known, err := headerJournal(path); err != nil || !known || mode != sqliteconfig.WAL {
		t.Fatalf("the header reads %q, %v, %v after the refused switches, and they changed nothing", mode, known, err)
	}
	if !a.LiveWriter(ctx) {
		t.Fatal("a file another process holds has no live writer")
	}
}

// A process that keeps the write-ahead log and the shared memory open after their names were removed holds a retired generation: it is
// listed, and the diagnosis stops before anything opens the file
func TestDeletedSidecarsOfAHeldFile(t *testing.T) {
	t.Parallel()
	st, path := quietStore(t)
	logs := []*os.File{reapTestFile(t, path+"-wal"), reapTestFile(t, path+"-shm")}
	child := reapTestChild(t, logs...)
	for _, file := range logs {
		file.Close()
		if err := os.Remove(file.Name()); err != nil {
			t.Fatal(err)
		}
	}
	pid := child.Process.Pid
	a := st.Admin()
	retired := a.DeletedSidecars()
	if len(retired) == 0 {
		t.Fatal("no process holds a removed log of the file, and the child does")
	}
	for _, h := range retired {
		if h.PID != pid {
			t.Fatalf("the holders of a removed log %+v name a process other than the child %d", retired, pid)
		}
	}
	diagnosis, err := a.Diagnose(t.Context(), &sessionsv1.DiagnoseRequest{DeadlineSeconds: 30, Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(diagnosis.GetDeletedSidecars()) == 0 || diagnosis.GetQuickCheck() != "" || diagnosis.GetJournalMode() != "" ||
		diagnosis.GetWriteHealthy() || diagnosis.GetWriteHealth() != "" {
		t.Fatalf("the diagnosis of a file with a retired log ran checks that open it: %+v", diagnosis)
	}
}

// The write check of a file another process holds runs on a copy, finds the damage of the search index there and leaves the file as it
// was. Over sessions.WriteProbeLimit it skips the copy with sessions.WriteProbeSkipped, unless the caller fixes the store, which probes
// the copy all the same
func TestWriteHealthProbesACopyOfAHeldFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, path, _ := repairFixture(t)
	doctorStaleSegment(t, path)
	file := reapTestFile(t, path)
	reapTestChild(t, file)
	file.Close()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	a := st.Admin()
	for _, fixing := range []bool{false, true} {
		verdict, err := a.WriteHealth(ctx, fixing)
		if err != nil || verdict.Healthy() || verdict.Unavailable || verdict.Reason == "" || verdict.Reason == sessions.WriteProbeSkipped {
			t.Fatalf("the write check of a held damaged file with fixing %v answered %+v, %v", fixing, verdict, err)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("the write check of a held file changed the file")
	}
	probed, err := a.WriteHealth(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, sessions.WriteProbeLimit+4096); err != nil {
		t.Fatal(err)
	}
	if skipped, err := a.WriteHealth(ctx, false); err != nil || skipped.Reason != sessions.WriteProbeSkipped || skipped.Unavailable {
		t.Fatalf("the write check of a held file over the limit answered %+v, %v", skipped, err)
	}
	if fixed, err := a.WriteHealth(ctx, true); err != nil || fixed != probed {
		t.Fatalf("the write check of a held file over the limit while fixing answered %+v, %v, and the probe of the copy found %+v", fixed,
			err, probed)
	}
}
