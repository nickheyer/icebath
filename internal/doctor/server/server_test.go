package server

import (
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	doctorv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
)

// TestRunStreamsThePlanThenResultsThenASummaryWithDismissedCounts verifies DoctorService.Run, which every client draws a report from:
// the plan comes first and names the checks it runs, a result follows for each check, and the summary closes the stream with the
// counts, the dismissed finding counted as dismissed and not as a warning.
func TestRunStreamsThePlanThenResultsThenASummaryWithDismissedCounts(t *testing.T) {
	repaired := map[string]*atomic.Int32{"one": {}, "two": {}}
	cfg, dr := doctorIn(t, pair(repaired))
	services := connect.NewServer()
	doctorv1connect.RegisterDoctorServiceHandler(services, &service{config: cfg, doctor: dr})
	c := doctorv1connect.NewDoctorServiceClient(connect.NewClient(connectinprocess.New(services)))
	if _, err := c.Dismiss(t.Context(), &doctorv1.DismissRequest{Ref: "sys.pair/one"}); err != nil {
		t.Fatal(err)
	}
	stream, err := c.Run(t.Context(), &doctorv1.RunRequest{Only: []string{"sys.pair"}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var kinds []string
	var plan *doctorv1.ChecksResponse
	var result *doctorv1.Result
	var summary *doctorv1.Summary
	for {
		message, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch kind := message.GetKind().(type) {
		case *doctorv1.RunResponse_Plan:
			kinds, plan = append(kinds, "plan"), kind.Plan
		case *doctorv1.RunResponse_Result:
			kinds, result = append(kinds, "result"), kind.Result
		case *doctorv1.RunResponse_Summary:
			kinds, summary = append(kinds, "summary"), kind.Summary
		}
	}
	if len(kinds) != 3 || kinds[0] != "plan" || kinds[1] != "result" || kinds[2] != "summary" {
		t.Fatalf("Run sent %v, want the plan, one result and the summary in that order", kinds)
	}
	if checks := plan.GetChecks(); len(checks) != 1 || checks[0].GetName() != "sys.pair" {
		t.Fatalf("plan = %v, want sys.pair alone", checks)
	}
	findings := result.GetFindings()
	if len(findings) != 2 || !findings[0].GetDismissed() || findings[1].GetDismissed() {
		t.Fatalf("result findings = %v, want one marked dismissed and two counted", findings)
	}
	if summary.GetChecks() != 1 || summary.GetWarnings() != 1 || summary.GetDismissed() != 1 || summary.GetRepairable() != 1 {
		t.Fatalf("summary = %+v, want 1 check, 1 warning, 1 dismissed and 1 repairable", summary)
	}
	if repaired["one"].Load()+repaired["two"].Load() != 0 {
		t.Fatal("a run without repair repaired a finding")
	}
	unknown, err := c.Run(t.Context(), &doctorv1.RunRequest{Only: []string{"nosuch"}})
	if err == nil {
		defer unknown.Close()
		_, err = unknown.Receive()
	}
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Run of an unknown check = %v, want invalid argument", err)
	}
}
