package setup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

type testBlanker struct {
	steps  []Step
	blanks []Blank
}

func (b testBlanker) Steps(*config.Config) []Step { return b.steps }

func (b testBlanker) Blank(*config.Config) []Blank { return b.blanks }

func testSetupEnv(t *testing.T) (*config.Config, *Setup, string) {
	t.Helper()
	dir := t.TempDir()
	xdg := filepath.Join(dir, "xdg")
	home := filepath.Join(dir, "home")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", xdg)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ICEBATH_HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{
		Key:   "test",
		Title: "Test",
		Settings: []config.Setting{
			{Key: "test.note", Title: "Test note", Default: ""},
			{Key: "test.feature", Title: "Test feature", Default: true},
		},
	}})
	st := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg, st, xdg
}

func TestHostOnlyStepsHiddenAndRefusedForRemoteCaller(t *testing.T) {
	cfg, st, _ := testSetupEnv(t)
	var hostLookCalls atomic.Int32
	var hostProveCalls atomic.Int32
	st.Register(Steps{
		{
			Step: firstrun.Step{ID: "profile-step", Title: "Profile step", Order: 10, Needed: true},
			Look: func(_ context.Context, _ *config.Config, caller Caller) firstrun.Found {
				if caller.Here {
					return firstrun.Found{Said: "Local profile view."}
				}
				return firstrun.Found{Said: "Remote profile view."}
			},
			Prove: func(context.Context, *config.Config, Caller) (Proof, error) {
				return Proof{Worked: true, Said: "Profile check passed."}, nil
			},
		},
		{
			Step: firstrun.Step{ID: "host-step", Title: "Host step", Order: 20, Scope: firstrun.ScopeHost, Ways: []string{firstrun.Quick}},
			Look: func(context.Context, *config.Config, Caller) firstrun.Found {
				hostLookCalls.Add(1)
				return firstrun.Found{Said: "Host detail."}
			},
			Prove: func(context.Context, *config.Config, Caller) (Proof, error) {
				hostProveCalls.Add(1)
				return Proof{Worked: true, Said: "Host check passed."}, nil
			},
		},
	})

	ctx := context.Background()
	remoteSteps := st.Look(ctx, cfg, Caller{Here: false})
	for _, step := range remoteSteps {
		if step.Scope == firstrun.ScopeHost {
			t.Fatalf("remote Look included host-only step %q", step.ID)
		}
	}
	if got := hostLookCalls.Load(); got != 0 {
		t.Fatalf("host-only Look ran %d times for remote caller, want 0", got)
	}

	if _, _, err := st.Mark(ctx, cfg, Caller{Here: false}, MarkSkip, "host-step"); !errors.Is(err, ErrHostOnly) {
		t.Fatalf("remote Mark on host-step error = %v, want ErrHostOnly", err)
	}
	if _, _, err := st.Mark(ctx, cfg, Caller{Here: false}, MarkSkip, "unknown-step"); err == nil {
		t.Fatal("Mark on unknown step succeeded, want error")
	}
	if _, err := st.Prove(ctx, cfg, Caller{Here: false}, "host-step"); !errors.Is(err, ErrHostOnly) {
		t.Fatalf("remote Prove on host-step error = %v, want ErrHostOnly", err)
	}
	if got := hostProveCalls.Load(); got != 0 {
		t.Fatalf("host-only Prove ran %d times for remote caller, want 0", got)
	}

	localSteps := st.Look(ctx, cfg, Caller{Here: true})
	sawHost := false
	for _, step := range localSteps {
		if step.ID == "host-step" {
			sawHost = true
		}
	}
	if !sawHost {
		t.Fatal("local Look omitted host-step")
	}
	if got := hostLookCalls.Load(); got != 1 {
		t.Fatalf("host-only Look ran %d times for local caller, want 1", got)
	}
	proof, err := st.Prove(ctx, cfg, Caller{Here: true}, "host-step")
	if err != nil || !proof.Worked {
		t.Fatalf("local Prove(host-step) = (%+v, %v), want worked with nil error", proof, err)
	}
	if got := hostProveCalls.Load(); got != 1 {
		t.Fatalf("host-only Prove ran %d times for local caller, want 1", got)
	}
}

