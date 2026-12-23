package firstrun

import (
	"cmp"
	"slices"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	setupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1"
)

// Answer builds the SetupService plan message for plan and progress. The server that sends it fills what only it knows: whether the
// caller is on its computer, whether setup is due for that caller, and what an action said.
func Answer(plan Plan, progress Progress) *setupv1.PlanResponse {
	needs := make([]string, 0, len(plan.Needs))
	for _, step := range plan.Needs {
		needs = append(needs, step.ID)
	}
	// Only the proofs that still hold for each step's configuration count as passed since configuration.
	var proved []string
	for _, row := range plan.Rows {
		if row.Proved {
			proved = append(proved, row.Step.ID)
		}
	}
	response := &setupv1.PlanResponse{
		Progress: &setupv1.Progress{
			Way:      progress.Way,
			At:       progress.At,
			Skipped:  slices.Clone(progress.Skipped),
			Gone:     slices.Clone(progress.Gone),
			Proved:   proved,
			Started:  Stamp(progress.Started),
			Finished: Stamp(progress.Finished),
		},
		Way:      plan.Way,
		Current:  plan.Current,
		Due:      plan.Due,
		Ready:    len(plan.Needs) == 0,
		Finished: plan.Finished,
		Needs:    needs,
		Revision: Digest(plan, progress),
	}
	for _, row := range plan.Rows {
		step := row.Step
		response.Steps = append(response.Steps, &setupv1.Step{
			Id:      step.ID,
			Title:   step.Title,
			About:   step.About,
			Order:   int32(step.Order),
			Needed:  step.Needed,
			First:   step.First,
			Ways:    slices.Clone(step.Ways),
			Setting: step.Setting,
			Area:    step.Area,
			Slash:   step.Slash,
			Proves:  step.Proves,
			Found: &setupv1.Found{
				Done:   step.Found.Done,
				Lacks:  step.Found.Lacks,
				Absent: step.Found.Absent,
				Said:   step.Found.Said,
				Offers: slices.Clone(step.Found.Offers),
			},
			Scope:  scopeProto(step.Scope),
			State:  stateProto(row.State),
			Proved: row.Proved,
		})
	}
	return response
}

// Read rebuilds the plan and the progress a SetupService plan message carries, taking every state as the server worked it out. It is
// for a client program: a client shows the plan from it and never works one out itself, and the Digest of what it reads equals the
// revision the message carries.
func Read(response *setupv1.PlanResponse) (Plan, Progress) {
	sent := response.GetProgress()
	progress := Progress{
		Way:     sent.GetWay(),
		At:      sent.GetAt(),
		Skipped: sent.GetSkipped(),
		Gone:    sent.GetGone(),
		Proved:  sent.GetProved(),
	}
	if at := sent.GetStarted(); at != nil {
		progress.Started = at.AsTime()
	}
	if at := sent.GetFinished(); at != nil {
		progress.Finished = at.AsTime()
	}
	plan := Plan{
		Way:      cmp.Or(response.GetWay(), progress.Chosen()),
		Current:  response.GetCurrent(),
		Due:      response.GetDue(),
		Finished: response.GetFinished(),
	}
	for _, sent := range response.GetSteps() {
		found := sent.GetFound()
		plan.Rows = append(plan.Rows, Row{
			Step: Step{
				ID:      sent.GetId(),
				Title:   sent.GetTitle(),
				About:   sent.GetAbout(),
				Order:   int(sent.GetOrder()),
				Needed:  sent.GetNeeded(),
				First:   sent.GetFirst(),
				Ways:    sent.GetWays(),
				Setting: sent.GetSetting(),
				Area:    sent.GetArea(),
				Slash:   sent.GetSlash(),
				Scope:   scopeOf(sent.GetScope()),
				Proves:  sent.GetProves(),
				Found: Found{
					Done:   found.GetDone(),
					Lacks:  found.GetLacks(),
					Absent: found.GetAbsent(),
					Said:   found.GetSaid(),
					Offers: found.GetOffers(),
				},
			},
			State:  stateOf(sent.GetState()),
			Proved: sent.GetProved(),
		})
	}
	for _, id := range response.GetNeeds() {
		if row, ok := plan.Row(id); ok {
			plan.Needs = append(plan.Needs, row.Step)
		}
	}
	return plan, progress
}

// Stamp converts a time into a protobuf timestamp, nil when the time is zero.
func Stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

func scopeProto(scope Scope) setupv1.StepScope {
	if scope == ScopeHost {
		return setupv1.StepScope_STEP_SCOPE_HOST
	}
	return setupv1.StepScope_STEP_SCOPE_PROFILE
}

func scopeOf(scope setupv1.StepScope) Scope {
	if scope == setupv1.StepScope_STEP_SCOPE_HOST {
		return ScopeHost
	}
	return ScopeProfile
}

func stateProto(state State) setupv1.StepState {
	switch state {
	case Hidden:
		return setupv1.StepState_STEP_STATE_HIDDEN
	case Done:
		return setupv1.StepState_STEP_STATE_DONE
	case Gone:
		return setupv1.StepState_STEP_STATE_GONE
	case Skipped:
		return setupv1.StepState_STEP_STATE_SKIPPED
	case Due:
		return setupv1.StepState_STEP_STATE_DUE
	}
	return setupv1.StepState_STEP_STATE_UNSPECIFIED
}

func stateOf(state setupv1.StepState) State {
	switch state {
	case setupv1.StepState_STEP_STATE_DONE:
		return Done
	case setupv1.StepState_STEP_STATE_GONE:
		return Gone
	case setupv1.StepState_STEP_STATE_SKIPPED:
		return Skipped
	case setupv1.StepState_STEP_STATE_DUE:
		return Due
	}
	return Hidden
}
