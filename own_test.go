package icebath

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	doctorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	languagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/languages/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/languages/v1/languagesv1connect"
	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
)

// planOf returns the names of the checks own plans for run, failing the test when the plan fails.
func planOf(t *testing.T, own Own, run *doctorv1.RunRequest) []string {
	t.Helper()
	answer := own.doctor(t.Context(), &doctorv1.Ask{Id: "plan", Run: run, PlanOnly: true})
	if answer.GetError() != "" {
		t.Fatalf("planning %+v failed: %s", run, answer.GetError())
	}
	if len(answer.GetResults()) > 0 {
		t.Fatalf("a plan-only ask ran %d checks", len(answer.GetResults()))
	}
	var names []string
	for _, check := range answer.GetPlan().GetChecks() {
		if !check.GetClient() {
			t.Errorf("the planned check %s is not marked as the client's", check.GetName())
		}
		names = append(names, check.GetName())
	}
	return names
}

// noted returns a check that reports one note.
func noted(name, area string, order int, reach CheckReach) Check {
	return Check{Name: name, Title: "Check " + name, Area: area, Order: order, Reach: reach,
		Run: func(context.Context, string) ([]Finding, error) {
			return []Finding{{Status: FindingNote, Text: name + " ran"}}, nil
		}}
}

// TestTheClientsChecksArePlannedByTheAsksFilters verifies that a client plans its own checks as the server's doctor plans its own: in
// area and order, by area, name and name prefix, live checks only when asked for or named, network checks left out of an offline run,
// and a filter that names none of them planning none without an error, since it may name a check of the server.
func TestTheClientsChecksArePlannedByTheAsksFilters(t *testing.T) {
	own := Own{Checks: []Check{
		noted("notes.render", AreaSystem, 20, CheckLocal),
		noted("notes.sync", AreaNetwork, 10, CheckOnline),
		noted("notes.account", AreaModels, 10, CheckLive),
		noted("notes.notify", AreaSystem, 10, CheckLocal),
	}}
	for _, c := range []struct {
		name string
		run  *doctorv1.RunRequest
		want []string
	}{
		{"everything but live, in area order", &doctorv1.RunRequest{}, []string{"notes.notify", "notes.render", "notes.sync"}},
		{"live as well", &doctorv1.RunRequest{Live: true}, []string{"notes.notify", "notes.render", "notes.account", "notes.sync"}},
		{"offline", &doctorv1.RunRequest{Offline: true}, []string{"notes.notify", "notes.render"}},
		{"one area", &doctorv1.RunRequest{Only: []string{AreaSystem}}, []string{"notes.notify", "notes.render"}},
		{"a live check named", &doctorv1.RunRequest{Only: []string{"notes.account"}}, []string{"notes.account"}},
		{"a prefix", &doctorv1.RunRequest{Only: []string{"notes"}}, []string{"notes.notify", "notes.render", "notes.sync"}},
		{"a check of the server", &doctorv1.RunRequest{Only: []string{"sessions.store"}}, nil},
		{"the check of a finding", &doctorv1.RunRequest{Finding: "notes.sync/offline"}, []string{"notes.sync"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := planOf(t, own, c.run); !slices.Equal(got, c.want) {
				t.Errorf("plan = %v, want %v", got, c.want)
			}
		})
	}
	answer := own.doctor(t.Context(), &doctorv1.Ask{Run: &doctorv1.RunRequest{Finding: "other.check/key"}, PlanOnly: true})
	if !strings.HasSuffix(answer.GetError(), ".") || !strings.Contains(answer.GetError(), "other.check") {
		t.Errorf("repairing a finding of a check the client lacks says %q, want a sentence that names the check", answer.GetError())
	}
}

