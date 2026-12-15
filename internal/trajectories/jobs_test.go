package trajectories

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
	trajectoriesaux "github.com/nickheyer/icebath/v2/internal/trajectories/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const testTokenizerJSON = `{"added_tokens":[{"id":0,"content":"<unk>","special":true}],"pre_tokenizer":{"type":"Whitespace"},"model":{"type":"WordLevel","vocab":{"<unk>":0,"hello":1,"world":2},"unk_token":"<unk>"}}`

// sampleTrajectoryLine is a single trajectory JSONL entry with enough middle turns to compress under Target=15, Summary=5.
const sampleTrajectoryLine = `{"conversations":[` +
	`{"from":"system","value":"hello"},` +
	`{"from":"human","value":"hello"},` +
	`{"from":"gpt","value":"world"},` +
	`{"from":"human","value":"hello hello hello hello hello hello hello hello hello hello hello hello"},` +
	`{"from":"gpt","value":"world world world world world world world world world world world world"},` +
	`{"from":"human","value":"hello"},` +
	`{"from":"gpt","value":"world"},` +
	`{"from":"human","value":"hello"},` +
	`{"from":"gpt","value":"world"}]}` + "\n"

func writeTestTokenizer(t *testing.T, dir string) string {
	t.Helper()
	tok := filepath.Join(dir, "tok")
	if err := os.MkdirAll(tok, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tok, "tokenizer.json"), []byte(testTokenizerJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	return tok
}

type fakeHost struct {
	mu      sync.Mutex
	starts  map[string]bool
	held    map[string]string
	shifted chan struct{}
	passes  int
	notify  chan struct{}
}

func newFakeHost() *fakeHost {
	return &fakeHost{
		starts:  map[string]bool{"default": true},
		held:    map[string]string{},
		shifted: make(chan struct{}),
		notify:  make(chan struct{}, 1),
	}
}

func (h *fakeHost) Starts(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.starts[name]
}

func (h *fakeHost) Held(name string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.held[name]
}

func (h *fakeHost) Shifted() <-chan struct{} {
	h.mu.Lock()
	h.passes++
	ch := h.shifted
	h.mu.Unlock()
	select {
	case h.notify <- struct{}{}:
	default:
	}
	return ch
}

func (h *fakeHost) passCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.passes
}

func (h *fakeHost) shift() {
	h.mu.Lock()
	old := h.shifted
	h.shifted = make(chan struct{})
	h.mu.Unlock()
	close(old)
}

func (h *fakeHost) waitPasses(t *testing.T, want int) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for h.passCount() < want {
		select {
		case <-h.notify:
		case <-deadline:
			t.Fatalf("timed out waiting for Hold pass %d (at %d)", want, h.passCount())
		}
	}
}

// settle shifts once and waits for Hold to enter the next pass, guaranteeing the prior pass finished resume().
func (h *fakeHost) settle(t *testing.T) {
	t.Helper()
	before := h.passCount()
	h.shift()
	h.waitPasses(t, before+1)
}

type stubSpecs struct{ specs []provider.Spec }

func (s stubSpecs) Specs() []provider.Spec { return s.specs }

type gatingWire struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	release chan struct{}
}

func (w *gatingWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{
		provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
			return &gatingClient{wire: w, route: route}, nil
		},
	}
}

type gatingClient struct {
	wire  *gatingWire
	route provider.Route
}

func (c *gatingClient) Route() provider.Route { return c.route }

func (c *gatingClient) Stream(ctx context.Context, _ *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	c.wire.mu.Lock()
	c.wire.calls++
	call := c.wire.calls
	c.wire.mu.Unlock()
	if call == 1 {
		select {
		case c.wire.entered <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.wire.release:
		}
	}
	return &provider.Response{
		Message:      &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "[CONTEXT SUMMARY]: condensed"},
		FinishReason: "stop",
	}, nil
}

