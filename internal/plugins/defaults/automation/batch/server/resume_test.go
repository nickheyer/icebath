package server

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	batchconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// resumable is a batch service of a profile whose runner has no agent driver, so every row it runs fails at once, and the folder of a
// stopped batch "demo" over a dataset of four prompts.
type resumable struct {
	batches *Batches
	cfg     *config.Config
	dir     string
	prompts []string
}

// newResumable returns a resumable whose batch has the lines of its first two rows in its batch file and lists all four rows as
// completed in its checkpoint and its row file, as a backup copied while the batch's first chunk finished between the copy of the batch
// file and the copy of the checkpoint holds it.
func newResumable(t *testing.T) *resumable {
	t.Helper()
	dir := fsx.Written(t.TempDir())
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	batchconfig.Register(cfg, Choices)
	toolset := tools.New(cfg, nil)
	stores := sessions.New(cfg, nil)
	host := runner.New(cfg, &toolset.Registry, &stores.Registry, nil)
	host.Serve()
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &resumable{batches: New(cfg, host, &toolset.Registry, nil, nil), cfg: cfg.In("default"),
		prompts: []string{"First prompt.", "Second prompt.", "Third prompt.", "Fourth prompt."}}
	s.batches.ctx = ctx
	t.Cleanup(func() {
		cancel()
		s.batches.group.Wait()
		host.Close()
		stores.Close()
		cfg.Close()
	})
	dataset := filepath.Join(dir, "prompts.jsonl")
	var lines []string
	for _, prompt := range s.prompts {
		lines = append(lines, `{"prompt":"`+prompt+`"}`)
	}
	if err := os.WriteFile(dataset, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.dir = filepath.Join(Folder(s.cfg), "demo")
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	started := time.Now().Add(-time.Hour)
	record := &Record{Options: Options{Name: "demo", Dataset: dataset, Size: 4, Workers: 1, Restricted: true, Speed: "normal"},
		State: Stopped, Started: started, Ended: started.Add(time.Minute), Folder: s.dir}
	if err := writeRecord(record); err != nil {
		t.Fatal(err)
	}
	for index, prompt := range s.prompts[:2] {
		line := `{"prompt_index":` + strconv.Itoa(index) + `,"conversations":[{"from":"system","value":"You are a helpful agent."},` +
			`{"from":"human","value":"` + prompt + `"},{"from":"gpt","value":"Done."}],"completed":true}`
		if err := appendLine(batchFile(s.dir, 0), []byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	for index, prompt := range s.prompts {
		if err := appendRow(s.dir, Row{Index: index, State: rowDone, Attempts: 1, Started: started, Ended: started, Prompt: prompt}); err != nil {
			t.Fatal(err)
		}
	}
	checkpoint := `{"run_name":"demo","completed_prompts":[0,1,2,3],"batch_stats":{"0":{"processed":4,"skipped":0,"discarded_no_reasoning":0}}}`
	if err := os.WriteFile(filepath.Join(s.dir, checkpointFile), []byte(checkpoint), 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

// resume continues the batch and waits for its run to end.
func (s *resumable) resume(t *testing.T) *Record {
	t.Helper()
	if _, err := s.batches.Continue(s.cfg, "demo"); err != nil {
		t.Fatal(err)
	}
	if r := s.batches.going(s.cfg.Profile(), "demo"); r != nil {
		<-r.over
	}
	record, err := s.batches.Record(s.cfg, "demo")
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// A row the checkpoint lists as completed whose line is not in the batch files has no trajectory to combine, so a resumed batch runs it
// again instead of skipping it and reporting the batch done without it. The rows whose lines are there stay done.
func TestAResumedBatchRunsTheRowsItsCheckpointListsWithoutALine(t *testing.T) {
	s := newResumable(t)
	record := s.resume(t)
	if record.State != Done {
		t.Fatalf("the resumed batch ended %q (%s), want done", record.State, record.Reason)
	}
	rows := readRows(s.dir)
	for _, index := range []int{2, 3} {
		if row := rows[index]; row.State != rowFailed || !row.Started.After(record.Started.Add(-time.Second)) {
			t.Errorf("row %d without a line reads %q started %v, want it run again by the resumed batch (failed here, as no agent runs)",
				index, row.State, row.Started)
		}
	}
	if record.Failed != 2 || record.Skipped != 2 {
		t.Errorf("the resumed batch ran %d failed rows and skipped %d, want rows 2 and 3 run again and rows 0 and 1 skipped",
			record.Failed, record.Skipped)
	}
	cp, _ := readCheckpoint(s.dir, "demo")
	if cp.completed[2] || cp.completed[3] || !cp.completed[0] || !cp.completed[1] {
		t.Errorf("the checkpoint lists %v after the resumed batch, want rows 0 and 1 only", cp.completed)
	}
}
