package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
	setupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
)

type testRegistrant struct {
	steps  []setup.Step
	blanks []setup.Blank
}

func (r testRegistrant) Steps(*config.Config) []setup.Step { return r.steps }

func (r testRegistrant) Blank(*config.Config) []setup.Blank { return r.blanks }

func testSetupService(t *testing.T) (*service, *server.Server, *config.Config, *setup.Setup) {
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
	st := setup.New(cfg)
	srv := server.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	svc := &service{host: srv, config: cfg, setup: st}
	srv.Register(svc)
	return svc, srv, cfg, st
}

func TestSetupServiceGuards(t *testing.T) {
	svc, _, _, _ := testSetupService(t)
	guards := svc.Guards()
	if guards[setupv1connect.SetupServiceResetProcedure] != server.CanLower {
		t.Fatalf("Reset guard = %q, want %q", guards[setupv1connect.SetupServiceResetProcedure], server.CanLower)
	}
	if guards[setupv1connect.SetupServiceApplyBlankProcedure] != server.CanLower {
		t.Fatalf("ApplyBlank guard = %q, want %q", guards[setupv1connect.SetupServiceApplyBlankProcedure], server.CanLower)
	}
}

func TestSetupServicePlanMarkProveBlankResetAndSkip(t *testing.T) {
	svc, srv, cfg, st := testSetupService(t)
	if err := cfg.Set("test.note", "custom"); err != nil {
		t.Fatal(err)
	}
	var blankApplied bool
	st.Register(testRegistrant{
		steps: []setup.Step{
			{
				Step: firstrun.Step{ID: "model", Title: "Model", Order: 20, Needed: true, Proves: true},
				Look: func(context.Context, *config.Config, setup.Caller) firstrun.Found {
					return firstrun.Found{Said: "No model set."}
				},
				Prove: func(context.Context, *config.Config, setup.Caller) (setup.Proof, error) {
					return setup.Proof{Worked: true, Said: "Model replied."}, nil
				},
			},
			{
				Step: firstrun.Step{ID: "background", Title: "Background", Order: 85, Scope: firstrun.ScopeHost, Ways: []string{firstrun.Quick}, Proves: true},
				Look: func(context.Context, *config.Config, setup.Caller) firstrun.Found {
					return firstrun.Found{Said: "Host service status."}
				},
				Prove: func(context.Context, *config.Config, setup.Caller) (setup.Proof, error) {
					return setup.Proof{Worked: true, Said: "Service running."}, nil
				},
			},
		},
		blanks: []setup.Blank{
			{Key: "test.feature", To: false, Title: "Test feature", Said: "off"},
			{
				ID:    "skills.bundled",
				Title: "Bundled skills",
				Said:  "off except essential skills",
				Apply: func(context.Context, *config.Config) error {
					blankApplied = true
					return nil
				},
				Holds: func(*config.Config) bool { return blankApplied },
			},
		},
	})

	ctx := context.Background()
	// Remote calls use a context without Own or a host ticket so server.Here(ctx) is false.
	remotePlan, err := svc.Plan(ctx, &setupv1.PlanRequest{})
	if err != nil {
		t.Fatalf("remote Plan error = %v", err)
	}
	if remotePlan.GetHere() {
		t.Fatal("remote Plan reported Here=true")
	}
	if remotePlan.GetWay() != firstrun.Quick || remotePlan.GetCurrent() != "model" || !remotePlan.GetDue() || remotePlan.GetReady() {
		t.Fatalf("remote Plan summary = way:%q current:%q due:%v ready:%v", remotePlan.GetWay(), remotePlan.GetCurrent(),
			remotePlan.GetDue(), remotePlan.GetReady())
	}
	if remotePlan.GetRevision() == "" {
		t.Fatal("remote Plan returned empty revision")
	}
	if len(remotePlan.GetNeeds()) != 1 || remotePlan.GetNeeds()[0] != "model" {
		t.Fatalf("remote Plan needs = %v, want [model]", remotePlan.GetNeeds())
	}
	for _, step := range remotePlan.GetSteps() {
		if step.GetScope() == setupv1.StepScope_STEP_SCOPE_HOST {
			t.Fatalf("remote Plan leaked host-only step %q", step.GetId())
		}
		if step.GetId() == "model" && step.GetState() != setupv1.StepState_STEP_STATE_DUE {
			t.Fatalf("model step state = %v, want STEP_STATE_DUE", step.GetState())
		}
	}

	if _, err := svc.Mark(ctx, &setupv1.MarkRequest{Action: setupv1.MarkAction_MARK_ACTION_UNSPECIFIED}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Mark(unspecified) code = %v, want InvalidArgument", connect.CodeOf(err))
	}
	if _, err := svc.Mark(ctx, &setupv1.MarkRequest{Action: setupv1.MarkAction_MARK_ACTION_SKIP, About: "background"}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("remote Mark(host step) code = %v, want PermissionDenied", connect.CodeOf(err))
	}
	if _, err := svc.Prove(ctx, &setupv1.ProveRequest{Step: "background"}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("remote Prove(host step) code = %v, want PermissionDenied", connect.CodeOf(err))
	}

	preview, err := svc.PreviewBlank(ctx, &setupv1.PreviewBlankRequest{})
	if err != nil {
		t.Fatalf("PreviewBlank error = %v", err)
	}
	if preview.GetHere() || preview.GetBackupPath() != "" {
		t.Fatalf("remote PreviewBlank = here:%v backup:%q, want false and empty", preview.GetHere(), preview.GetBackupPath())
	}
	ids := map[string]bool{}
	for _, b := range preview.GetBlanks() {
		ids[b.GetId()] = true
	}
	if !ids["skills.bundled"] || !ids["test.feature"] {
		t.Fatalf("PreviewBlank ids = %v, want skills.bundled and test.feature", ids)
	}

	applied, err := svc.ApplyBlank(ctx, &setupv1.ApplyBlankRequest{})
	if err != nil {
		t.Fatalf("remote ApplyBlank error = %v", err)
	}
	if applied.GetBackupPath() != "" || strings.Contains(applied.GetSaid(), cfg.ProfileDir("default")) {
		t.Fatalf("remote ApplyBlank leaked path: backup=%q said=%q", applied.GetBackupPath(), applied.GetSaid())
	}

	// Local in-process client sees host steps, here=true, and local backup paths.
	win := client.NewIdentity("default")
	localClient := setupv1connect.NewSetupServiceClient(client.InProcess(srv.Services, win))
	localPlan, err := localClient.Plan(ctx, &setupv1.PlanRequest{})
	if err != nil {
		t.Fatalf("local Plan error = %v", err)
	}
	if !localPlan.GetHere() {
		t.Fatal("local Plan reported Here=false")
	}
	sawHost := false
	for _, step := range localPlan.GetSteps() {
		if step.GetId() == "background" && step.GetScope() == setupv1.StepScope_STEP_SCOPE_HOST {
			sawHost = true
		}
	}
	if !sawHost {
		t.Fatal("local Plan omitted host-scoped background step")
	}

	proved, err := localClient.Prove(ctx, &setupv1.ProveRequest{Step: "background"})
	if err != nil || !proved.GetWorked() {
		t.Fatalf("local Prove(background) = (%+v, %v), want worked", proved, err)
	}
	localPlan, err = localClient.Plan(ctx, &setupv1.PlanRequest{})
	if err != nil {
		t.Fatalf("local Plan after Prove error = %v", err)
	}
	for _, step := range localPlan.GetSteps() {
		if step.GetId() == "background" && !step.GetProved() {
			t.Fatal("background step Proved = false after successful Prove")
		}
	}

	skipped, err := localClient.Skip(ctx, &setupv1.SkipRequest{})
	if err != nil {
		t.Fatalf("local Skip error = %v", err)
	}
	if !skipped.GetSkipped() || skipped.GetPlan() == nil || !skipped.GetPlan().GetHere() {
		t.Fatalf("local Skip = %+v, want Skipped=true with populated Plan", skipped)
	}

	if err := cfg.Set("test.note", "before-reset"); err != nil {
		t.Fatal(err)
	}
	resetResp, err := localClient.Reset(ctx, &setupv1.ResetRequest{})
	if err != nil {
		t.Fatalf("local Reset error = %v", err)
	}
	if resetResp.GetBackupPath() == "" || !strings.Contains(resetResp.GetSaid(), resetResp.GetBackupPath()) {
		t.Fatalf("local Reset = backup:%q said:%q, want backup path", resetResp.GetBackupPath(), resetResp.GetSaid())
	}
	if _, err := os.Stat(resetResp.GetBackupPath()); err != nil {
		t.Fatalf("local Reset backup file missing: %v", err)
	}
}