func TestDueCacheAndRemoteUsedMarkerIsolation(t *testing.T) {
	cfg, st, xdg := testSetupEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st.Follow(ctx)

	st.Register(Steps{
		{
			Step: firstrun.Step{ID: "lang-step", Title: "Language", Order: 10, First: true},
			Look: func(ctx context.Context, _ *config.Config, caller Caller) firstrun.Found {
				if caller.Here {
					return firstrun.Found{Said: "Local host language."}
				}
				return firstrun.Found{Said: "Remote language " + lang.Of(ctx).ID() + "."}
			},
		},
		{
			Step: firstrun.Step{ID: "host-needed", Title: "Host", Order: 20, Needed: true, Scope: firstrun.ScopeHost},
			Look: func(context.Context, *config.Config, Caller) firstrun.Found {
				return firstrun.Found{Said: "Missing on host."}
			},
		},
	})

	en, _ := lang.Describe("en")
	fr, _ := lang.Describe("fr")
	remoteEN := st.State(lang.With(ctx, lang.New(en)), cfg, Caller{Here: false})
	remoteFR := st.State(lang.With(ctx, lang.New(fr)), cfg, Caller{Here: false})
	if remoteEN.Due || !remoteEN.Ready {
		t.Fatalf("remote State = %+v, want Due=false Ready=true without host step or freshInstall", remoteEN)
	}
	if remoteEN.Revision == "" || remoteFR.Revision == "" || remoteEN.Revision == remoteFR.Revision {
		t.Fatalf("remote revisions en=%q fr=%q should be distinct non-empty values", remoteEN.Revision, remoteFR.Revision)
	}

	localState := st.State(ctx, cfg, Caller{Here: true})
	if !localState.Due || localState.Ready {
		t.Fatalf("local State = %+v, want Due=true Ready=false with host-needed step", localState)
	}
	if localState.Revision == remoteEN.Revision {
		t.Fatalf("local and remote revisions collided: %q", localState.Revision)
	}

	// Remote finish must not create the host-wide used marker.
	if _, _, err := st.Mark(ctx, cfg, Caller{Here: false}, MarkFinish, ""); err != nil {
		t.Fatalf("remote MarkFinish error = %v", err)
	}
	userConfigDir, userConfigErr := os.UserConfigDir()
	marker := filepath.Join(xdg, "icebath-used.json")
	if userConfigErr == nil {
		marker = filepath.Join(userConfigDir, "icebath-used.json")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("remote MarkFinish created host marker %s", marker)
	}

	// Local finish writes the host-wide used marker.
	if _, _, err := st.Mark(ctx, cfg, Caller{Here: true}, MarkFinish, ""); err != nil {
		t.Fatalf("local MarkFinish error = %v", err)
	}
	if userConfigErr == nil {
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("local MarkFinish did not write host marker %s: %v", marker, err)
		}
	}
}

func TestStartProtectsActiveWatcherAndSwitchesWayAfterFinish(t *testing.T) {
	cfg, st, _ := testSetupEnv(t)
	st.Register(Steps{
		{
			Step: firstrun.Step{ID: "step-a", Title: "Step A", Order: 10, Ways: []string{firstrun.Quick}},
			Look: func(context.Context, *config.Config, Caller) firstrun.Found {
				return firstrun.Found{Said: "Waiting."}
			},
		},
		{
			Step: firstrun.Step{ID: "step-b", Title: "Step B", Order: 20, Ways: []string{firstrun.Full}},
			Look: func(context.Context, *config.Config, Caller) firstrun.Found {
				return firstrun.Found{Said: "Waiting."}
			},
		},
	})

	ctx := context.Background()
	winA := Caller{Here: true, Window: "aaaaaaaaaaaaaaaa"}
	winB := Caller{Here: true, Window: "bbbbbbbbbbbbbbbb"}

	if _, _, _, err := st.Start(ctx, cfg, winA, false, false, firstrun.Quick); err != nil {
		t.Fatalf("Start(winA) error = %v", err)
	}
	if _, _, err := st.Mark(ctx, cfg, winA, MarkView, "step-a"); err != nil {
		t.Fatalf("MarkView error = %v", err)
	}

	stopWatchA := st.Watching(cfg.Profile(), winA.Window)
	_, progress, resumed, err := st.Start(ctx, cfg, winB, true, false, "")
	if err != nil {
		t.Fatalf("Start(winB freshLaunch with active watcher) error = %v", err)
	}
	if !resumed || progress.At != "step-a" {
		t.Fatalf("Start with active watcher = (resumed=%v, at=%q), want resumed=true at=step-a", resumed, progress.At)
	}

	stopWatchA()
	_, progress, resumed, err = st.Start(ctx, cfg, winB, true, false, "")
	if err != nil {
		t.Fatalf("Start(winB freshLaunch after watcher left) error = %v", err)
	}
	if resumed || progress.At != "" {
		t.Fatalf("Start after watcher left = (resumed=%v, at=%q), want resumed=false at empty", resumed, progress.At)
	}

	if _, _, err := st.Mark(ctx, cfg, winB, MarkFinish, ""); err != nil {
		t.Fatalf("MarkFinish error = %v", err)
	}
	_, progress, _, err = st.Start(ctx, cfg, winB, false, false, "")
	if err != nil {
		t.Fatalf("Start after finish without way error = %v", err)
	}
	if progress.Finished.IsZero() {
		t.Fatal("Start without way reopened finished setup")
	}

	_, progress, _, err = st.Start(ctx, cfg, winB, false, false, firstrun.Full)
	if err != nil {
		t.Fatalf("Start after finish with new way error = %v", err)
	}
	if progress.Way != firstrun.Full || !progress.Finished.IsZero() {
		t.Fatalf("Start with new way = (way=%q, finished=%v), want way=full and reopened", progress.Way, progress.Finished)
	}
}

