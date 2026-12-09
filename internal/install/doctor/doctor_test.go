package doctor

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/install"
)

// A read of the recovery actions that records the names it was asked for and answers as it is told
type reader struct {
	restarted bool
	err       error
	asked     []string
}

func (r *reader) restarts(name string) (bool, error) {
	r.asked = append(r.asked, name)
	return r.restarted, r.err
}

// The check of the recovery actions comes after the image in the install area of the report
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

// No Windows service runs a test, so the check of this process finds nothing
func TestRecoveryOfThisProcessFindsNothing(t *testing.T) {
	findings, err := recovery(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Errorf("the check of a process no Windows service runs found %+v", findings)
	}
}

// Under no supervisor, or one that is not a Windows service, there is nothing to say and no service is asked about
func TestJudgedFindsNothingUnderAnotherSupervisor(t *testing.T) {
	for _, s := range []install.Supervisor{
		{},
		{Kind: install.Systemd, Name: "icebath.service", Scope: "user"},
		{Kind: install.Launchd, Name: "sh.liber.icebath", Scope: "gui/501"},
		{Kind: install.Runit, Name: "icebath", Scope: "/etc/sv"},
	} {
		r := &reader{restarted: true}
		if findings := judged(s, r.restarts); findings != nil {
			t.Errorf("under %+v the check found %+v", s, findings)
		}
		if len(r.asked) != 0 {
			t.Errorf("under %+v the check asked for the recovery actions of %q", s, r.asked)
		}
	}
}

// A service whose name can't be read is not asked about, and the fix tells how to find its name from this process's id
func TestJudgedWarnsOfAServiceWithNoName(t *testing.T) {
	r := &reader{restarted: true}
	findings := judged(install.Supervisor{Kind: install.Service}, r.restarts)
	if len(findings) != 1 {
		t.Fatalf("a service with no name gave %+v, want one finding", findings)
	}
	finding := findings[0]
	if finding.Status != doctor.Warn || finding.Key != "unnamed" {
		t.Errorf("a service with no name gave %v %q, want a warning keyed unnamed", finding.Status, finding.Key)
	}
	if !strings.Contains(finding.Text, "Windows service") || !strings.Contains(finding.Text, "can't be read") {
		t.Errorf("the finding does not say the name of the service can't be read: %q", finding.Text)
	}
	for _, word := range []string{`tasklist /svc /fi "pid eq ` + strconv.Itoa(os.Getpid()) + `"`, "sc.exe qfailure", "RESTART",
		"startup watchdog"} {
		if !strings.Contains(finding.Fix, word) {
			t.Errorf("the fix %q does not say %q", finding.Fix, word)
		}
	}
	if len(r.asked) != 0 {
		t.Errorf("a service with no name was asked about as %q", r.asked)
	}
}

// Each answer of the service manager about a named service gives its own finding, naming the service in its text and in the command of
// its fix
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
		{name: "a read that fails", err: errors.New("Access is denied."), status: doctor.Warn, key: "unread",
			text: "The recovery actions of the Windows service icebath can't be read", detail: "Access is denied",
			fix: "Run sc.exe qfailure icebath in a Command Prompt and check that each of its failure actions is RESTART. " + onlyRestart},
		{name: "no restart for every failure", status: doctor.Warn, key: "recovery",
			text: "The Windows service icebath does not start icebath again each time it ends itself",
			fix: "Run sc.exe failure icebath reset= 86400 actions= restart/5000 in a Command Prompt run as administrator, which makes " +
				"RESTART the action for every failure. " + onlyRestart},
		{name: "a restart for every failure", restarted: true, status: doctor.Good,
			text: "The Windows service icebath starts icebath again each time it ends itself"},
	} {
		r := &reader{restarted: c.restarted, err: c.err}
		findings := judged(install.Supervisor{Kind: install.Service, Name: "icebath"}, r.restarts)
		if len(findings) != 1 {
			t.Errorf("%s: gave %+v, want one finding", c.name, findings)
			continue
		}
		finding := findings[0]
		if finding.Status != c.status || finding.Key != c.key || finding.Text != c.text || finding.Detail != c.detail || finding.Fix != c.fix {
			t.Errorf("%s: gave %v %q %q %q %q, want %v %q %q %q %q", c.name, finding.Status, finding.Key, finding.Text, finding.Detail,
				finding.Fix, c.status, c.key, c.text, c.detail, c.fix)
		}
		if len(r.asked) != 1 || r.asked[0] != "icebath" {
			t.Errorf("%s: the recovery actions were asked for %q, want icebath once", c.name, r.asked)
		}
	}
}

// A service name with a space goes into the command of each fix in quotes, and the text names it as it is
func TestJudgedQuotesANameWithASpace(t *testing.T) {
	named := install.Supervisor{Kind: install.Service, Name: "icebath server"}
	unread := judged(named, (&reader{err: errors.New("The specified service does not exist as an installed service.")}).restarts)
	if len(unread) != 1 || !strings.Contains(unread[0].Fix, `sc.exe qfailure "icebath server" in`) ||
		!strings.Contains(unread[0].Text, "service icebath server can't") {
		t.Errorf("a name with a space was not quoted in the command of the fix alone: %+v", unread)
	}
	norestart := judged(named, (&reader{}).restarts)
	if len(norestart) != 1 || !strings.Contains(norestart[0].Fix, `sc.exe failure "icebath server" reset= 86400`) ||
		!strings.Contains(norestart[0].Text, "service icebath server does") {
		t.Errorf("a name with a space was not quoted in the command of the fix alone: %+v", norestart)
	}
}

// A name reaches sc.exe whole through a Command Prompt: a plain one as it is, one with a space, a tab, a quote or a character the
// Command Prompt acts on in quotes, a quote escaped with a backslash, and a character the Command Prompt counts as outside the quotes
// escaped with a caret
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
