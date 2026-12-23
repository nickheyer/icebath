package doctor

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

type stubRegistrant []slash.Command

func (s stubRegistrant) Commands(*config.Config) []slash.Command { return s }

// answered is a Run that answers with nothing.
func answered(context.Context, *slash.Call) (string, error) { return "", nil }

// features and skills register commands from two functions, which the findings name as the owners of what clashes.
func features(host *slash.Slash, commands ...slash.Command) { host.Register(stubRegistrant(commands)) }

func skills(host *slash.Slash, commands ...slash.Command) { host.Register(stubRegistrant(commands)) }

// TestEveryHiddenCommandIsReported verifies that the check reports each command the registry leaves out: a name two of icebath's own
// commands claim as a failure naming both owners, a skill and a command of the profile's own that icebath's commands hide as warnings
// that say what to rename, and a command with no Run, and that a registry with nothing left out passes.
func TestEveryHiddenCommandIsReported(t *testing.T) {
	host := slash.New()
	features(host, slash.Command{Name: "export", Run: answered}, slash.Command{Name: "doctor", Aliases: []string{"checkup"}, Run: answered})
	skills(host, slash.Command{Name: "export", Run: answered}, slash.Command{Name: "doctor", Skill: true, Run: answered},
		slash.Command{Name: "tidy", Aliases: []string{"Checkup"}, Own: true, Run: answered}, slash.Command{Name: "idle"})
	check := checks{commands: &host.Registry}.Checks(nil)[0]
	if check.Name != "slash.names" || check.Area != doctor.AreaExtensions {
		t.Fatalf("check = %+v, want slash.names in the extensions area", check)
	}
	findings, err := check.Run(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		status doctor.Status
		text   string
		fix    string
	}{
		{doctor.Fail, "Two features of icebath claim /export", "This is a fault in icebath itself, not in your settings. Update " +
			"icebath with /update."},
		{doctor.Fail, "/idle does nothing on the server and is hidden", "This is a fault in icebath itself, not in your settings. Update " +
			"icebath with /update."},
		{doctor.Warn, "The skill /doctor is hidden by /doctor", "Rename the skill so its command has a name of its own."},
		{doctor.Warn, "The alias /Checkup of your command /tidy is hidden by /doctor", "Give your command a name of its own."},
	}
	if len(findings) != len(want) {
		t.Fatalf("findings = %+v, want %d", findings, len(want))
	}
	for i, finding := range findings {
		if finding.Status != want[i].status || finding.Text != want[i].text || finding.Fix != want[i].fix {
			t.Errorf("finding %d = (%v, %q, %q), want (%v, %q, %q)", i, finding.Status, finding.Text, finding.Fix, want[i].status,
				want[i].text, want[i].fix)
		}
	}
	if detail := findings[0].Detail; !strings.Contains(detail, "internal/slash/doctor.features") ||
		!strings.Contains(detail, "internal/slash/doctor.skills") {
		t.Errorf("the clash says %q, want both owners named", detail)
	}

	clean := slash.New()
	features(clean, slash.Command{Name: "export", Run: answered})
	findings, err = checks{commands: &clean.Registry}.names(t.Context(), nil)
	if err != nil || len(findings) != 1 || findings[0].Status != doctor.Good {
		t.Errorf("a registry with nothing left out gives %+v, %v, want one passing finding", findings, err)
	}
}