func TestResetAndBlankoutScrubPathsForRemoteAndPropagateContext(t *testing.T) {
	cfg, st, _ := testSetupEnv(t)
	if err := cfg.Set("test.note", "custom"); err != nil {
		t.Fatal(err)
	}
	type ctxKey struct{}
	var appliedValue any
	var applied bool
	st.Register(testBlanker{
		blanks: []Blank{
			{Key: "test.feature", To: false, Title: "Test feature", Said: "off"},
			{
				ID:    "skills.bundled",
				Title: "Bundled skills",
				Said:  "off except essential skills",
				Apply: func(ctx context.Context, _ *config.Config) error {
					appliedValue = ctx.Value(ctxKey{})
					applied = true
					return nil
				},
				Holds: func(*config.Config) bool { return applied },
			},
		},
	})

	ctx := context.WithValue(context.Background(), ctxKey{}, "carried")
	said, backupPath, err := st.Blankout(ctx, cfg, Caller{Here: false})
	if err != nil {
		t.Fatalf("remote Blankout error = %v", err)
	}
	if appliedValue != "carried" {
		t.Fatalf("Blank.Apply context value = %v, want carried", appliedValue)
	}
	if backupPath != "" {
		t.Fatalf("remote Blankout backupPath = %q, want empty", backupPath)
	}
	if strings.Contains(said, cfg.ProfileDir("default")) || !strings.Contains(said, "backed up on the server") {
		t.Fatalf("remote Blankout said = %q, want scrubbed backup message", said)
	}

	said, backupPath, err = st.Reset(ctx, cfg, Caller{Here: false})
	if err != nil {
		t.Fatalf("remote Reset error = %v", err)
	}
	if backupPath != "" || strings.Contains(said, cfg.ProfileDir("default")) {
		t.Fatalf("remote Reset leaked path: said=%q backupPath=%q", said, backupPath)
	}

	if err := cfg.Set("test.note", "custom-again"); err != nil {
		t.Fatal(err)
	}
	said, backupPath, err = st.Reset(ctx, cfg, Caller{Here: true})
	if err != nil {
		t.Fatalf("local Reset error = %v", err)
	}
	if backupPath == "" || !strings.Contains(said, backupPath) {
		t.Fatalf("local Reset = (said=%q, backupPath=%q), want backup path included", said, backupPath)
	}
}

func TestProveReturnsWriteErrorsWhenSaidIsNonEmpty(t *testing.T) {
	cfg, st, _ := testSetupEnv(t)
	st.Register(Steps{{
		Step: firstrun.Step{ID: "check", Title: "Check", Order: 10},
		Prove: func(context.Context, *config.Config, Caller) (Proof, error) {
			return Proof{Worked: true, Said: "Probe replied."}, nil
		},
	}})
	// Replace setup.json with a directory so persisting progress fails.
	setupPath := path(cfg)
	if err := os.MkdirAll(setupPath, 0o700); err != nil {
		t.Fatal(err)
	}
	proof, err := st.Prove(context.Background(), cfg, Caller{Here: true}, "check")
	if err == nil {
		t.Fatal("Prove returned nil error when saving setup.json failed")
	}
	if proof.Said != "Probe replied." {
		t.Fatalf("Prove proof.Said = %q, want Probe replied.", proof.Said)
	}
}