// TestTheClientsChecksRunAndRepair verifies that a run returns each planned check's findings with their references and whether they
// can be repaired, that a repair runs the one finding's repair under its limit and the check again, and that a check that fails, panics
// or outlives its limit reports so in a finding.
func TestTheClientsChecksRunAndRepair(t *testing.T) {
	var fixed atomic.Bool
	var repairs atomic.Int32
	own := Own{Checks: []Check{
		{Name: "notes.notify", Title: "Notifications", Area: AreaSystem, Run: func(_ context.Context, profile string) ([]Finding, error) {
			if fixed.Load() {
				return []Finding{{Status: FindingGood, Text: "Notifications reach " + profile}}, nil
			}
			return []Finding{{Status: FindingWarn, Text: "Notifications are off", Key: "off", Fix: "Turn them on.",
				Repair: func(context.Context) (string, error) {
					repairs.Add(1)
					fixed.Store(true)
					return "turned notifications on", nil
				}}}, nil
		}},
		{Name: "notes.broken", Title: "Broken", Area: AreaSystem, Run: func(context.Context, string) ([]Finding, error) {
			return nil, errors.New("the folder is gone")
		}},
		{Name: "notes.panics", Title: "Panics", Area: AreaSystem, Run: func(context.Context, string) ([]Finding, error) {
			panic("no renderer")
		}},
	}}
	// A check that never ends reports its timeout. Its limit is short and asked apart, so every other check has all the time a loaded
	// computer needs.
	own.Checks = append(own.Checks, Check{Name: "notes.slow", Title: "Slow", Area: AreaSystem,
		Run: func(ctx context.Context, _ string) ([]Finding, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}})
	ran := func(run *doctorv1.RunRequest, limit time.Duration) map[string]*doctorv1.Result {
		t.Helper()
		answer := own.doctor(timed(t), &doctorv1.Ask{Id: "run", Run: run, Timeout: durationpb.New(limit),
			LiveTimeout: durationpb.New(limit), RepairTimeout: durationpb.New(time.Minute)})
		if answer.GetError() != "" {
			t.Fatalf("the run failed: %s", answer.GetError())
		}
		results := map[string]*doctorv1.Result{}
		for _, result := range answer.GetResults() {
			results[result.GetCheck().GetName()] = result
		}
		return results
	}
	if slow := ran(&doctorv1.RunRequest{Only: []string{"notes.slow"}}, 50*time.Millisecond)["notes.slow"].GetFindings(); len(slow) != 1 ||
		slow[0].GetRef() != "notes.slow/late" || slow[0].GetStatus() != doctorv1.Status_STATUS_WARN {
		t.Errorf("a check that outlived its limit found %v, want one warning notes.slow/late", slow)
	}
	results := ran(&doctorv1.RunRequest{Profile: "work", Live: true, Only: []string{"notes.notify", "notes.broken", "notes.panics"}},
		time.Minute)
	notify := results["notes.notify"].GetFindings()
	if len(notify) != 1 || notify[0].GetRef() != "notes.notify/off" || !notify[0].GetRepairable() ||
		notify[0].GetStatus() != doctorv1.Status_STATUS_WARN || notify[0].GetFix() != "Turn them on." {
		t.Errorf("notes.notify found %v, want one repairable warning notes.notify/off", notify)
	}
	for name, want := range map[string]string{"notes.broken": "notes.broken/failed", "notes.panics": "notes.panics/broke"} {
		if findings := results[name].GetFindings(); len(findings) != 1 || findings[0].GetRef() != want || findings[0].GetRepairable() {
			t.Errorf("%s found %v, want one finding %s that cannot be repaired", name, findings, want)
		}
	}
	if repairs.Load() != 0 {
		t.Fatal("a run that asked for no repair repaired")
	}
	repaired := ran(&doctorv1.RunRequest{Profile: "work", Repair: true, Finding: "notes.notify/off", Live: true}, time.Minute)
	result := repaired["notes.notify"]
	switch {
	case len(repaired) != 1:
		t.Errorf("repairing one finding ran %d checks, want only its own", len(repaired))
	case repairs.Load() != 1:
		t.Errorf("the repair ran %d times, want once", repairs.Load())
	case len(result.GetRepairs()) != 1 || result.GetRepairs()[0].GetRef() != "notes.notify/off" ||
		result.GetRepairs()[0].GetSaid() != "Turned notifications on." || result.GetRepairs()[0].GetError() != "":
		t.Errorf("repairs = %v, want notes.notify/off repaired with its sentence", result.GetRepairs())
	case len(result.GetFindings()) != 1 || result.GetFindings()[0].GetStatus() != doctorv1.Status_STATUS_GOOD ||
		result.GetFindings()[0].GetText() != "Notifications reach work":
		t.Errorf("after the repair the check found %v, want it good for the profile asked about", result.GetFindings())
	}
}

