// Package calls classifies RPC calls by timeout behavior and formats human-readable call titles and errors.
package calls

import (
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Class categorizes an RPC call's timeout behavior.
type Class int

const (
	// Prompt calls expect an immediate response and time out after the configured wait.
	Prompt Class = iota
	// Long calls (installs, downloads, backups) run without a client timeout.
	Long
	// Stream calls stay open while active and probe server health after an idle period.
	Stream
)

// Least is the minimum nonzero timeout for a call.
const Least = 5 * time.Second

// Offered is how long the UI offers to retry a timed-out call before failing it.
const Offered = 30 * time.Second

// Function Of returns the timeout Class for procedure.
func Of(procedure string, stream bool) Class {
	switch {
	case stream:
		return Stream
	case long()[procedure]:
		return Long
	}
	return Prompt
}

// Waited clamps wait to at least Least, or returns 0 when wait is non-positive.
func Waited(wait time.Duration) time.Duration {
	if wait <= 0 {
		return 0
	}
	return max(wait, Least)
}

// Deadline returns the call timeout for class under wait, or 0 for non-Prompt calls.
func Deadline(class Class, wait time.Duration) time.Duration {
	if class != Prompt {
		return 0
	}
	return Waited(wait)
}

// Quiet returns the stream idle probe interval for class under wait, or 0 for non-Stream calls.
func Quiet(class Class, wait time.Duration) time.Duration {
	if class != Stream {
		return 0
	}
	return Waited(wait)
}

// Title formats an RPC procedure path into a human-readable label (for example, "Session list").
func Title(procedure string) string {
	service, method, ok := strings.Cut(strings.TrimPrefix(procedure, "/"), "/")
	if !ok {
		return strs.Filled(procedure, "A call")
	}
	if dot := strings.LastIndexByte(service, '.'); dot >= 0 {
		service = service[dot+1:]
	}
	name := words(strings.TrimSuffix(service, "Service"))
	if name == "" {
		return strs.Lower(words(method))
	}
	return name + " " + strs.Lower(words(method))
}

// words splits a PascalCase identifier into space-separated words.
func words(name string) string {
	var out strings.Builder
	runes := []rune(name)
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) && (unicode.IsLower(runes[i-1]) || i+1 < len(runes) && unicode.IsLower(runes[i+1])) {
			out.WriteByte(' ')
			r = unicode.ToLower(r)
		}
		out.WriteRune(r)
	}
	return out.String()
}

// reads lists method-name prefixes for read-only procedures that are safe to retry.
var reads = []string{"List", "Get", "Show", "Status", "Read", "Search", "Overview", "Catalog", "Info", "Describe", "Resolve", "Files",
	"Measures", "Events", "Preview", "Diff", "Health", "Stats", "Specs", "Models", "Usage", "Limits", "History", "Receipt", "Contents",
	"Archives", "Snapshots", "Checks", "Lost", "Notices", "Importers", "Importable", "Index", "Sheet", "Roster", "Messages", "Outputs",
	"Output", "Notes", "Blueprints", "Catalogs", "Incidents", "Boards", "Tasks", "Task", "Jobs", "Job", "Servers", "Which",
	"Capabilities", "State", "Log", "Peers", "Work", "Replica", "Methods", "Accounts", "Devices", "Deliveries", "Attempts", "Targets",
	"Services", "Taps", "Bundles", "Modified", "Value", "Report", "Dump", "Insights", "Packs", "Skins", "Prefixes", "Complete",
	"Microphones", "Voice", "Size", "Channels", "Updates", "Env", "Imports", "Trees", "Goals", "Subagents", "Tail", "Chats", "Installed",
	"Hatches", "Drawn", "Quote", "Changes", "Sources", "Thumbnail", "Player", "Calls", "Transcript", "Signed", "Pending", "Plan",
	"ContextView", "Worktrees", "Options", "Render", "Busy", "Aliases", "QuickCommands", "Personalities",
	"SignInMethods", "PreviewBlank"}

// opens lists the procedures that open a session, which a client sends again to the server that took its settings folder over after a
// restart. Create and Branch carry a request id the server answers a repeated request by, and Get and Resolve only read.
var opens = []string{
	sessionsv1connect.SessionServiceCreateProcedure,
	sessionsv1connect.SessionServiceBranchProcedure,
	sessionsv1connect.SessionServiceGetProcedure,
	sessionsv1connect.SessionServiceResolveProcedure,
}

// Restartable reports whether procedure opens a session and may be sent again once the server that refused or dropped it because it
// restarts has come back. A request that changes something is sent again only when it carries a request id.
func Restartable(procedure string) bool {
	return slices.Contains(opens, procedure)
}

