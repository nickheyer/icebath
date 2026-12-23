package doctor

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/install"
)

// Fake recovery reader recording queried service names.
type reader struct {
	restarted bool
	err       error
	asked     []string
}

func (r *reader) restarts(name string) (bool, error) {
	r.asked = append(r.asked, name)
	return r.restarted, r.err
}

// Verify install.service appears immediately after install.image.
func TestTheServiceCheckFollowsTheImage(t *testing.T) {
	list := checks{}.Checks(nil)
	at := -1
	for i, check := range list {
		if check.Name == "install.service" {
			at = i
		}
	}
	if at < 1 || list[at-1].Name != "install.image" {
		t.Fatalf("install.service is not listed right after install.image: %+v", list)
	}
	check := list[at]
	if check.Title != "Windows service recovery" || check.Area != doctor.AreaInstall || check.Order != 46 || check.Run == nil {
		t.Errorf("install.service is %q in %q at %d, want Windows service recovery in install at 46 with a run", check.Title, check.Area,
			check.Order)
	}
	if check.Order <= list[at-1].Order {
		t.Errorf("install.service at %d does not come after install.image at %d", check.Order, list[at-1].Order)
	}
}

// Unsupervised test process should produce no recovery findings.
func TestRecoveryOfThisProcessFindsNothing(t *testing.T) {
	findings, err := recovery(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Errorf("expected no findings for unsupervised process, got %+v", findings)
	}
}

// Non-Windows supervisors should produce no findings or queries.
func TestJudgedFindsNothingUnderAnotherSupervisor(t *testing.T) {
	for _, s := range []install.Supervisor{
		{},
		{Kind: install.Systemd, Name: "icebath.service", Scope: "user"},
		{Kind: install.Launchd, Name: "sh.liber.icebath", Scope: "gui/501"},
		{Kind: install.Runit, Name: "icebath", Scope: "/etc/sv"},
	} {
		r := &reader{restarted: true}
		if findings := judged(s, r.restarts); findings != nil {
			t.Errorf("under %+v expected nil findings, got %+v", s, findings)
		}
		if len(r.asked) != 0 {
			t.Errorf("under %+v expected no service queries, got %q", s, r.asked)
		}
	}
}

// Unnamed Windows service should warn without querying and explain how to inspect it.
func TestJudgedWarnsOfAServiceWithNoName(t *testing.T) {
	r := &reader{restarted: true}
	findings := judged(install.Supervisor{Kind: install.Service}, r.restarts)
	if len(findings) != 1 {
		t.Fatalf("unnamed service returned %+v, want 1 finding", findings)
	}
	finding := findings[0]
	if finding.Status != doctor.Warn || finding.Key != "unnamed" {
		t.Errorf("unnamed service returned %v %q, want warning with key unnamed", finding.Status, finding.Key)
	}
	if !strings.Contains(finding.Text, "Windows service") || !strings.Contains(finding.Text, "Cannot read") {
		t.Errorf("finding text does not report unreadable service name: %q", finding.Text)
	}
	for _, word := range []string{`tasklist /svc /fi "pid eq ` + strconv.Itoa(os.Getpid()) + `"`, "sc.exe qfailure", "RESTART",
		"startup watchdog"} {
		if !strings.Contains(finding.Fix, word) {
			t.Errorf("fix %q missing %q", finding.Fix, word)
		}
	}
	if len(r.asked) != 0 {
		t.Errorf("unnamed service should not query sc, got %q", r.asked)
	}
}

// Verify findings and fix commands for named Windows service states.
func TestJudgedReportsTheRecoveryActionsOfANamedService(t *testing.T) {
	for _, c := range []struct {
		name      string
		restarted bool
		err       error
		status    doctor.Status
		key       string
		text      string
		detail    string
		fix       string
	}{
		{name: "read error", err: errors.New("Access is denied."), status: doctor.Warn, key: "unread",
			text: "Cannot read recovery actions for Windows service icebath", detail: "Access is denied",
			fix: "Run sc.exe qfailure icebath in a Command Prompt and verify every failure action is RESTART. " + onlyRestart},
		{name: "missing restart action", status: doctor.Warn, key: "recovery",
			text: "Windows service icebath does not restart icebath on every failure",
			fix: "Run sc.exe failure icebath reset= 86400 actions= restart/5000 from an administrator Command Prompt to set RESTART " +
				"for every failure. " + onlyRestart},
		{name: "restart on failure configured", restarted: true, status: doctor.Good,
			text: "Windows service icebath restarts icebath on failure"},
	} {
		r := &reader{restarted: c.restarted, err: c.err}
		findings := judged(install.Supervisor{Kind: install.Service, Name: "icebath"}, r.restarts)
		if len(findings) != 1 {
			t.Errorf("%s: got %+v, want 1 finding", c.name, findings)
			continue
		}
		finding := findings[0]
		if finding.Status != c.status || finding.Key != c.key || finding.Text != c.text || finding.Detail != c.detail || finding.Fix != c.fix {
			t.Errorf("%s: got %v %q %q %q %q, want %v %q %q %q %q", c.name, finding.Status, finding.Key, finding.Text, finding.Detail,
				finding.Fix, c.status, c.key, c.text, c.detail, c.fix)
		}
		if len(r.asked) != 1 || r.asked[0] != "icebath" {
			t.Errorf("%s: queried %q, want [icebath]", c.name, r.asked)
		}
	}
}

// Service names with spaces should be quoted only in command arguments, not in Text.
func TestJudgedQuotesANameWithASpace(t *testing.T) {
	named := install.Supervisor{Kind: install.Service, Name: "icebath server"}
	unread := judged(named, (&reader{err: errors.New("The specified service does not exist as an installed service.")}).restarts)
	if len(unread) != 1 || !strings.Contains(unread[0].Fix, `sc.exe qfailure "icebath server" in`) ||
		!strings.Contains(unread[0].Text, "service icebath server") {
		t.Errorf("service name with space was not quoted properly in fix: %+v", unread)
	}
	norestart := judged(named, (&reader{}).restarts)
	if len(norestart) != 1 || !strings.Contains(norestart[0].Fix, `sc.exe failure "icebath server" reset= 86400`) ||
		!strings.Contains(norestart[0].Text, "service icebath server does") {
		t.Errorf("service name with space was not quoted properly in fix: %+v", norestart)
	}
}

// Verify cmd.exe argument quoting and escaping for sc.exe.
func TestArgumentQuotesWhatACommandPromptSplits(t *testing.T) {
	for name, want := range map[string]string{
		"icebath":            "icebath",
		"MSSQL$icebath":      "MSSQL$icebath",
		"icebath-server_2.0": "icebath-server_2.0",
		"icebath server":     `"icebath server"`,
		"icebath\tserver":    "\"icebath\tserver\"",
		"ice&bath":           `"ice&bath"`,
		"ice|bath>out":       `"ice|bath>out"`,
		`ice"bath`:           `"ice\"bath"`,
		`ice"bath &more`:     `"ice\"bath ^&more"`,
		`a"b"c&d`:            `"a\"b\"c&d"`,
		`a"b^c`:              `"a\"b^^c"`,
	} {
		if got := argument(name); got != want {
			t.Errorf("argument(%q) = %s, want %s", name, got, want)
		}
	}
}
