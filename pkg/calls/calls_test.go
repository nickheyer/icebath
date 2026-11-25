package calls

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

// A call answered at once is given the wait set, at least Least, and none when none is set; a call long by its nature and a stream are
// never given up; a stream alone is asked after once quiet for the wait set
func TestEachClassWaitsAsItShould(t *testing.T) {
	const install = "/icebath.extensions.v1.ExtensionService/Install"
	const list = "/icebath.extensions.v1.ExtensionService/List"
	for _, c := range []struct {
		procedure string
		stream    bool
		want      Class
	}{
		{install, false, Long},
		{list, false, Prompt},
		{"/icebath.plugins.agent.v1.AgentService/Watch", true, Stream},
		// A stream is a stream whatever its procedure
		{install, true, Stream},
		{"/elsewhere.Service/Anything", false, Prompt},
	} {
		if got := Of(c.procedure, c.stream); got != c.want {
			t.Errorf("%s (stream %v) is of class %d, want %d", c.procedure, c.stream, got, c.want)
		}
	}
	for _, c := range []struct {
		class           Class
		wait            time.Duration
		deadline, quiet time.Duration
	}{
		{Prompt, 2 * time.Minute, 2 * time.Minute, 0},
		{Prompt, 0, 0, 0},
		{Prompt, time.Second, Least, 0},
		{Prompt, -time.Second, 0, 0},
		{Long, 2 * time.Minute, 0, 0},
		{Long, 0, 0, 0},
		{Stream, 2 * time.Minute, 0, 2 * time.Minute},
		{Stream, time.Second, 0, Least},
		{Stream, 0, 0, 0},
	} {
		if got := Deadline(c.class, c.wait); got != c.deadline {
			t.Errorf("class %d under a wait of %s is given up after %s, want %s", c.class, c.wait, got, c.deadline)
		}
		if got := Quiet(c.class, c.wait); got != c.quiet {
			t.Errorf("class %d under a wait of %s is asked after once quiet for %s, want %s", c.class, c.wait, got, c.quiet)
		}
	}
}

// Every procedure listed as long is one a service of the tree could have, and the calls the owner names as long by nature are among them
func TestTheLongCallsAreWellFormed(t *testing.T) {
	shape := regexp.MustCompile(`^/icebath(\.[a-z]+)+\.v1\.[A-Z][A-Za-z]*Service/[A-Z][A-Za-z]*$`)
	for procedure := range long {
		if !shape.MatchString(procedure) {
			t.Errorf("%q is no procedure", procedure)
		}
	}
	for _, procedure := range []string{"/icebath.extensions.v1.ExtensionService/Install", "/icebath.backup.v1.BackupService/Snapshot",
		"/icebath.update.v1.UpdateService/Command", "/icebath.plugins.llamacpp.v1.LocalModelsService/Download",
		"/icebath.profile.v1.ProfileService/Import", "/icebath.sessions.v1.SessionService/Export", "/icebath.runner.v1.RunnerService/Wait"} {
		if Of(procedure, false) != Long {
			t.Errorf("%s is not long", procedure)
		}
	}
}

// A call that only reads, by its service's word or by the word its method begins with, may be asked again; one that may have changed
// something is said to have perhaps been done already
func TestOnlyReadsGoAgainUnsaid(t *testing.T) {
	for procedure, want := range map[string]bool{
		"/icebath.sessions.v1.SessionService/List":            true,
		"/icebath.config.v1.ConfigService/Get":                true,
		"/icebath.plugins.agent.v1.AgentService/Subagents":    true,
		"/icebath.provider.v1.ProviderService/Catalogs":       true,
		"/icebath.plugins.agent.v1.AgentService/Send":         false,
		"/icebath.sessions.v1.SessionService/Delete":          false,
		"/icebath.plugins.cron.v1.CronService/Suggestions":    false,
		"/icebath.plugins.googlemeet.v1.MeetService/Listless": false,
		"nonsense": false,
	} {
		if got := Repeatable(procedure, false); got != want {
			t.Errorf("%s may go again: %v, want %v", procedure, got, want)
		}
	}
	if !Repeatable("/icebath.sessions.v1.SessionService/Delete", true) {
		t.Error("a call its service says is idempotent may not go again")
	}
	changed := (&TimedOut{Procedure: "/icebath.sessions.v1.SessionService/Delete", Wait: time.Minute, Changes: true}).Said()
	if changed != "icebath did not answer Session delete within 1 minute, and it may have been done already." {
		t.Errorf("a call that changes something reads %q", changed)
	}
}

// What a person reads of a call: the service and what it does in words, and the wait in words
func TestCallsAreSaidInWords(t *testing.T) {
	for procedure, want := range map[string]string{
		"/icebath.sessions.v1.SessionService/List":                 "Session list",
		"/icebath.plugins.llamacpp.v1.LocalModelsService/Download": "Local models download",
		"/icebath.extensions.v1.ExtensionService/CheckUpdates":     "Extension check updates",
		"/icebath.plugins.onepassword.v1.OnePasswordService/Setup": "One password setup",
		"/icebath.plugins.mcp.v1.McpService/CallTool":              "Mcp call tool",
		"nonsense": "nonsense",
	} {
		if got := Title(procedure); got != want {
			t.Errorf("%s is said as %q, want %q", procedure, got, want)
		}
	}
	timed := (&TimedOut{Procedure: "/icebath.sessions.v1.SessionService/List", Wait: 2 * time.Minute}).Error()
	if !strings.HasPrefix(timed, "icebath did not answer Session list within 2 minutes.") {
		t.Errorf("a call that timed out reads %q", timed)
	}
	silent := (&Silent{Procedure: "/icebath.plugins.agent.v1.AgentService/Watch", Wait: 90 * time.Second}).Error()
	if !strings.HasPrefix(silent, "icebath sent nothing on Agent watch for 90 seconds") {
		t.Errorf("a stream that went quiet reads %q", silent)
	}
}
