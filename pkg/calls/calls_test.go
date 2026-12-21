package calls

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
)

// TestEachClassWaitsAsItShould verifies timeout and idle-probe windows for Prompt, Long, and Stream calls.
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
		// Streaming overrides any procedure classification.
		{install, true, Stream},
		{"/elsewhere.Service/Anything", false, Prompt},
	} {
		if got := Of(c.procedure, c.stream); got != c.want {
			t.Errorf("Of(%s, %v) = %d, want %d", c.procedure, c.stream, got, c.want)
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
			t.Errorf("Deadline(%d, %s) = %s, want %s", c.class, c.wait, got, c.deadline)
		}
		if got := Quiet(c.class, c.wait); got != c.quiet {
			t.Errorf("Quiet(%d, %s) = %s, want %s", c.class, c.wait, got, c.quiet)
		}
	}
}

// TestTheLongCallsAreWellFormed verifies all entries in long match the expected procedure path format.
func TestTheLongCallsAreWellFormed(t *testing.T) {
	shape := regexp.MustCompile(`^/icebath(\.[a-z]+)+\.v1\.[A-Z][A-Za-z]*Service/[A-Z][A-Za-z]*$`)
	for procedure := range long() {
		if !shape.MatchString(procedure) {
			t.Errorf("invalid procedure path %q", procedure)
		}
	}
	for _, procedure := range []string{
		"/icebath.extensions.v1.ExtensionService/Install",
		"/icebath.backup.v1.BackupService/Snapshot",
		"/icebath.update.v1.UpdateService/Command",
		"/icebath.plugins.llamacpp.v1.LocalModelsService/Download",
		"/icebath.profile.v1.ProfileService/Import",
		"/icebath.sessions.v1.SessionService/Export",
		"/icebath.runner.v1.RunnerService/Wait",
		agentv1connect.AgentServiceCommandProcedure,
		agentv1connect.AgentServiceCallProcedure,
		extensionsv1connect.ExtensionServiceUpdateAllProcedure,
		extensionsv1connect.ExtensionServiceShowPackProcedure,
		extensionsv1connect.ExtensionServiceRemovePackProcedure,
		extensionsv1connect.ExtensionServiceRefreshSignInProcedure,
		setupv1connect.SetupServiceApplyBlankProcedure,
		setupv1connect.SetupServiceResetProcedure,
	} {
		if Of(procedure, false) != Long {
			t.Errorf("%s should be classified as Long", procedure)
		}
	}
}

// TestOnlyReadsGoAgainUnsaid verifies Repeatable for read-only and idempotent procedures and TimedOut.Said for mutating calls.
func TestOnlyReadsGoAgainUnsaid(t *testing.T) {
	for procedure, want := range map[string]bool{
		"/icebath.sessions.v1.SessionService/List":                 true,
		"/icebath.config.v1.ConfigService/Get":                     true,
		"/icebath.plugins.agent.v1.AgentService/Subagents":         true,
		"/icebath.provider.v1.ProviderService/Catalogs":            true,
		configv1connect.ConfigServiceOptionsProcedure:              true,
		serverv1connect.ServerServiceBusyProcedure:                 true,
		extensionsv1connect.WidgetServiceListProcedure:             true,
		extensionsv1connect.WidgetServiceRenderProcedure:           true,
		agentv1connect.AgentServiceAliasesProcedure:                true,
		agentv1connect.AgentServiceQuickCommandsProcedure:          true,
		agentv1connect.AgentServicePersonalitiesProcedure:          true,
		providerv1connect.ProviderServiceSignInMethodsProcedure:    true,
		setupv1connect.SetupServicePreviewBlankProcedure:           true,
		"/icebath.plugins.agent.v1.AgentService/Send":              false,
		"/icebath.sessions.v1.SessionService/Delete":               false,
		"/icebath.plugins.cron.v1.CronService/Suggestions":         false,
		"/icebath.plugins.googlemeet.v1.MeetService/Listless":      false,
		agentv1connect.AgentServiceCommandProcedure:                false,
		agentv1connect.AgentServiceCallProcedure:                   false,
		extensionsv1connect.ExtensionServiceUpdateAllProcedure:     false,
		extensionsv1connect.ExtensionServiceRemovePackProcedure:    false,
		extensionsv1connect.ExtensionServiceRefreshSignInProcedure: false,
		setupv1connect.SetupServiceApplyBlankProcedure:             false,
		setupv1connect.SetupServiceResetProcedure:                  false,
		"nonsense": false,
	} {
		if got := Repeatable(procedure, false); got != want {
			t.Errorf("Repeatable(%s, false) = %v, want %v", procedure, got, want)
		}
	}
	if !Repeatable("/icebath.sessions.v1.SessionService/Delete", true) {
		t.Error("idempotent procedure should be repeatable")
	}
	changed := (&TimedOut{Procedure: "/icebath.sessions.v1.SessionService/Delete", Wait: time.Minute, Changes: true}).Said()
	if changed != "Session delete timed out after 1 minute. Check whether the change took effect before retrying." {
		t.Errorf("TimedOut.Said() = %q", changed)
	}
}

// TestCallsAreSaidInWords verifies Title formatting and TimedOut/Silent error strings.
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
			t.Errorf("Title(%s) = %q, want %q", procedure, got, want)
		}
	}
	timed := (&TimedOut{Procedure: "/icebath.sessions.v1.SessionService/List", Wait: 2 * time.Minute}).Error()
	if !strings.HasPrefix(timed, "Session list timed out after 2 minutes.") {
		t.Errorf("TimedOut.Error() = %q", timed)
	}
	silent := (&Silent{Procedure: "/icebath.plugins.agent.v1.AgentService/Watch", Wait: 90 * time.Second}).Error()
	if !strings.HasPrefix(silent, "Agent watch was idle for 90 seconds") {
		t.Errorf("Silent.Error() = %q", silent)
	}
}

// TestRestartableNamesSessionOpens verifies Restartable matches only the four session open RPCs.
func TestRestartableNamesSessionOpens(t *testing.T) {
	for _, procedure := range []string{
		sessionsv1connect.SessionServiceCreateProcedure,
		sessionsv1connect.SessionServiceBranchProcedure,
		sessionsv1connect.SessionServiceGetProcedure,
		sessionsv1connect.SessionServiceResolveProcedure,
	} {
		if !Restartable(procedure) {
			t.Errorf("Restartable(%s) = false, want true", procedure)
		}
	}
	if Restartable(sessionsv1connect.SessionServiceDeleteProcedure) {
		t.Errorf("Restartable(%s) = true, want false", sessionsv1connect.SessionServiceDeleteProcedure)
	}
}