func newTestTrajectories(t *testing.T, wire *gatingWire, profiles ...string) (*Trajectories, *config.Config, string) {
	t.Helper()
	root := fsx.Resolved(t.TempDir())
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv(config.ManagedDirEnv, filepath.Join(root, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")

	cfg := config.New(filepath.Join(root, "icebath"))
	providers := provider.New(cfg)
	providers.Register(stubSpecs{specs: []provider.Spec{{
		Name: "acme", BaseURL: "https://acme.test/v1", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey,
	}}})
	catalog := models.New(cfg, &providers.Registry)
	ax := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	trajectoriesaux.Register(ax)
	wires := transport.New(cfg)
	if wire != nil {
		wires.Register(wire)
	}
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme"})
	tk := tokenizers.New(cfg, nil, &wires.Registry, nil)
	tj := New(cfg, ax, &providers.Registry, &wires.Registry, &creds.Registry, tk)

	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	for _, name := range append([]string{"default"}, profiles...) {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if wire != nil {
		for _, name := range append([]string{"default"}, profiles...) {
			pCfg := cfg.In(name)
			if _, err := providers.Add(pCfg, "acme", "", "", ""); err != nil {
				t.Fatal(err)
			}
			if _, err := providers.Connect(pCfg, "acme", "", "", "", map[string]any{providerconfig.APIKeyField: "key-test"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	tok := writeTestTokenizer(t, root)
	return tj, cfg, tok
}

func startHold(t *testing.T, tj *Trajectories, host *fakeHost) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	if host != nil {
		tj.Bind(host)
	}
	go func() {
		defer close(done)
		_ = tj.Hold(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("Hold did not exit after cancel")
		}
	})
	if host != nil {
		host.waitPasses(t, 1)
		host.settle(t)
	} else {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			tj.mu.Lock()
			up := tj.up
			tj.mu.Unlock()
			if up {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("Hold did not become ready")
	}
}

func writeResumableJob(t *testing.T, cfg *config.Config, id, input, tok string) {
	t.Helper()
	dir := filepath.Join(jobsFolder(cfg), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	home := cfg.ProfileDir(cfg.Profile())
	rec := &Job{
		ID:      id,
		Options: Options{Input: input, Tokenizer: tok, Dry: true, Seed: DefaultSeed},
		State:   Stopped,
		Resume:  true,
		Started: time.Now(),
		Output:  filepath.Join(home, "trajectories", "out.jsonl"),
		Home:    home,
		Root:    cfg.Dir(),
		Dir:     dir,
	}
	if err := writeJob(rec); err != nil {
		t.Fatal(err)
	}
}

func TestFollowMovesPathsWithTheProfile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "r")
	other := filepath.Join(t.TempDir(), "s")
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	alpha := filepath.Join(root, "profiles", "alpha")
	beta := filepath.Join(root, "profiles", "beta")

	j := &Job{
		Home: alpha,
		Root: root,
		Options: Options{
			Input:     filepath.Join(alpha, "trajectories", "in.jsonl"),
			Output:    filepath.Join(alpha, "out.jsonl"),
			Tokenizer: filepath.Join(alpha, "tok"),
		},
		Output:      filepath.Join(alpha, "trajectories", "in_compressed.jsonl"),
		MetricsFile: filepath.Join(alpha, "trajectories", "in_compressed_metrics.json"),
	}
	j.follow(beta, root)
	if j.Home != beta {
		t.Fatalf("Home = %q, want %q", j.Home, beta)
	}
	for label, got := range map[string]string{
		"Input":          j.Input,
		"Output":         j.Output,
		"MetricsFile":    j.MetricsFile,
		"Options.Output": j.Options.Output,
		"Tokenizer":      j.Tokenizer,
	} {
		if !fsx.Within(got, beta) {
			t.Errorf("%s = %q, want under %q", label, got, beta)
		}
	}
	if j.Input != filepath.Join(beta, "trajectories", "in.jsonl") {
		t.Fatalf("Input tail changed: %q", j.Input)
	}

	// Paths outside both folders and non-absolute tokenizers stay unchanged.
	ext := filepath.Join(elsewhere, "in.jsonl")
	gamma := filepath.Join(root, "profiles", "gamma", "x.jsonl")
	j2 := &Job{
		Home:    alpha,
		Root:    root,
		Options: Options{Input: ext, Tokenizer: "owner/name"},
		Output:  gamma,
	}
	j2.follow(beta, root)
	if j2.Input != ext || j2.Tokenizer != "owner/name" || j2.Output != gamma {
		t.Fatalf("same-root follow changed outside paths: %+v", j2)
	}

	// Moving Root moves sibling profile paths once and profile paths once.
	newAlpha := filepath.Join(other, "profiles", "alpha")
	j3 := &Job{
		Home:    alpha,
		Root:    root,
		Options: Options{Input: filepath.Join(alpha, "in.jsonl")},
		Output:  gamma,
	}
	j3.follow(newAlpha, other)
	if j3.Input != filepath.Join(newAlpha, "in.jsonl") {
		t.Fatalf("moved profile path = %q, want %q", j3.Input, filepath.Join(newAlpha, "in.jsonl"))
	}
	if j3.Output != filepath.Join(other, "profiles", "gamma", "x.jsonl") {
		t.Fatalf("moved sibling path = %q, want under %q", j3.Output, other)
	}

	// Root moved inside the old root moves a profile path exactly once.
	nestedRoot := filepath.Join(root, "new")
	nestedAlpha := filepath.Join(nestedRoot, "profiles", "alpha")
	j4 := &Job{
		Home:    alpha,
		Root:    root,
		Options: Options{Input: filepath.Join(alpha, "in.jsonl")},
	}
	j4.follow(nestedAlpha, nestedRoot)
	if j4.Input != filepath.Join(nestedAlpha, "in.jsonl") {
		t.Fatalf("nested root move = %q, want %q", j4.Input, filepath.Join(nestedAlpha, "in.jsonl"))
	}

	// Empty Home and Root keep existing paths and record the new folders.
	j5 := &Job{Options: Options{Input: ext}}
	j5.follow(beta, root)
	if j5.Input != ext || j5.Home != beta || j5.Root != root {
		t.Fatalf("empty-origin follow = %+v", j5)
	}
}

func TestContinueAfterAProfileRename(t *testing.T) {
	tj, cfg, tok := newTestTrajectories(t, nil, "alpha")
	startHold(t, tj, nil)

	alphaCfg := cfg.In("alpha")
	inPath := filepath.Join(alphaCfg.ProfileDir("alpha"), "trajectories", "in.jsonl")
	if err := os.MkdirAll(filepath.Dir(inPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inPath, []byte(sampleTrajectoryLine+sampleTrajectoryLine), 0o600); err != nil {
		t.Fatal(err)
	}
	const id = "job-rename"
	writeResumableJob(t, alphaCfg, id, inPath, tok)

	if err := os.Rename(cfg.ProfileDir("alpha"), cfg.ProfileDir("beta")); err != nil {
		t.Fatal(err)
	}
	betaCfg := cfg.In("beta")
	betaDir := cfg.ProfileDir("beta")
	got, err := tj.Job(betaCfg, id)
	if err != nil {
		t.Fatalf("Job(beta): %v", err)
	}
	if !fsx.Within(got.Input, betaDir) || !fsx.Within(got.Output, betaDir) {
		t.Fatalf("Job(beta) paths not rewritten under beta: input=%q output=%q", got.Input, got.Output)
	}
	if _, err := tj.Continue(betaCfg, id); err != nil {
		t.Fatalf("Continue(beta): %v", err)
	}
	finished, err := tj.Follow(t.Context(), betaCfg, id)
	if err != nil {
		t.Fatalf("Follow(beta): %v", err)
	}
	if finished.State != Done {
		t.Fatalf("finished state = %q (reason=%q), want Done", finished.State, finished.Reason)
	}
	if strings.Contains(finished.Reason, filepath.Join("profiles", "alpha")) {
		t.Fatalf("finished reason still names old profile: %q", finished.Reason)
	}
	raw, err := os.ReadFile(filepath.Join(jobsFolder(betaCfg), id, jobFile))
	if err != nil {
		t.Fatal(err)
	}
	var disk map[string]any
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatal(err)
	}
	if disk["profile_dir"] != betaDir {
		t.Fatalf("on-disk profile_dir = %v, want %q", disk["profile_dir"], betaDir)
	}
}

func TestCompressRecordsAbsolutePaths(t *testing.T) {
	tj, cfg, _ := newTestTrajectories(t, nil)
	startHold(t, tj, nil)

	dir := fsx.Resolved(t.TempDir())
	tok := writeTestTokenizer(t, dir)
	inPath := filepath.Join(dir, "in.jsonl")
	if err := os.WriteFile(inPath, []byte(sampleTrajectoryLine), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	j, err := tj.Compress(cfg, Options{Input: "in.jsonl", Tokenizer: "tok", Dry: true})
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}
	if j.Input != inPath {
		t.Fatalf("Input = %q, want %q", j.Input, inPath)
	}
	if !filepath.IsAbs(j.Output) {
		t.Fatalf("Output = %q, want absolute path", j.Output)
	}
	if j.Tokenizer != tok {
		t.Fatalf("Tokenizer = %q, want %q", j.Tokenizer, tok)
	}
	if j.Home != cfg.ProfileDir(cfg.Profile()) || j.Root != cfg.Dir() {
		t.Fatalf("Home/Root = (%q, %q), want (%q, %q)", j.Home, j.Root, cfg.ProfileDir(cfg.Profile()), cfg.Dir())
	}
	_, _ = tj.Follow(t.Context(), cfg, j.ID)

	// A repo tokenizer name that does not exist on disk stays unchanged.
	t.Setenv("HF_ENDPOINT", "http://127.0.0.1:1")
	j2, err := tj.Compress(cfg, Options{Input: "in.jsonl", Tokenizer: "owner/name", Dry: true})
	if err != nil {
		t.Fatalf("Compress(owner/name): %v", err)
	}
	if j2.Tokenizer != "owner/name" {
		t.Fatalf("repo Tokenizer = %q, want \"owner/name\"", j2.Tokenizer)
	}
	_, _ = tj.Stop(cfg, j2.ID)
	_, _ = tj.Follow(t.Context(), cfg, j2.ID)
}

func TestCompressRefusesASampleThatIsNoPercentage(t *testing.T) {
	tj, cfg, tok := newTestTrajectories(t, nil)
	startHold(t, tj, nil)

	inPath := filepath.Join(t.TempDir(), "in.jsonl")
	if err := os.WriteFile(inPath, []byte(sampleTrajectoryLine), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, sample := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -1, 100.5} {
		job, err := tj.Compress(cfg, Options{Input: inPath, Tokenizer: tok, Sample: sample, Dry: true})
		if job != nil || err == nil || err.Error() != "Sample percentage must be from 0 to 100." {
			t.Errorf("Compress(Sample=%v) = (%v, %v), want nil and percentage error", sample, job, err)
		}
	}
	for _, sample := range []float64{0, 100} {
		job, err := tj.Compress(cfg, Options{Input: inPath, Tokenizer: tok, Sample: sample, Dry: true})
		if err != nil || job == nil {
			t.Fatalf("Compress(Sample=%v) = (%v, %v), want job and nil error", sample, job, err)
		}
		_, _ = tj.Follow(t.Context(), cfg, job.ID)
	}
}

func TestHoldReadsNoJobRecordOnAShiftThatChangesNoProfile(t *testing.T) {
	tj, cfg, tok := newTestTrajectories(t, nil)
	host := newFakeHost()
	startHold(t, tj, host)

	inPath := filepath.Join(t.TempDir(), "in.jsonl")
	if err := os.WriteFile(inPath, []byte(sampleTrajectoryLine), 0o600); err != nil {
		t.Fatal(err)
	}
	writeResumableJob(t, cfg, "job-shift", inPath, tok)

	// Shift without changing scheduled profiles does not scan job records.
	host.settle(t)
	host.settle(t)
	rec, err := tj.Job(cfg, "job-shift")
	if err != nil || rec.State != Stopped || !rec.Resume {
		t.Fatalf("after unchanged shift: job = (%+v, %v), want Stopped+Resume", rec, err)
	}

	// Wake triggers a scan and continues the job.
	before := host.passCount()
	tj.Wake()
	host.waitPasses(t, before+1)
	host.settle(t)
	rec, err = tj.Job(cfg, "job-shift")
	if err != nil || (rec.State == Stopped && rec.Resume) {
		t.Fatalf("after Wake: job = (%+v, %v), want continued", rec, err)
	}
	_, _ = tj.Follow(t.Context(), cfg, "job-shift")
}

func TestHoldContinuesJobsWhenAProfileStartsHere(t *testing.T) {
	tj, cfg, tok := newTestTrajectories(t, nil, "synthetic")
	host := newFakeHost()
	host.starts["synthetic"] = false
	startHold(t, tj, host)

	inPath := filepath.Join(t.TempDir(), "in.jsonl")
	if err := os.WriteFile(inPath, []byte(sampleTrajectoryLine), 0o600); err != nil {
		t.Fatal(err)
	}
	synCfg := cfg.In("synthetic")
	writeResumableJob(t, synCfg, "job-syn", inPath, tok)

	host.settle(t)
	host.settle(t)
	if rec, err := tj.Job(synCfg, "job-syn"); err != nil || rec.State != Stopped || !rec.Resume {
		t.Fatalf("before synthetic starts here: job = (%+v, %v), want Stopped+Resume", rec, err)
	}

	host.mu.Lock()
	host.starts["synthetic"] = true
	host.mu.Unlock()
	host.settle(t)
	host.settle(t)
	if rec, err := tj.Job(synCfg, "job-syn"); err != nil || (rec.State == Stopped && rec.Resume) {
		t.Fatalf("after synthetic starts here: job = (%+v, %v), want continued", rec, err)
	}
	_, _ = tj.Follow(t.Context(), synCfg, "job-syn")
}

func TestHoldLeavesAHeldProfileUntilWoken(t *testing.T) {
	tj, cfg, tok := newTestTrajectories(t, nil)
	inPath := filepath.Join(t.TempDir(), "in.jsonl")
	if err := os.WriteFile(inPath, []byte(sampleTrajectoryLine), 0o600); err != nil {
		t.Fatal(err)
	}
	writeResumableJob(t, cfg, "job-held", inPath, tok)

	host := newFakeHost()
	host.held["default"] = "paused"
	startHold(t, tj, host)

	if rec, err := tj.Job(cfg, "job-held"); err != nil || rec.State != Stopped || !rec.Resume {
		t.Fatalf("while held: job = (%+v, %v), want Stopped+Resume", rec, err)
	}

	host.mu.Lock()
	delete(host.held, "default")
	host.mu.Unlock()
	before := host.passCount()
	tj.Wake()
	host.waitPasses(t, before+1)
	host.settle(t)
	if rec, err := tj.Job(cfg, "job-held"); err != nil || (rec.State == Stopped && rec.Resume) {
		t.Fatalf("after clearing hold and Wake: job = (%+v, %v), want continued", rec, err)
	}
	_, _ = tj.Follow(t.Context(), cfg, "job-held")
}

func TestAHaltedJobWakesHoldWhenItEnds(t *testing.T) {
	wire := &gatingWire{entered: make(chan struct{}, 1), release: make(chan struct{})}
	t.Cleanup(func() { close(wire.release) })
	tj, cfg, tok := newTestTrajectories(t, wire)
	host := newFakeHost()
	startHold(t, tj, host)

	inPath := filepath.Join(t.TempDir(), "in.jsonl")
	if err := os.WriteFile(inPath, []byte(sampleTrajectoryLine), 0o600); err != nil {
		t.Fatal(err)
	}
	j, err := tj.Compress(cfg, Options{Input: inPath, Tokenizer: tok, Model: "acme:model-a", Target: 15, Summary: 5})
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}
	select {
	case <-wire.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("job did not reach summary transport")
	}
	// Halt while profile is not held: the job stops with Resume=true, wakes Hold on exit, and finishes Done.
	before := host.passCount()
	if stopped := tj.Halt("default", "synthetic pause"); stopped != 1 {
		t.Fatalf("Halt = %d, want 1", stopped)
	}
	host.waitPasses(t, before+1)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		rec, err := tj.Job(cfg, j.ID)
		if err == nil && rec.State == Done {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec, _ := tj.Job(cfg, j.ID)
	t.Fatalf("halted job did not auto-resume to Done; final record = %+v", rec)
}

func TestHoldRetriesAJobThatCouldNotContinue(t *testing.T) {
	tj, cfg, tok := newTestTrajectories(t, nil)
	inPath := filepath.Join(t.TempDir(), "in.jsonl")
	if err := os.WriteFile(inPath, []byte(sampleTrajectoryLine), 0o600); err != nil {
		t.Fatal(err)
	}
	writeResumableJob(t, cfg, "job-locked", inPath, tok)

	lockPath := filepath.Join(jobsFolder(cfg), "job-locked", jobLock)
	release, ok, err := fsx.TryLock(lockPath)
	if err != nil || !ok {
		t.Fatalf("TryLock(%s) = (%v, %v)", lockPath, ok, err)
	}
	host := newFakeHost()
	startHold(t, tj, host)

	if rec, err := tj.Job(cfg, "job-locked"); err != nil || rec.State != Stopped || !rec.Resume {
		release()
		t.Fatalf("while locked: job = (%+v, %v), want Stopped+Resume", rec, err)
	}
	release()

	// Shift without any profile change still retries because the prior pass could not continue every job.
	host.settle(t)
	host.settle(t)
	if rec, err := tj.Job(cfg, "job-locked"); err != nil || (rec.State == Stopped && rec.Resume) {
		t.Fatalf("after releasing lock and shift: job = (%+v, %v), want continued", rec, err)
	}
	_, _ = tj.Follow(t.Context(), cfg, "job-locked")
}