// Repeatable reports whether procedure is safe to retry (idempotent or read-only by method prefix).
func Repeatable(procedure string, idempotent bool) bool {
	if idempotent {
		return true
	}
	_, method, ok := strings.Cut(strings.TrimPrefix(procedure, "/"), "/")
	if !ok {
		return false
	}
	for _, word := range reads {
		if rest, found := strings.CutPrefix(method, word); found && (rest == "" || unicode.IsUpper([]rune(rest)[0])) {
			return true
		}
	}
	return false
}

// TimedOut indicates an RPC call exceeded its wait timeout.
type TimedOut struct {
	Procedure string
	Wait      time.Duration
	Changes   bool
}

func (t *TimedOut) Error() string {
	return t.Said() + " If this persists, check the server logs."
}

// Said returns the timeout summary sentence, warning about side effects if Changes is true.
func (t *TimedOut) Said() string {
	said := Title(t.Procedure) + " timed out after " + strs.Span(t.Wait)
	if t.Changes {
		return said + ". Check whether the change took effect before retrying."
	}
	return said + "."
}

// Silent indicates a stream produced no data during its idle window and failed its health probe.
type Silent struct {
	Procedure string
	Wait      time.Duration
}

func (s *Silent) Error() string {
	return Title(s.Procedure) + " was idle for " + strs.Span(s.Wait) + ". The server did not respond. Reconnecting."
}

// long lists RPC procedures that run without a client timeout, built on first use.
var long = sync.OnceValue(func() map[string]bool {
	out := map[string]bool{}
	for service, methods := range map[string][]string{
		"backup.v1.BackupService":                       {"Snapshot"},
		"botdesktop.v1.DesktopService":                  {"Start"},
		"debug.v1.DebugService":                         {"Collect", "Share"},
		"extensions.v1.ExtensionService":                {"Inspect", "Update", "Install", "CheckUpdates", "Restart", "InstallPack", "Validate"},
		"migrate.v1.MigrateService":                     {"Clean"},
		"peers.v1.PeersService":                         {"Command"},
		"plugins.agent.v1.AgentService":                 {"Finalize", "Observe", "OneShot"},
		"plugins.bots.v1.BotsService":                   {"Send", "Command"},
		"plugins.checkpoints.v1.CheckpointService":      {"Restore"},
		"plugins.codexappserver.v1.CodexAppService":     {"Install", "SignIn"},
		"plugins.design.v1.DesignService":               {"Engine", "Command"},
		"plugins.diskcleanup.v1.DiskCleanupService":     {"Run", "Command"},
		"plugins.googlemeet.v1.MeetService":             {"Join", "SignIn", "Command"},
		"plugins.hooks.v1.HooksService":                 {"Test", "Check", "TestFolder"},
		"plugins.llamacpp.v1.LocalModelsService":        {"Install", "Download", "Check", "Load", "Start"},
		"plugins.mcp.v1.McpService":                     {"Probe", "GitInstall", "Reload", "Retry", "CallTool", "Bridge"},
		"plugins.nemorelay.v1.NemoRelayService":         {"Restart"},
		"plugins.onepassword.v1.OnePasswordService":     {"Setup"},
		"plugins.pet.v1.PetService":                     {"Install", "Refetch", "Hatch"},
		"plugins.rooms.v1.RoomsService":                 {"Upload", "Download", "Command"},
		"plugins.skills.v1.SkillsService":               {"Check", "Tap", "Repair"},
		"plugins.teamspipeline.v1.TeamsPipelineService": {"Run", "Command"},
		"plugins.worktrees.v1.WorktreeService":          {"Audit", "Prune", "Restore", "Create", "Recreate"},
		"profile.v1.ProfileService":                     {"Export", "Import", "Plan", "Install", "Update"},
		"runner.v1.RunnerService":                       {"Wait"},
		"security.v1.SecurityService":                   {"Audit", "Repair"},
		"sessions.v1.SessionService":                    {"Export", "Import", "Adopt", "Prune", "Archive", "RepairPrompts", "Insights"},
		"speech.v1.SpeechService":                       {"Transcribe"},
		"status.v1.StatusService":                       {"Report"},
		"trajectories.v1.TrajectoriesService":           {"Upload"},
		"update.v1.UpdateService":                       {"Settle", "Command"},
		"vault.v1.VaultService":                         {"Unlock"},
	} {
		for _, method := range methods {
			out["/icebath."+service+"/"+method] = true
		}
	}
	for _, procedure := range []string{
		agentv1connect.AgentServiceCommandProcedure,
		agentv1connect.AgentServiceCallProcedure,
		extensionsv1connect.ExtensionServiceUpdateAllProcedure,
		extensionsv1connect.ExtensionServiceShowPackProcedure,
		extensionsv1connect.ExtensionServiceRemovePackProcedure,
		extensionsv1connect.ExtensionServiceRefreshSignInProcedure,
		setupv1connect.SetupServiceApplyBlankProcedure,
		setupv1connect.SetupServiceResetProcedure,
	} {
		out[procedure] = true
	}
	return out
})
