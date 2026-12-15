package app

import (
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/firstrun"
)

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
