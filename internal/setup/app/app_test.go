package app

import (
	"context"
	"reflect"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	setupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/setup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// answering is a SetupService that answers every action with plan.
type answering struct {
	setupv1connect.SetupServiceClient
	plan *setupv1.PlanResponse
}

func (a answering) Plan(context.Context, *setupv1.PlanRequest) (*setupv1.PlanResponse, error) {
	return a.plan, nil
}

func (a answering) Mark(context.Context, *setupv1.MarkRequest) (*setupv1.PlanResponse, error) {
	return a.plan, nil
}

func (a answering) Reset(context.Context, *setupv1.ResetRequest) (*setupv1.PlanResponse, error) {
	return a.plan, nil
}

func (a answering) Prove(context.Context, *setupv1.ProveRequest) (*setupv1.ProveResponse, error) {
	return &setupv1.ProveResponse{Worked: true, Said: "Model replied."}, nil
}

// applied runs an asynchronous command's work and then what it applies on the UI loop, as the app does.
func applied(t *testing.T, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("no command to run")
	}
	msg := reflect.ValueOf(cmd())
	if msg.Kind() != reflect.Func {
		t.Fatalf("command produced %T, want an update for the UI loop", cmd())
	}
	msg.Call(nil)
}

// TestRepliesAfterTheScreenClosed verifies that a reply arriving after the user closed the setup screen updates the plan without
// reaching for the closed screen.
func TestRepliesAfterTheScreenClosed(t *testing.T) {
	// done has every step set up and nothing current, and waiting has the model step current.
	done := &setupv1.PlanResponse{Way: firstrun.Quick, Revision: "done", Steps: []*setupv1.Step{{Id: "model", Title: "Model", Needed: true,
		Proves: true, State: setupv1.StepState_STEP_STATE_DONE, Found: &setupv1.Found{Done: true}}}, Progress: &setupv1.Progress{}}
	waiting := &setupv1.PlanResponse{Way: firstrun.Quick, Revision: "waiting", Current: "model", Due: true, Needs: []string{"model"},
		Steps: []*setupv1.Step{{Id: "model", Title: "Model", Needed: true, Proves: true, State: setupv1.StepState_STEP_STATE_DUE,
			Found: &setupv1.Found{}}}, Progress: &setupv1.Progress{}}
	kit := &tui.Kit{Env: &cards.Env{Theme: theme.Plain(), Keys: keys.Default(), Ctx: t.Context()}}
	for name, c := range map[string]struct {
		plan  *setupv1.PlanResponse
		start func(f *firstRun) tea.Cmd
	}{
		"reset": {waiting, func(f *firstRun) tea.Cmd { return f.reset() }},
		"test":  {waiting, func(f *firstRun) tea.Cmd { return f.try(firstrun.Step{ID: "model", Title: "Model", Proves: true}) }},
		// Every step is done, so the reply finishes the run and puts the cursor back on the current step.
		"skip": {done, func(f *firstRun) tea.Cmd { return f.mark(setupv1.MarkAction_MARK_ACTION_SKIP, "model", f.current) }},
		"read": {waiting, func(f *firstRun) tea.Cmd { return f.read(f.current) }},
	} {
		t.Run(name, func(t *testing.T) {
			f := &firstRun{service: answering{plan: c.plan}, kit: kit, proofs: map[string]proof{}}
			f.list = cards.NewList(kit.Env, cards.ListSpec{Title: "Set up icebath", Key: Screen, Rows: f.rows})
			f.hub = cards.NewHub(kit.Env, Screen, f.list, func() (int, int) { return 80, 24 })
			f.applyPlan(c.plan)
			cmd := c.start(f)
			// The user closes the setup screen while the request runs.
			f.hub, f.list, f.away = nil, nil, ""
			applied(t, cmd)
			if !f.loaded || f.revision != c.plan.GetRevision() || len(f.plan.Rows) != 1 {
				t.Fatalf("plan after the reply = %+v, want the plan the server sent", f.plan)
			}
		})
	}
}

