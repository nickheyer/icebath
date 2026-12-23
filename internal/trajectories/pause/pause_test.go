package pause

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/tokenizers"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	trajectoriesaux "github.com/lotekrelay/icebath/v2/internal/trajectories/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const testTokenizerJSON = `{"added_tokens":[{"id":0,"content":"<unk>","special":true}],"pre_tokenizer":{"type":"Whitespace"},"model":{"type":"WordLevel","vocab":{"<unk>":0,"hello":1,"world":2},"unk_token":"<unk>"}}`

const testTrajectoryLine = `{"conversations":[` +
	`{"from":"system","value":"hello"},` +
	`{"from":"human","value":"hello"},` +
	`{"from":"gpt","value":"world"},` +
	`{"from":"human","value":"hello hello hello hello hello hello hello hello hello hello hello hello"},` +
	`{"from":"gpt","value":"world world world world world world world world world world world world"},` +
	`{"from":"human","value":"hello"},` +
	`{"from":"gpt","value":"world"},` +
	`{"from":"human","value":"hello"},` +
	`{"from":"gpt","value":"world"}]}` + "\n"

type stubSpecs struct{ specs []provider.Spec }

func (s stubSpecs) Specs() []provider.Spec { return s.specs }

type blockingWire struct {
	mu      sync.Mutex
	entered chan struct{}
	release chan struct{}
	open    bool
}

func newBlockingWire() *blockingWire {
	return &blockingWire{entered: make(chan struct{}, 16), release: make(chan struct{})}
}

func (w *blockingWire) allowAll() {
	w.mu.Lock()
	if !w.open {
		w.open = true
		close(w.release)
	}
	w.mu.Unlock()
}

func (w *blockingWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{
		provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
			return &blockingClient{wire: w, route: route}, nil
		},
	}
}

type blockingClient struct {
	wire  *blockingWire
	route provider.Route
}

func (c *blockingClient) Route() provider.Route { return c.route }

func (c *blockingClient) Stream(ctx context.Context, _ *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	select {
	case c.wire.entered <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.wire.release:
		return &provider.Response{
			Message:      &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "[CONTEXT SUMMARY]: summary"},
			FinishReason: "stop",
		}, nil
	}
}

type fakeHost struct {
	mu      sync.Mutex
	held    map[string]string
	onHeld  func(profile string) string
	shifted chan struct{}
	passes  int
	notify  chan struct{}
}

func newFakeHost() *fakeHost {
	return &fakeHost{
		held:    map[string]string{},
		shifted: make(chan struct{}),
		notify:  make(chan struct{}, 1),
	}
}

func (h *fakeHost) Starts(string) bool { return true }

func (h *fakeHost) Held(profile string) string {
	h.mu.Lock()
	fn := h.onHeld
	why := h.held[profile]
	h.mu.Unlock()
	if fn != nil {
		return fn(profile)
	}
	return why
}