// TestTheClientsSectionsAreFilteredAndMasked verifies that a client's sections reach the report marked as the client's, filtered by the
// section the report asks for, with each secret shown by its two ends, or as Set in a hidden report, and masked in every other text.
func TestTheClientsSectionsAreFilteredAndMasked(t *testing.T) {
	const secret = "sk-notes-1234567890abcdef"
	var asked Asked
	own := Own{Sections: func(_ context.Context, ask Asked) ([]Section, error) {
		asked = ask
		return []Section{
			{Name: "notes", Title: "Notes", Order: 7, Rows: []Row{
				{Label: "Key", Value: "in the keychain", Mark: MarkGood, Secret: secret, Notes: []string{"Sent as " + secret + " to the sync"},
					Rows: []Row{{Label: "Copy", Value: secret, Mark: MarkWarn}}},
			}},
			{Name: "renderer", Title: "Renderer", Rows: []Row{{Label: "Images", Value: "Inline", Mark: MarkOff}}},
		}, nil
	}}
	answer := own.status(t.Context(), &statusv1.Ask{Id: "report", Limit: durationpb.New(time.Minute),
		Report: &statusv1.ReportRequest{Profile: "work", Depth: statusv1.Depth_DEPTH_DEEP, Section: "notes"}})
	if asked != (Asked{Profile: "work", Depth: DepthDeep, Section: "notes"}) {
		t.Errorf("the sections were asked for %+v, want the report's profile, depth and section", asked)
	}
	if len(answer.GetSections()) != 1 || answer.GetSections()[0].GetName() != "notes" || !answer.GetSections()[0].GetClient() ||
		answer.GetSections()[0].GetOrder() != 7 {
		t.Fatalf("the report got %v, want only the notes section, marked as the client's", answer.GetSections())
	}
	row := answer.GetSections()[0].GetRows()[0]
	short := redact.Short(secret)
	if row.GetValue() != short+", in the keychain" || row.GetMark() != statusv1.Mark_MARK_GOOD {
		t.Errorf("the secret row shows %q, want %q", row.GetValue(), short+", in the keychain")
	}
	if strings.Contains(row.GetNotes()[0], secret) || strings.Contains(row.GetRows()[0].GetValue(), secret) ||
		row.GetRows()[0].GetMark() != statusv1.Mark_MARK_WARN {
		t.Errorf("the secret shows in %q and %q", row.GetNotes()[0], row.GetRows()[0].GetValue())
	}
	hidden := own.status(t.Context(), &statusv1.Ask{Limit: durationpb.New(time.Minute), Report: &statusv1.ReportRequest{Hidden: true}})
	if len(hidden.GetSections()) != 2 {
		t.Fatalf("a report of every section got %d sections, want 2", len(hidden.GetSections()))
	}
	row = hidden.GetSections()[0].GetRows()[0]
	if row.GetValue() != "Set, in the keychain" || strings.Contains(row.GetNotes()[0], secret) ||
		strings.Contains(row.GetRows()[0].GetValue(), secret) {
		t.Errorf("a hidden report shows %q, %q and %q, want the secret only as Set", row.GetValue(), row.GetNotes()[0],
			row.GetRows()[0].GetValue())
	}
}