func TestDesktopAndNotifyDesktopWakeListeners(t *testing.T) {
	_, st, _ := testSetupEnv(t)
	notified := make(chan Change, 4)
	stop := st.Listen(func(c Change) {
		select {
		case notified <- c:
		default:
		}
	})
	defer stop()

	st.NotifyDesktop("aaaaaaaaaaaaaaaa")
	got := <-notified
	if got.Window != "aaaaaaaaaaaaaaaa" || got.Profile != "" {
		t.Fatalf("NotifyDesktop emitted %+v, want Window=aaaaaaaaaaaaaaaa", got)
	}
}

// waiting returns how many goroutines wait in a shared setup inspection.
func waiting() int {
	buf := make([]byte, 1<<22)
	return strings.Count(string(buf[:runtime.Stack(buf, true)]), "internal/setup.(*flight[...]).do(")
}

// TestStateNeverKeepsAnInspectionAWriteOvertook verifies that a State call joining an inspection that began before a write does not
// keep what that inspection found as the current answer.
func TestStateNeverKeepsAnInspectionAWriteOvertook(t *testing.T) {
	cfg, st, _ := testSetupEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st.Follow(ctx)
	entered, release := make(chan struct{}), make(chan struct{})
	var looks atomic.Int32
	st.Register(Steps{{
		Step: firstrun.Step{ID: "model", Title: "Model", Order: 10, Needed: true},
		Look: func(context.Context, *config.Config, Caller) firstrun.Found {
			if looks.Add(1) == 1 {
				close(entered)
				<-release
				return firstrun.Found{Said: "No model is set."}
			}
			return firstrun.Found{Done: true, Said: "A model is set."}
		},
	}})
	remote := Caller{}
	// A plan request starts an inspection, and the model is set while it runs.
	planned := make(chan struct{})
	go func() {
		defer close(planned)
		st.Look(ctx, cfg, remote)
	}()
	<-entered
	st.changed(Change{Profile: cfg.Profile()})
	// A watcher woken by the change asks for the state and joins the inspection still running.
	answered := make(chan State, 1)
	go func() { answered <- st.State(ctx, cfg, remote) }()
	deadline := time.Now().Add(5 * time.Second)
	for waiting() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("State did not join the running inspection")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	<-planned
	if first := <-answered; !first.Ready {
		t.Fatalf("State answered from the inspection the write overtook: %+v", first)
	}
	if kept := st.State(ctx, cfg, remote); !kept.Ready || kept.Due {
		t.Fatalf("State kept the answer from the inspection the write overtook: %+v", kept)
	}
}

// TestProofsHoldForTheConfigurationTheyPassedFor verifies that a passed check counts until the step's configuration changes, whether
// Look reports the change or only the step's Basis does.
func TestProofsHoldForTheConfigurationTheyPassedFor(t *testing.T) {
	cfg, st, _ := testSetupEnv(t)
	var model, key atomic.Value
	model.Store("model-a")
	key.Store("first key")
	st.Register(Steps{{
		Step: firstrun.Step{ID: "model", Title: "Model", Order: 20, Needed: true},
		Look: func(context.Context, *config.Config, Caller) firstrun.Found {
			return firstrun.Found{Done: true, Said: "New sessions use " + model.Load().(string) + "."}
		},
		Prove: func(context.Context, *config.Config, Caller) (Proof, error) {
			return Proof{Worked: true, Said: "The model replied."}, nil
		},
		Basis: func(context.Context, *config.Config, Caller) string {
			return model.Load().(string) + "|" + key.Load().(string)
		},
	}})
	ctx, here := context.Background(), Caller{Here: true}
	proved := func() bool {
		row, _ := st.Plan(ctx, cfg, here).Row("model")
		return row.Proved
	}
	if _, err := st.Prove(ctx, cfg, here, "model"); err != nil {
		t.Fatal(err)
	}
	if !proved() {
		t.Fatal("the model is not verified after its check passed")
	}
	model.Store("model-b")
	if proved() {
		t.Fatal("the model stays verified after another model was chosen")
	}
	model.Store("model-a")
	key.Store("second key")
	if proved() {
		t.Fatal("the model stays verified after its key changed")
	}
	key.Store("first key")
	if !proved() {
		t.Fatal("the model configured as it was checked is not verified")
	}
}