// TestTheAnswersCarryWhatAClientCannotWorkOut verifies that State says what setup needs from the person, and that a plan names the
// step the chosen mode starts with, the step after the one a client stands on, and every mode with its words.
func TestTheAnswersCarryWhatAClientCannotWorkOut(t *testing.T) {
	svc, _, _, st := testSetupService(t)
	st.Register(testRegistrant{
		steps: []setup.Step{
			{Step: firstrun.Step{ID: "model", Title: "Model", Order: 20, Needed: true, Setting: "test.note"},
				Look: func(context.Context, *config.Config, setup.Caller) firstrun.Found {
					return firstrun.Found{Said: "No model set."}
				}},
			{Step: firstrun.Step{ID: "web", Title: "Web", Order: 30, Ways: []string{firstrun.Quick}},
				Look: func(context.Context, *config.Config, setup.Caller) firstrun.Found {
					return firstrun.Found{Said: "Search is off."}
				}},
		},
		blanks: []setup.Blank{{Key: "test.feature", To: false, Title: "Test feature", Said: "off"}},
	})
	ctx := context.Background()
	if _, err := svc.Mark(ctx, &setupv1.MarkRequest{Action: setupv1.MarkAction_MARK_ACTION_FINISH}); err != nil {
		t.Fatal(err)
	}
	state, err := svc.State(ctx, &setupv1.StateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if state.GetAttention() != setupv1.Attention_ATTENTION_STEP || state.GetAttentionStep() != "model" || state.GetDue() {
		t.Fatalf("State of a finished run missing its model = %v, want the model step alone and setup not due", state)
	}
	plan, err := svc.Plan(ctx, &setupv1.PlanRequest{After: "model"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.GetNext() != "web" || plan.GetWayStep() != "" || len(plan.GetWays()) != len(firstrun.Ways) {
		t.Fatalf("Plan after model = next %q, way step %q, %d modes, want web, none and every mode", plan.GetNext(), plan.GetWayStep(),
			len(plan.GetWays()))
	}
	for i, way := range plan.GetWays() {
		if way.GetId() != firstrun.Ways[i] || way.GetTitle() == "" || way.GetAbout() == "" {
			t.Errorf("mode %d = %v, want %s with its words", i, way, firstrun.Ways[i])
		}
	}
	chosen, err := svc.Mark(ctx, &setupv1.MarkRequest{Action: setupv1.MarkAction_MARK_ACTION_WAY, About: firstrun.Blank})
	if err != nil {
		t.Fatal(err)
	}
	if chosen.GetWayStep() != setup.Blanked {
		t.Fatalf("Mark(way blank) way step = %q, want %q", chosen.GetWayStep(), setup.Blanked)
	}
	if _, err := svc.Mark(ctx, &setupv1.MarkRequest{Action: setupv1.MarkAction_MARK_ACTION_UNSPECIFIED}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Fatalf("Mark with no action = %v, want InvalidArgument", err)
	}
}

func TestSetupServiceWatchEmitsRevisionAndProtectsActiveWatcher(t *testing.T) {
	_, srv, cfg, st := testSetupService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st.Follow(ctx)
	st.Register(testRegistrant{
		steps: []setup.Step{
			{
				Step: firstrun.Step{ID: "step-one", Title: "Step one", Order: 10, Ways: []string{firstrun.Quick}, Proves: true},
				Look: func(context.Context, *config.Config, setup.Caller) firstrun.Found {
					return firstrun.Found{Done: true, Said: "Configured."}
				},
				Prove: func(context.Context, *config.Config, setup.Caller) (setup.Proof, error) {
					return setup.Proof{Worked: true, Said: "Verified."}, nil
				},
			},
			{
				Step: firstrun.Step{ID: "step-two", Title: "Step two", Order: 20, Ways: []string{firstrun.Quick}},
				Look: func(_ context.Context, cfg *config.Config, _ setup.Caller) firstrun.Found {
					note := cfg.GetString("test.note")
					if note != "" {
						return firstrun.Found{Said: "Note: " + note + "."}
					}
					return firstrun.Found{Said: "Waiting."}
				},
			},
		},
	})

	winA := client.NewIdentity("default")
	clientA := setupv1connect.NewSetupServiceClient(client.InProcess(srv.Services, winA))
	winB := client.NewIdentity("default")
	clientB := setupv1connect.NewSetupServiceClient(client.InProcess(srv.Services, winB))

	stream, err := clientA.Watch(ctx, &setupv1.WatchRequest{})
	if err != nil {
		t.Fatalf("Watch error = %v", err)
	}
	defer stream.Close()

	first, err := stream.Receive()
	if err != nil {
		t.Fatalf("Watch initial Receive error = %v", err)
	}
	if !first.GetHere() || first.GetDesktopLocal() || first.GetRevision() == "" {
		t.Fatalf("Watch initial state = here:%v desktop_local:%v rev:%q", first.GetHere(), first.GetDesktopLocal(), first.GetRevision())
	}

	if _, err := clientA.Start(ctx, &setupv1.StartRequest{Way: firstrun.Quick}); err != nil {
		t.Fatalf("Start(winA) error = %v", err)
	}
	second, err := stream.Receive()
	if err != nil {
		t.Fatalf("Watch second Receive error = %v", err)
	}
	if second.GetRevision() == first.GetRevision() {
		t.Fatalf("Watch revision did not change after Start: %q", second.GetRevision())
	}

	// Prove updates progress.Proved without changing Current, Due, Ready, or Way, so Watch emits because Revision changes.
	if _, err := clientA.Prove(ctx, &setupv1.ProveRequest{Step: "step-one"}); err != nil {
		t.Fatalf("Prove(step-one) error = %v", err)
	}
	third, err := stream.Receive()
	if err != nil {
		t.Fatalf("Watch third Receive error = %v", err)
	}
	if third.GetCurrent() != second.GetCurrent() || third.GetDue() != second.GetDue() || third.GetWay() != second.GetWay() {
		t.Fatalf("Prove unexpectedly moved summary fields: before=%+v after=%+v", second, third)
	}
	if third.GetRevision() == second.GetRevision() {
		t.Fatalf("Watch revision did not change after Prove: %q", third.GetRevision())
	}

	// Config changes wake Watch in in-process mode because Follow(ctx) subscribes to cfg.Follow.
	if err := cfg.Set("test.note", "live-update"); err != nil {
		t.Fatalf("cfg.Set error = %v", err)
	}
	fourth, err := stream.Receive()
	if err != nil {
		t.Fatalf("Watch fourth Receive error = %v", err)
	}
	if fourth.GetRevision() == third.GetRevision() {
		t.Fatalf("Watch revision did not change after config update: %q", fourth.GetRevision())
	}

	// Window B calling fresh_launch while Window A holds an active Watch resumes instead of clobbering.
	startedB, err := clientB.Start(ctx, &setupv1.StartRequest{FreshLaunch: true})
	if err != nil {
		t.Fatalf("Start(winB fresh_launch) error = %v", err)
	}
	if !startedB.GetResumed() {
		t.Fatal("Start(winB fresh_launch) replaced active run instead of resuming")
	}
}