// TestSectionsThatFailAreCounted verifies that sections that take longer than the report waits count as one late section, and that a
// build that fails or panics says so in a sentence the report counts as one broken section.
func TestSectionsThatFailAreCounted(t *testing.T) {
	slow := Own{Sections: func(ctx context.Context, _ Asked) ([]Section, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	if answer := slow.status(t.Context(), &statusv1.Ask{Limit: durationpb.New(50 * time.Millisecond)}); answer.GetLate() != 1 ||
		len(answer.GetSections()) != 0 {
		t.Errorf("sections that outlived the report gave %+v, want one late section", answer)
	}
	failing := Own{Sections: func(context.Context, Asked) ([]Section, error) { return nil, errors.New("the renderer is gone") }}
	if answer := failing.status(t.Context(), &statusv1.Ask{}); answer.GetError() != "The renderer is gone." {
		t.Errorf("failed sections said %q, want the failure as a sentence", answer.GetError())
	}
	panicking := Own{Sections: func(context.Context, Asked) ([]Section, error) { panic("no renderer") }}
	if answer := panicking.status(t.Context(), &statusv1.Ask{}); !strings.Contains(answer.GetError(), "no renderer") ||
		!strings.HasSuffix(answer.GetError(), ".") {
		t.Errorf("panicking sections said %q, want a sentence that names the panic", answer.GetError())
	}
	partly := Own{Sections: func(context.Context, Asked) ([]Section, error) {
		return []Section{{Name: "notes", Title: "Notes"}}, errors.New("the renderer is gone")
	}}
	if answer := partly.status(t.Context(), &statusv1.Ask{}); answer.GetBroken() != 1 || len(answer.GetSections()) != 1 {
		t.Errorf("sections built beside a failure gave %+v, want the section and one broken", answer)
	}
}

// TestTheClientsChecksSectionsAndCatalogsWorkInProcess verifies that a client of a server in this process has its own check in the
// server's doctor plan and run, its own section in the server's status report, and that the catalogs the program carries translate on
// that server, and that a later Contribute joins the report and its stop leaves it.
func TestTheClientsChecksSectionsAndCatalogsWorkInProcess(t *testing.T) {
	dir := isolated(t)
	ctx := timed(t)
	srv := serving(t, ServerOptions{Dir: dir, Private: true, Locales: fstest.MapFS{
		"locales/es/custom.yaml": {Data: []byte("\"Custom greeting\": \"Saludo personalizado\"\n")},
	}})
	c, err := srv.Client(ctx, ClientOptions{Label: Label{Name: "custom-facet", Kind: KindWebapp}, Answers: true,
		Handles: []string{RequestApproval}, Own: Own{
			Checks: []Check{{Name: "custom.client", Title: "Custom client", Area: AreaSystem, Order: 10,
				Run: func(context.Context, string) ([]Finding, error) {
					return []Finding{{Status: FindingGood, Text: "Custom client check passed", Key: "ok"}}, nil
				}}},
			Sections: func(context.Context, Asked) ([]Section, error) {
				return []Section{{Name: "custom_ui", Title: "Custom UI", Order: 99,
					Rows: []Row{{Label: "Renderer", Value: "Custom webview", Mark: MarkGood}}}}, nil
			},
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	doctors := doctorv1connect.NewDoctorServiceClient(c.Conn())
	plan, err := doctors.Checks(ctx, &doctorv1.ChecksRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(plan.GetChecks(), func(check *doctorv1.Check) bool {
		return check.GetName() == "custom.client" && check.GetClient()
	}) {
		t.Error("DoctorService.Checks does not plan the client's own check")
	}
	stream, err := doctors.Run(ctx, &doctorv1.RunRequest{Only: []string{"custom.client"}})
	if err != nil {
		t.Fatal(err)
	}
	found := ""
	for {
		event, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if result := event.GetResult(); result.GetCheck().GetName() == "custom.client" && len(result.GetFindings()) > 0 {
			found = result.GetFindings()[0].GetText()
		}
	}
	stream.Close()
	if found != "Custom client check passed" {
		t.Errorf("DoctorService.Run found %q, want the client's own finding", found)
	}
	sectioned := func() *statusv1.Section {
		t.Helper()
		report, err := statusv1connect.NewStatusServiceClient(c.Conn()).Report(ctx, &statusv1.ReportRequest{})
		if err != nil {
			t.Fatal(err)
		}
		var contributed *statusv1.Section
		ui := false
		for _, section := range report.GetSections() {
			switch section.GetName() {
			case "contributed":
				contributed = section
			case "custom_ui":
				ui = true
				if section.GetTitle() != "Custom UI" || !section.GetClient() || len(section.GetRows()) != 1 ||
					section.GetRows()[0].GetValue() != "Custom webview" {
					t.Errorf("the client's section reached the report as %v", section)
				}
			}
		}
		if !ui {
			t.Error("StatusService.Report does not show the client's own section")
		}
		return contributed
	}
	if sectioned() != nil {
		t.Fatal("a section nothing contributed reached the report")
	}
	stop, err := c.Contribute(Own{Sections: func(context.Context, Asked) ([]Section, error) {
		return []Section{{Name: "contributed", Title: "Contributed", Rows: []Row{{Label: "Later", Value: "Joined"}}}}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if sectioned() == nil {
		t.Error("the section Contribute added did not reach the report")
	}
	stop()
	if sectioned() != nil {
		t.Error("the section Contribute added stayed in the report after its stop")
	}
	catalog, err := languagesv1connect.NewLanguageServiceClient(c.Conn()).Catalog(ctx, &languagesv1.CatalogRequest{Language: "es"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(catalog.GetEntries(), func(entry *languagesv1.Entry) bool {
		return entry.GetKey() == "Custom greeting" && entry.GetText() == "Saludo personalizado"
	}) {
		t.Error("the server does not translate the words the program carries")
	}
}
