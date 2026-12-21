package doctor

import (
	"context"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	doctorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

var reaches = sync.OnceValue(func() map[Reach]doctorv1.Reach {
	return map[Reach]doctorv1.Reach{Local: doctorv1.Reach_REACH_LOCAL, Online: doctorv1.Reach_REACH_ONLINE, Live: doctorv1.Reach_REACH_LIVE}
})

var statuses = sync.OnceValue(func() map[Status]doctorv1.Status {
	return map[Status]doctorv1.Status{Good: doctorv1.Status_STATUS_GOOD, Note: doctorv1.Status_STATUS_NOTE,
		Warn: doctorv1.Status_STATUS_WARN, Fail: doctorv1.Status_STATUS_FAIL}
})

// Planned converts the report areas and a check plan to their message with titles in the language said.
func Planned(said *lang.Language, plan []Check) *doctorv1.ChecksResponse {
	response := &doctorv1.ChecksResponse{}
	for _, area := range Areas() {
		response.Areas = append(response.Areas, &doctorv1.Area{Id: string(area.ID), Title: said.Copy("area:"+string(area.ID)+":title", area.Title)})
	}
	for _, check := range plan {
		response.Checks = append(response.Checks, checked(said, check))
	}
	return response
}

func checked(said *lang.Language, check Check) *doctorv1.Check {
	return &doctorv1.Check{Name: check.Name, Title: said.Copy("check:"+check.Name+":title", check.Title), Area: string(check.Area),
		Reach: reaches()[check.Reach], Window: check.Window, Order: int32(check.Order)}
}

// Resulted converts one check result to its message with titles in the language said.
func Resulted(said *lang.Language, result Result) *doctorv1.Result {
	out := &doctorv1.Result{Check: checked(said, result.Check), Took: result.Took.Milliseconds()}
	named := statuses()
	for _, finding := range result.Findings {
		out.Findings = append(out.Findings, &doctorv1.Finding{Status: named[finding.Status], Text: finding.Text, Detail: finding.Detail,
			Fix: finding.Fix, Repairable: finding.Repair != nil && finding.Status != Good, Ref: result.Check.Ref(finding),
			Dismissed: result.Dismissed(finding)})
	}
	for _, repaired := range result.Repairs {
		repair := &doctorv1.Repair{Ref: repaired.Finding, Said: repaired.Said}
		if repaired.Err != nil {
			repair.Error = repaired.Err.Error()
		}
		out.Repairs = append(out.Repairs, repair)
	}
	return out
}

// WindowChecks is what a window answers a DoctorWindowService ask with. It plans the window's own checks (Check.Window) that request
// names in the profile settings cfg and, unless planOnly, runs them and their repairs. An error that stopped the run comes back with
// the plan and the results gathered so far. A run that stopped because ctx ended is not an error.
func (d *Doctor) WindowChecks(ctx context.Context, cfg *config.Config, request *doctorv1.RunRequest, planOnly bool) (*doctorv1.ChecksResponse, []*doctorv1.Result, error) {
	asked := Ask{Only: request.GetOnly(), Live: request.GetLive(), Offline: request.GetOffline(), Repair: request.GetRepair(),
		Finding: request.GetFinding(), Window: true}
	plan, err := d.Plan(cfg, asked)
	if err != nil {
		return nil, nil, err
	}
	said := lang.Of(ctx)
	planned := Planned(said, plan)
	if planOnly {
		return planned, nil, nil
	}
	var results []*doctorv1.Result
	// Run reports one check result at a time.
	if _, err := d.Run(ctx, cfg, asked, func(result Result) { results = append(results, Resulted(said, result)) }); err != nil && ctx.Err() == nil {
		return planned, results, err
	}
	return planned, results, nil
}