func TestOpening(t *testing.T) {
	done := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	need := func(ids ...string) []firstrun.Step {
		out := make([]firstrun.Step, len(ids))
		for i, id := range ids {
			out[i] = firstrun.Step{ID: id, Needed: true}
		}
		return out
	}

	cases := []struct {
		name     string
		plan     firstrun.Plan
		progress firstrun.Progress
		due      bool
		wantStep string
		wantList bool
	}{
		{
			name:     "finished run with skipped required step opens nothing",
			plan:     firstrun.Plan{Needs: need("model")},
			progress: firstrun.Progress{Finished: done, Skipped: []string{"model"}},
			wantStep: "",
			wantList: false,
		},
		{
			name:     "finished run with unskipped required step opens that step",
			plan:     firstrun.Plan{Needs: need("model")},
			progress: firstrun.Progress{Finished: done},
			wantStep: "model",
			wantList: false,
		},
		{
			name:     "finished run with one skipped and one unskipped need opens unskipped step",
			plan:     firstrun.Plan{Needs: need("model", "tools")},
			progress: firstrun.Progress{Finished: done, Skipped: []string{"model"}},
			wantStep: "tools",
			wantList: false,
		},
		{
			name:     "finished run with two unskipped needs opens list",
			plan:     firstrun.Plan{Needs: need("model", "tools")},
			progress: firstrun.Progress{Finished: done},
			wantStep: "",
			wantList: true,
		},
		{
			name:     "unfinished due run opens list",
			plan:     firstrun.Plan{Needs: need("model")},
			progress: firstrun.Progress{},
			due:      true,
			wantStep: "",
			wantList: true,
		},
		{
			name:     "unfinished non-due run with one unskipped need opens that step",
			plan:     firstrun.Plan{Needs: need("model")},
			progress: firstrun.Progress{},
			wantStep: "model",
			wantList: false,
		},
		{
			name:     "unfinished non-due run with one skipped need still opens that step",
			plan:     firstrun.Plan{Needs: need("model")},
			progress: firstrun.Progress{Skipped: []string{"model"}},
			wantStep: "model",
			wantList: false,
		},
		{
			name:     "unfinished non-due run with no needs opens nothing",
			plan:     firstrun.Plan{},
			progress: firstrun.Progress{},
			wantStep: "",
			wantList: false,
		},
		{
			name:     "plan already finished opens nothing even when due with needs",
			plan:     firstrun.Plan{Finished: true, Needs: need("model", "tools")},
			progress: firstrun.Progress{},
			due:      true,
			wantStep: "",
			wantList: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotStep, gotList := opening(tc.plan, tc.progress, tc.due)
			if gotStep != tc.wantStep || gotList != tc.wantList {
				t.Fatalf("opening() = (%q, %v), want (%q, %v)", gotStep, gotList, tc.wantStep, tc.wantList)
			}
		})
	}
}

// TestApplyPlanUsesServerComputedFields verifies the screen shows every state and summary as the server sent it.
func TestApplyPlanUsesServerComputedFields(t *testing.T) {
	response := &setupv1.PlanResponse{
		Way:      firstrun.Full,
		Current:  "model",
		Due:      true,
		Ready:    false,
		Finished: false,
		Needs:    []string{"model"},
		Here:     true,
		Revision: "rev-plan-1",
		Steps: []*setupv1.Step{
			{
				Id:     "model",
				Title:  "Model",
				Needed: true,
				Proves: true,
				Scope:  setupv1.StepScope_STEP_SCOPE_PROFILE,
				State:  setupv1.StepState_STEP_STATE_DUE,
				Proved: false,
				Found:  &setupv1.Found{Said: "No model configured."},
			},
			{
				Id:     "background",
				Title:  "Background",
				Proves: true,
				Scope:  setupv1.StepScope_STEP_SCOPE_HOST,
				State:  setupv1.StepState_STEP_STATE_DONE,
				Proved: true,
				Found:  &setupv1.Found{Done: true, Said: "Service running."},
			},
			{
				Id:    "hidden",
				Title: "Hidden",
				Scope: setupv1.StepScope_STEP_SCOPE_PROFILE,
				State: setupv1.StepState_STEP_STATE_HIDDEN,
			},
		},
	}

	f := &firstRun{}
	f.applyPlan(response)

	if f.revision != "rev-plan-1" {
		t.Fatalf("applyPlan revision = %q, want rev-plan-1", f.revision)
	}
	if f.plan.Way != firstrun.Full || f.plan.Current != "model" || !f.plan.Due || f.plan.Finished {
		t.Fatalf("plan summary = %+v, want way=full current=model due=true finished=false", f.plan)
	}
	if len(f.plan.Needs) != 1 || f.plan.Needs[0].ID != "model" {
		t.Fatalf("plan needs = %+v, want [model]", f.plan.Needs)
	}
	shown := f.plan.Shown()
	if len(shown) != 2 {
		t.Fatalf("plan.Shown() len = %d, want 2", len(shown))
	}
	if shown[0].Step.ID != "model" || shown[0].State != firstrun.Due || shown[0].Proved || shown[0].Step.HostOnly() {
		t.Fatalf("first shown row = %+v, want model due unproved profile scope", shown[0])
	}
	if shown[1].Step.ID != "background" || shown[1].State != firstrun.Done || !shown[1].Proved || !shown[1].Step.HostOnly() {
		t.Fatalf("second shown row = %+v, want background done proved host scope", shown[1])
	}
}
