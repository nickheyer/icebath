package trajectories

import (
	"os"
	"path/filepath"
	"testing"
)

// Verify a job continued after its process died partway through writing a checkpoint line keeps every trajectory it finishes: the cut
// line is closed off, so the first line the continued job writes is read on its own instead of being lost with the cut one.
func TestAContinuedJobKeepsTheLineAfterACutCheckpoint(t *testing.T) {
	tj, cfg, tok := newTestTrajectories(t, nil)
	startHold(t, tj, nil)
	input := filepath.Join(cfg.ProfileDir(cfg.Profile()), "trajectories", "in.jsonl")
	if err := os.MkdirAll(filepath.Dir(input), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, []byte(sampleTrajectoryLine+sampleTrajectoryLine), 0o600); err != nil {
		t.Fatal(err)
	}
	const id = "job-cut"
	writeResumableJob(t, cfg, id, input, tok)
	dir := filepath.Join(JobsFolder(cfg), id)
	// A job reads its inputs from its own copy, trajectories.jsonl, which its checkpoint lines name.
	if err := os.WriteFile(filepath.Join(dir, doneFile), []byte(`{"file":"trajectories.jsonl","li`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tj.Continue(cfg, id); err != nil {
		t.Fatal(err)
	}
	finished, err := tj.Follow(t.Context(), cfg, id)
	if err != nil {
		t.Fatal(err)
	}
	if finished.State != Done {
		t.Fatalf("the continued job ended %q (%s), want done", finished.State, finished.Reason)
	}
	if kept := readFinished(dir)["trajectories.jsonl"]; len(kept) != 2 {
		t.Errorf("the checkpoint keeps %d of the 2 finished trajectories after a cut line, want both", len(kept))
	}
}