// TestAttending verifies what setup needs from the person: nothing once the plan finished or no required step waits, one required
// step alone while setup is not due, and the run while it is due and unfinished or several required steps wait. A required step skipped
// in a run that finished needs the person no more.
func TestAttending(t *testing.T) {
	done := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	need := func(ids ...string) []firstrun.Step {
		out := make([]firstrun.Step, len(ids))
		for i, id := range ids {
			out[i] = firstrun.Step{ID: id, Needed: true}
		}
		return out
	}
	for _, tc := range []struct {
		name      string
		plan      firstrun.Plan
		progress  firstrun.Progress
		due       bool
		attention Attention
		step      string
	}{
		{"finished run with skipped required step needs nothing", firstrun.Plan{Needs: need("model")},
			firstrun.Progress{Finished: done, Skipped: []string{"model"}}, false, AttendNothing, ""},
		{"finished run with unskipped required step needs that step", firstrun.Plan{Needs: need("model")},
			firstrun.Progress{Finished: done}, false, AttendStep, "model"},
		{"finished run with one skipped and one unskipped need needs the unskipped step", firstrun.Plan{Needs: need("model", "tools")},
			firstrun.Progress{Finished: done, Skipped: []string{"model"}}, false, AttendStep, "tools"},
		{"finished run with two unskipped needs needs the run", firstrun.Plan{Needs: need("model", "tools")},
			firstrun.Progress{Finished: done}, false, AttendRun, ""},
		{"unfinished due run needs the run", firstrun.Plan{Needs: need("model")}, firstrun.Progress{}, true, AttendRun, ""},
		{"unfinished run that is not due with one unskipped need needs that step", firstrun.Plan{Needs: need("model")},
			firstrun.Progress{}, false, AttendStep, "model"},
		{"unfinished run that is not due with one skipped need still needs that step", firstrun.Plan{Needs: need("model")},
			firstrun.Progress{Skipped: []string{"model"}}, false, AttendStep, "model"},
		{"unfinished run that is not due with no needs needs nothing", firstrun.Plan{}, firstrun.Progress{}, false, AttendNothing, ""},
		{"a finished plan needs nothing even when due with needs", firstrun.Plan{Finished: true, Needs: need("model", "tools")},
			firstrun.Progress{}, true, AttendNothing, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attention, step := Attending(tc.plan, tc.progress, tc.due)
			if attention != tc.attention || step != tc.step {
				t.Fatalf("Attending() = (%d, %q), want (%d, %q)", attention, step, tc.attention, tc.step)
			}
		})
	}
}

// TestStateSaysWhatSetupNeeds verifies that State carries what Attending works out: the one required step a finished run lost, and the
// run while it is open.
func TestStateSaysWhatSetupNeeds(t *testing.T) {
	cfg, st, _ := testSetupEnv(t)
	var set atomic.Bool
	st.Register(Steps{{
		Step: firstrun.Step{ID: "model", Title: "Model", Order: 20, Needed: true, Setting: "test.note"},
		Look: func(context.Context, *config.Config, Caller) firstrun.Found {
			if set.Load() {
				return firstrun.Found{Done: true, Said: "A model is set."}
			}
			return firstrun.Found{Said: "No model is set."}
		},
	}})
	ctx, remote := context.Background(), Caller{}
	if _, _, _, err := st.Start(ctx, cfg, remote, false, false, ""); err != nil {
		t.Fatal(err)
	}
	if state := st.State(ctx, cfg, remote); !state.Due || state.Attention != AttendRun || state.Alone != "" {
		t.Fatalf("State during an open run = %+v, want it due and needing the run", state)
	}
	set.Store(true)
	if _, _, err := st.Mark(ctx, cfg, remote, MarkFinish, ""); err != nil {
		t.Fatal(err)
	}
	if state := st.State(ctx, cfg, remote); state.Due || state.Attention != AttendNothing {
		t.Fatalf("State of a finished run with the model set = %+v, want nothing needed", state)
	}
	set.Store(false)
	st.changed(Change{Profile: cfg.Profile()})
	if state := st.State(ctx, cfg, remote); state.Attention != AttendStep || state.Alone != "model" {
		t.Fatalf("State of a finished run that lost its model = %+v, want the model step alone", state)
	}
}

