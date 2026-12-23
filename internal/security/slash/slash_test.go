package slash

import (
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
)

// TestChangesRunOnlyFromAnIcebathClient verifies that /security fix, dismiss and restore are refused with a sentence to a chat app's
// sender, an approver in a direct chat included, and to a sender whose chat app limits their commands, and run for the user of an
// icebath client.
func TestChangesRunOnlyFromAnIcebathClient(t *testing.T) {
	for _, c := range []struct {
		name    string
		call    *slash.Call
		at      access.Standing
		refused bool
	}{
		{"an approver in a direct chat", &slash.Call{Platform: "telegram"}, access.Standing{Approver: true}, true},
		{"a sender whose commands are limited", &slash.Call{Platform: surface.Unstated, Commands: []string{"security"}},
			access.Standing{Local: true}, true},
		{"a scheduled run a chat user started", &slash.Call{Platform: surface.Unstated}, access.Standing{}, true},
		{"the user of an icebath client", &slash.Call{Platform: surface.Unstated}, access.Standing{Local: true}, false},
	} {
		err := own(c.call, c.at, "/security fix", "changes this profile's settings or files on the server's computer")
		switch {
		case c.refused && (err == nil || !strings.HasSuffix(err.Error(), "not from a chat app.")):
			t.Errorf("/security fix from %s = %v, want the refusal", c.name, err)
		case !c.refused && err != nil:
			t.Errorf("/security fix from %s = %v, want it allowed", c.name, err)
		}
	}
}

// TestFindingsAndChecksAreSaidCleanly verifies that /security show and checks say every part of a finding and every check outcome, with
// control sequences and hidden characters taken out of text a check or a package source wrote.
func TestFindingsAndChecksAreSaidCleanly(t *testing.T) {
	const hostile = "The mirror refused\x1b]0;pwned\x07 the download‮"
	report := security.Report{Profile: "default", At: time.Now(), Findings: []security.Found{{ID: "test.own", Check: "test.own",
		CheckTitle: "Profile settings", Severity: security.High, Title: "A risky setting", About: hostile, Fix: "Turn it off.",
		Slash: "/settings test.risky", Setting: "test.risky", Repairs: "Turns it off."}},
		Checks: []security.Ran{{Name: "test.own", Title: "Profile settings", Findings: 1}, {Name: "test.down", Title: "Down", Failure: hostile},
			{Name: "test.quiet", Title: "Quiet", Looked: "Looked at 3 servers."}, {Name: "test.off", Title: "Off", Skipped: "Skipped in audit settings."}}}
	shown := Shown(report.Findings[0])
	for _, part := range []string{"High: A risky setting (test.own)", "Fix: Turn it off.", "Run: /settings test.risky", "Setting: test.risky",
		"/security fix test.own: Turns it off.", "The mirror refused the download"} {
		if !strings.Contains(shown, part) {
			t.Errorf("Shown() = %q, want it to contain %q", shown, part)
		}
	}
	checked := Checked(report)
	for _, part := range []string{"Found issues:", "Passed:\n- Quiet (test.quiet): Looked at 3 servers.", "Skipped:", "Could not check:\n- Down"} {
		if !strings.Contains(checked, part) {
			t.Errorf("Checked() = %q, want it to contain %q", checked, part)
		}
	}
	for name, text := range map[string]string{"Shown": shown, "Checked": checked} {
		if strings.ContainsAny(text, "\x1b\x07‮") {
			t.Errorf("%s() = %q, want no control sequence or hidden character", name, text)
		}
	}
}