func (h *fakeHost) setHeld(profile, why string) {
	h.mu.Lock()
	if why == "" {
		delete(h.held, profile)
	} else {
		h.held[profile] = why
	}
	h.mu.Unlock()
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

func (h *fakeHost) settle(t *testing.T) {
	t.Helper()
	before := h.passCount()
	h.shift()
	h.waitPasses(t, before+1)
}

type pauseRig struct {
	tj   *trajectories.Trajectories
	cfg  *config.Config
	host *fakeHost
	wire *blockingWire
	h    held
	in   string
	tok  string
}

func newPauseRig(t *testing.T) *pauseRig {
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
	wire := newBlockingWire()
	wires := transport.New(cfg)
	wires.Register(wire)
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme"})
	tk := tokenizers.New(cfg, nil, &wires.Registry, nil)
	tj := trajectories.New(cfg, ax, &providers.Registry, &wires.Registry, &creds.Registry, tk)

	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	for _, name := range []string{"default", "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		pCfg := cfg.In(name)
		if _, err := providers.Add(pCfg, "acme", "", "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := providers.Connect(pCfg, "acme", "", "", "", map[string]any{providerconfig.APIKeyField: "key-test"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}

	tok := filepath.Join(root, "tok")
	if err := os.MkdirAll(tok, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tok, "tokenizer.json"), []byte(testTokenizerJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	inPath := filepath.Join(root, "in.jsonl")
	if err := os.WriteFile(inPath, []byte(testTrajectoryLine), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	host := newFakeHost()
	tj.Bind(host)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = tj.Hold(ctx)
	}()
	t.Cleanup(func() {
		wire.allowAll()
		cancel()
		<-done
	})
	// Wait until Hold has completed its first pass (t.up == true) and is parked in select,
	// so no background continuing(host) call races with later assertions on host.Held.
	if _, err := tj.Begin(t.Context(), cfg, trajectories.Options{}); err == trajectories.ErrDown {
		t.Fatalf("trajectories service did not start: %v", err)
	}

	return &pauseRig{tj: tj, cfg: cfg, host: host, wire: wire, h: held{trajectories: tj}, in: inPath, tok: tok}
}

func (r *pauseRig) startBlockingJob(t *testing.T, profile string) *trajectories.Job {
	t.Helper()
	job, err := r.tj.Compress(r.cfg.In(profile), trajectories.Options{
		Input: r.in, Tokenizer: r.tok, Model: "acme:model-a", Target: 15, Summary: 5,
	})
	if err != nil {
		t.Fatalf("Compress(%s): %v", profile, err)
	}
	select {
	case <-r.wire.entered:
	case <-time.After(10 * time.Second):
		t.Fatalf("job %s in %s did not reach transport", job.ID, profile)
	}
	return job
}

// waitJobState polls until job id is no longer active in this process and its stored state equals want.
func (r *pauseRig) waitJobState(t *testing.T, profile, id, want string) *trajectories.Job {
	t.Helper()
	pCfg := r.cfg.In(profile)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !r.tj.Here(pCfg, id) {
			rec, err := r.tj.Job(pCfg, id)
			if err == nil && rec.State == want {
				return rec
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	rec, err := r.tj.Job(pCfg, id)
	t.Fatalf("timed out waiting for job %s in %s to reach %q (here=%v rec=%+v err=%v)", id, profile, want, r.tj.Here(pCfg, id), rec, err)
	return nil
}

func TestHaltStopsScopedAndGlobalJobs(t *testing.T) {
	r := newPauseRig(t)
	defJob := r.startBlockingJob(t, "default")
	workJob := r.startBlockingJob(t, "work")

	// Mark work held so Hold does not auto-resume it immediately after Halt.
	r.host.setHeld("work", "Work profile is paused.")
	if stopped := r.h.Halt(t.Context(), pause.Stop{Profile: "work", Reason: "maintenance"}); stopped != 1 {
		t.Fatalf("Halt(work) = %d, want 1", stopped)
	}
	rec := r.waitJobState(t, "work", workJob.ID, trajectories.Stopped)
	if !rec.Resume || !strings.Contains(rec.Reason, "The profile work was paused") {
		t.Fatalf("stopped work job = %+v, want Stopped+Resume with pause reason", rec)
	}
	if !r.tj.Here(r.cfg.In("default"), defJob.ID) {
		t.Fatal("default job was stopped by work-scoped Halt")
	}

	// Global Halt stops remaining jobs across all profiles; a second Halt returns 0.
	r.host.setHeld("default", "Icebath is paused.")
	if stopped := r.h.Halt(t.Context(), pause.Stop{}); stopped != 1 {
		t.Fatalf("global Halt = %d, want 1", stopped)
	}
	defRec := r.waitJobState(t, "default", defJob.ID, trajectories.Stopped)
	if !defRec.Resume {
		t.Fatalf("stopped default job = %+v, want Stopped+Resume", defRec)
	}
	if again := r.h.Halt(t.Context(), pause.Stop{}); again != 0 {
		t.Fatalf("second global Halt = %d, want 0", again)
	}
}

func TestHeldProfileWithoutHaltLeavesRunningJobAndRefusesNewWork(t *testing.T) {
	r := newPauseRig(t)
	running := r.startBlockingJob(t, "work")

	const notice = "The profile work is paused."
	r.host.setHeld("work", notice)
	r.host.settle(t)
	r.host.settle(t)

	if !r.tj.Here(r.cfg.In("work"), running.ID) {
		t.Fatal("Shifted stopped a running job when Halt was not called")
	}
	if _, err := r.tj.Compress(r.cfg.In("work"), trajectories.Options{
		Input: r.in, Tokenizer: r.tok, Dry: true,
	}); err == nil || err.Error() != notice {
		t.Fatalf("Compress while held = %v, want %q", err, notice)
	}

	// Stop the job explicitly and check Continue is also refused with the pause notice.
	if _, err := r.tj.Stop(r.cfg.In("work"), running.ID); err != nil {
		t.Fatal(err)
	}
	r.waitJobState(t, "work", running.ID, trajectories.Stopped)
	if _, err := r.tj.Continue(r.cfg.In("work"), running.ID); err == nil || err.Error() != notice {
		t.Fatalf("Continue while held = %v, want %q", err, notice)
	}
}

func TestResumeContinuesOnlyUnheldProfilesWithoutWarnLog(t *testing.T) {
	r := newPauseRig(t)
	workJob := r.startBlockingJob(t, "work")
	r.host.setHeld("work", "Another stop holds work.")
	if stopped := r.h.Halt(t.Context(), pause.Stop{Profile: "work"}); stopped != 1 {
		t.Fatalf("Halt(work) = %d, want 1", stopped)
	}
	r.waitJobState(t, "work", workJob.ID, trajectories.Stopped)
	r.host.settle(t)

	// Capture zerolog warnings while resuming a still-held profile.
	var logBuf bytes.Buffer
	prev := log.Logger
	log.Logger = zerolog.New(&logBuf)
	t.Cleanup(func() { log.Logger = prev })

	before := r.host.passCount()
	r.h.Resume(t.Context(), pause.Stop{Profile: "work"})
	r.host.waitPasses(t, before+1)
	r.host.settle(t)

	rec, err := r.tj.Job(r.cfg.In("work"), workJob.ID)
	if err != nil || rec.State != trajectories.Stopped || !rec.Resume {
		t.Fatalf("job resumed while still held: %+v, %v", rec, err)
	}
	if strings.Contains(logBuf.String(), "Failed to resume") {
		t.Fatalf("logged unexpected Failed to resume warning for held profile: %s", logBuf.String())
	}

	// Once Held is cleared, Resume wakes Hold and finishes the interrupted job.
	r.wire.allowAll()
	r.host.setHeld("work", "")
	before = r.host.passCount()
	r.h.Resume(t.Context(), pause.Stop{Profile: "work"})
	r.host.waitPasses(t, before+1)
	r.host.settle(t)

	r.waitJobState(t, "work", workJob.ID, trajectories.Done)
}

func TestHoldsCountsInterruptedJobsMarkedToResume(t *testing.T) {
	r := newPauseRig(t)
	j1 := r.startBlockingJob(t, "work")
	j2 := r.startBlockingJob(t, "work")
	// Stop j2 manually (Resume stays false).
	if _, err := r.tj.Stop(r.cfg.In("work"), j2.ID); err != nil {
		t.Fatal(err)
	}
	if rec := r.waitJobState(t, "work", j2.ID, trajectories.Stopped); rec.Resume {
		t.Fatalf("manually stopped job has Resume=true: %+v", rec)
	}
	// Halt j1 (Resume becomes true).
	r.host.setHeld("work", "Paused.")
	if stopped := r.h.Halt(t.Context(), pause.Stop{Profile: "work"}); stopped != 1 {
		t.Fatalf("Halt(work) = %d, want 1", stopped)
	}
	r.waitJobState(t, "work", j1.ID, trajectories.Stopped)

	holds := r.h.Holds(r.cfg.In("work"))
	if len(holds) != 1 || holds[0].Title != "Trajectory compression" || holds[0].Waiting != 1 {
		t.Fatalf("Holds(work) = %+v, want 1 hold titled Trajectory compression with Waiting=1", holds)
	}
}

func TestSpawnRefusesWhenHeldTurnsActiveUnderLock(t *testing.T) {
	r := newPauseRig(t)
	const notice = "Paused just before spawn."
	calls := 0
	r.host.mu.Lock()
	r.host.onHeld = func(profile string) string {
		if profile != "work" {
			return ""
		}
		calls++
		return notice
	}
	r.host.mu.Unlock()

	job, err := r.tj.Compress(r.cfg.In("work"), trajectories.Options{
		Input: r.in, Tokenizer: r.tok, Dry: true,
	})
	if job != nil || err == nil || err.Error() != notice {
		t.Fatalf("Compress = (%v, %v), want nil and %q", job, err, notice)
	}
	if calls != 1 {
		t.Fatalf("Held checked %d times during Compress, want 1 (inside spawn under lock)", calls)
	}
	if left := r.tj.Jobs(r.cfg.In("work")); len(left) != 0 {
		t.Fatalf("refused Compress left job records behind: %+v", left)
	}
}