// TestTakingTheLastStepFinishesTheRun verifies that the action that takes the last waiting step finishes the run and tells the
// listeners it ended, and that an action leaving a step waiting does not.
func TestTakingTheLastStepFinishesTheRun(t *testing.T) {
	cfg, st, _ := testSetupEnv(t)
	st.Register(Steps{
		{Step: firstrun.Step{ID: "voice", Title: "Voice", Order: 10, Ways: []string{firstrun.Quick}},
			Look: func(context.Context, *config.Config, Caller) firstrun.Found {
				return firstrun.Found{Said: "Voice is off."}
			}},
		{Step: firstrun.Step{ID: "web", Title: "Web", Order: 20, Ways: []string{firstrun.Quick}},
			Look: func(context.Context, *config.Config, Caller) firstrun.Found {
				return firstrun.Found{Said: "Search is off."}
			}},
	})
	ended := make(chan string, 4)
	stop := st.Listen(func(c Change) {
		if c.Ended != "" {
			ended <- c.Ended
		}
	})
	defer stop()
	ctx, here := context.Background(), Caller{Here: true}
	if _, _, _, err := st.Start(ctx, cfg, here, false, false, firstrun.Quick); err != nil {
		t.Fatal(err)
	}
	if _, progress, err := st.Mark(ctx, cfg, here, MarkSkip, "voice"); err != nil || !progress.Finished.IsZero() {
		t.Fatalf("Mark(skip voice) = %+v, %v, want the run still open while web waits", progress, err)
	}
	_, progress, err := st.Mark(ctx, cfg, here, MarkGone, "web")
	if err != nil || progress.Finished.IsZero() {
		t.Fatalf("Mark(reviewed web) = %+v, %v, want the run finished once nothing waits", progress, err)
	}
	select {
	case got := <-ended:
		if got != EndFinished {
			t.Fatalf("the listeners were told the run ended as %q, want %q", got, EndFinished)
		}
	default:
		t.Fatal("the listeners were not told the run ended")
	}
}

// TestAStepAlreadySetUpCannotBeSkipped verifies that skipping a configured or reviewed step is refused with a sentence, and leaves the
// progress as it was.
func TestAStepAlreadySetUpCannotBeSkipped(t *testing.T) {
	cfg, st, _ := testSetupEnv(t)
	st.Register(Steps{
		{Step: firstrun.Step{ID: "language", Title: "Language", Order: 10, First: true},
			Look: func(context.Context, *config.Config, Caller) firstrun.Found {
				return firstrun.Found{Done: true, Said: "English."}
			}},
		{Step: firstrun.Step{ID: "web", Title: "Web", Order: 20, Ways: []string{firstrun.Quick}},
			Look: func(context.Context, *config.Config, Caller) firstrun.Found {
				return firstrun.Found{Said: "Search is off."}
			}},
	})
	ctx, here := context.Background(), Caller{Here: true}
	_, _, err := st.Mark(ctx, cfg, here, MarkSkip, "language")
	if err == nil || !strings.Contains(err.Error(), "Language is already set up") {
		t.Fatalf("Mark(skip language) = %v, want the refusal", err)
	}
	if progress, err := st.Progress(cfg); err != nil || len(progress.Skipped) != 0 {
		t.Fatalf("progress after the refused skip = %+v, %v, want nothing skipped", progress, err)
	}
	_, _, err = st.Mark(ctx, cfg, here, MarkSkip, "nothing")
	if err == nil || !strings.Contains(err.Error(), "The steps are") || !strings.Contains(err.Error(), "language") {
		t.Fatalf("Mark(skip nothing) = %v, want the refusal listing the steps", err)
	}
}

// TestWayStepNamesTheStepAModeStartsWith verifies the blank-slate step for the blank mode, the last import step that applies for the
// import mode, and nothing for the other modes.
func TestWayStepNamesTheStepAModeStartsWith(t *testing.T) {
	cfg, st, _ := testSetupEnv(t)
	st.Register(testBlanker{
		steps: []Step{
			{Step: firstrun.Step{ID: "import-other", Title: "Other agent", Order: 30, Ways: []string{firstrun.Import}},
				Look: func(context.Context, *config.Config, Caller) firstrun.Found {
					return firstrun.Found{Said: "Found its folder."}
				}},
			{Step: firstrun.Step{ID: "import-gone", Title: "Missing agent", Order: 40, Ways: []string{firstrun.Import}},
				Look: func(context.Context, *config.Config, Caller) firstrun.Found { return firstrun.Found{Absent: true} }},
		},
		blanks: []Blank{{Key: "test.feature", To: false, Title: "Test feature", Said: "off"}},
	})
	plan := st.Plan(context.Background(), cfg, Caller{Here: true})
	for way, want := range map[string]string{firstrun.Blank: Blanked, firstrun.Import: "import-other", firstrun.Quick: "",
		firstrun.Full: ""} {
		if got := WayStep(plan, way); got != want {
			t.Errorf("WayStep(%s) = %q, want %q", way, got, want)
		}
	}
}
