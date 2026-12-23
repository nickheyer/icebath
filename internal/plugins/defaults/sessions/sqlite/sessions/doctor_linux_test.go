package sessions

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Holding a database file open in another process reports the holder, blocks exclusive actions regardless of force, and runs write checks on a copy.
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
		t.Fatalf("holders %+v missing child pid %d", held, pid)
	}
	for _, h := range held {
		if !h.Unsure && h.PID != pid {
			t.Fatalf("holders %+v include unexpected pid other than child %d", held, pid)
		}
	}
	if count, ok := a.HolderCount(); !ok || count < 1 {
		t.Fatalf("HolderCount = %d, %v", count, ok)
	}
	for _, force := range []bool{false, true} {
		if err := a.HeldRefusal("Testing", force); !errors.Is(err, fault.ErrContention) || !strings.Contains(err.Error(), strconv.Itoa(pid)) {
			t.Fatalf("HeldRefusal(force=%v) = %v, want ErrContention naming pid %d", force, err, pid)
		}
		if _, _, err := a.SetJournalMode(ctx, "delete", force); !errors.Is(err, fault.ErrContention) ||
			!strings.Contains(err.Error(), strconv.Itoa(pid)) {
			t.Fatalf("SetJournalMode(force=%v) = %v, want ErrContention naming pid %d", force, err, pid)
		}
	}
	if mode, known, err := headerJournal(path); err != nil || !known || mode != sqliteconfig.WAL {
		t.Fatalf("headerJournal = %q, %v, %v after refused switches", mode, known, err)
	}
	if !a.LiveWriter(ctx) {
		t.Fatal("LiveWriter = false for externally locked file")
	}
}

// Open handles to deleted WAL/SHM sidecars are reported in DeletedSidecars and stop Diagnose before opening the database.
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
		t.Fatal("expected deleted sidecar holder to be detected")
	}
	for _, h := range retired {
		if h.PID != pid {
			t.Fatalf("deleted sidecar holders %+v include unexpected pid other than %d", retired, pid)
		}
	}
	diagnosis, err := a.Diagnose(t.Context(), &sessionsv1.DiagnoseRequest{DeadlineSeconds: 30, Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(diagnosis.GetDeletedSidecars()) == 0 || diagnosis.GetQuickCheck() != "" || diagnosis.GetJournalMode() != "" ||
		diagnosis.GetWriteHealthy() || diagnosis.GetWriteHealth() != "" {
		t.Fatalf("Diagnose opened database despite deleted sidecar holders: %+v", diagnosis)
	}
}

// WriteHealth on a held file probes a copy without mutating the source, skips large files unless fixing, and still probes during repair.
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
			t.Fatalf("WriteHealth(fix=%v) on damaged held file = %+v, %v", fixing, verdict, err)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("WriteHealth modified the held database file")
	}
	probed, err := a.WriteHealth(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, sessions.WriteProbeLimit+4096); err != nil {
		t.Fatal(err)
	}
	if skipped, err := a.WriteHealth(ctx, false); err != nil || skipped.Reason != sessions.WriteProbeSkipped || skipped.Unavailable {
		t.Fatalf("WriteHealth(fix=false) over probe limit = %+v, %v", skipped, err)
	}
	if fixed, err := a.WriteHealth(ctx, true); err != nil || fixed != probed {
		t.Fatalf("WriteHealth(fix=true) over probe limit = %+v, %v, want %+v", fixed,
			err, probed)
	}
}
