package server

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	batchconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	batchv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/batch/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/batch/v1/batchv1connect"
)

// resumable is a batch service of a profile whose runner has no agent driver, so every row it runs fails at once, and the folder of a
// stopped batch "demo" over a dataset of four prompts.
type resumable struct {
	batches *Batches
	// root is the settings folder's config, and cfg its default profile's
	root    *config.Config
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
	s := &resumable{batches: New(cfg, host, &toolset.Registry, nil, nil), root: cfg, cfg: cfg.In("default"),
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

// A batch that finished with no failed rows has nothing left to run, and a run starts every count again, so Continue refuses it with
// FailedPrecondition, from Go and over the RPC, and leaves its record as it was. Its actions offer remove alone. Once it has failed
// rows, its actions offer continue and Continue runs them.
func TestContinueRefusesACompleteBatchAndKeepsItsCounts(t *testing.T) {
	s := newResumable(t)
	record, err := readRecord(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	record.State, record.Total, record.Done = Done, 4, 4
	record.Usage = Usage{Input: 1200, Output: 300, Calls: 4, Cost: 0.5}
	if err := writeRecord(record); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(s.dir, stateFile))
	if err != nil {
		t.Fatal(err)
	}
	const complete = "Batch demo is complete. Remove it or start another."
	if _, err := s.batches.Continue(s.cfg, "demo"); err == nil || err.Error() != complete {
		t.Fatalf("Continue on a complete batch = %v, want %q", err, complete)
	}
	rpc := service{config: s.root, batches: s.batches}
	srv := server.New(s.root)
	srv.Register(rpc)
	remote := batchv1connect.NewBatchServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
	_, err = remote.Continue(t.Context(), &batchv1.ChangeRequest{Profile: "default", Name: "demo"})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), complete) {
		t.Fatalf("Continue RPC on a complete batch = %v, want FailedPrecondition saying %q", err, complete)
	}
	if s.batches.going(s.cfg.Profile(), "demo") != nil {
		t.Fatal("a refused Continue started the batch")
	}
	after, err := os.ReadFile(filepath.Join(s.dir, stateFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("a refused Continue changed the batch record:\n%s\nwant\n%s", after, before)
	}
	actions := func() []string {
		listed := rpc.list(s.cfg).GetBatches()
		if len(listed) != 1 {
			t.Fatalf("List = %v, want the one batch", listed)
		}
		return listed[0].GetActions()
	}
	if got := actions(); !slices.Equal(got, []string{ActionRemove}) {
		t.Errorf("actions of a complete batch = %v, want [remove]", got)
	}
	record.Done, record.Failed = 2, 2
	if err := writeRecord(record); err != nil {
		t.Fatal(err)
	}
	if got := actions(); !slices.Equal(got, []string{ActionContinue, ActionRemove}) {
		t.Errorf("actions of a batch with failed rows = %v, want [continue remove]", got)
	}
	if again := s.resume(t); again.Skipped != 2 {
		t.Errorf("the continued batch skipped %d rows, want the 2 completed ones", again.Skipped)
	}
}

// Watch sends the batches at once and again after each change, and sends nothing for a wake that changes nothing.
func TestWatchSendsBatchesOnceEachTimeTheyChange(t *testing.T) {
	s := newResumable(t)
	srv := server.New(s.root)
	srv.Register(service{config: s.root, batches: s.batches})
	rpc := batchv1connect.NewBatchServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := rpc.Watch(ctx, &batchv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := first.GetBatches(); len(got) != 1 || got[0].GetState() != Stopped || got[0].GetReason() != "" {
		t.Fatalf("first Watch answer = %v, want the stopped batch demo", got)
	}
	// Another process saving the batch reaches the stream through its record file.
	record, err := readRecord(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	record.Reason = "Stopped by user."
	if err := writeRecord(record); err != nil {
		t.Fatal(err)
	}
	second, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := second.GetBatches(); len(got) != 1 || got[0].GetReason() != "Stopped by user." {
		t.Fatalf("second Watch answer = %v, want demo stopped by the user", got)
	}
	// A wake that changes nothing sends nothing, so the next answer is the removal.
	s.batches.moves.tell()
	time.Sleep(time.Second)
	if _, err := s.batches.Remove(t.Context(), s.cfg, "demo"); err != nil {
		t.Fatal(err)
	}
	third, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := third.GetBatches(); len(got) != 0 {
		t.Fatalf("third Watch answer = %v, want no batches (an unchanged answer was sent again)", got)
	}
}

// Start over the RPC names a batch without a name after its dataset, made unique, takes the batch settings for the optional fields it
// leaves unset, and keeps the ones it sets, even to their zero value.
func TestStartNamesABatchAfterItsDatasetAndTakesUnsetSettings(t *testing.T) {
	s := newResumable(t)
	demo, err := readRecord(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	rpc := service{config: s.root, batches: s.batches}
	// A setting other than 0 tells a retries field left unset from one set to 0.
	if err := s.cfg.Set(batchconfig.Retries, 2); err != nil {
		t.Fatal(err)
	}
	defaults := Defaults(s.cfg)
	if defaults.Retries != 2 {
		t.Fatalf("the retries setting reads %d after setting it to 2", defaults.Retries)
	}
	ended := func(name string) {
		if r := s.batches.going(s.cfg.Profile(), name); r != nil {
			<-r.over
		}
	}
	first, err := rpc.Start(t.Context(), &batchv1.StartRequest{Profile: "default", Options: &batchv1.Options{Dataset: demo.Dataset}})
	if err != nil {
		t.Fatal(err)
	}
	ended(first.GetBatch().GetOptions().GetName())
	if got := first.GetBatch().GetOptions(); got.GetName() != "prompts" || int(got.GetRetries()) != defaults.Retries {
		t.Errorf("Start without a name = %q with %d retries, want prompts with the %d of the setting", got.GetName(), got.GetRetries(),
			defaults.Retries)
	}
	second, err := rpc.Start(t.Context(), &batchv1.StartRequest{Profile: "default",
		Options: &batchv1.Options{Dataset: demo.Dataset, Retries: proto.Int32(0)}})
	if err != nil {
		t.Fatal(err)
	}
	ended(second.GetBatch().GetOptions().GetName())
	if got := second.GetBatch().GetOptions(); got.GetName() != "prompts-2" || got.Retries == nil || got.GetRetries() != 0 {
		t.Errorf("second Start = %q with retries %v, want prompts-2 with the 0 asked for", got.GetName(), got.Retries)
	}
	_, err = rpc.Start(t.Context(), &batchv1.StartRequest{Profile: "default", Options: &batchv1.Options{Name: "demo", Dataset: demo.Dataset}})
	if connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Errorf("Start under a taken name = %v, want AlreadyExists", err)
	}
}
