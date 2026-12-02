// How long a window waits on each call it makes of its server: a call answered at once is given up once the wait set passed, a call long
// by its nature is waited on as long as it takes, and a stream stays open while it keeps coming or its server still answers when asked
package calls

import (
	"strings"
	"time"
	"unicode"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kinds of call by how long a window waits on them
type Class int

const (
	// A call answered at once, given up once the wait set passed
	Prompt Class = iota
	// A call long by its nature, such as an install, a download or a backup, waited on as long as it takes
	Long
	// A stream, open as long as it keeps coming: once it sent nothing for the wait set its server is asked whether it still answers, and
	// the stream is let go when it does not
	Stream
)

// Least wait a call is given, a shorter wait set counting as this; none set waits as long as it takes
const Least = 5 * time.Second

// How long a window offers to ask a call again once its server did not answer it in time, before the call is given up
const Offered = 30 * time.Second

// Class of the call of the procedure, a stream or not as the call is opened
func Of(procedure string, stream bool) Class {
	switch {
	case stream:
		return Stream
	case long[procedure]:
		return Long
	}
	return Prompt
}

// The wait set as a call takes it: none for none, else at least Least
func Waited(wait time.Duration) time.Duration {
	if wait <= 0 {
		return 0
	}
	return max(wait, Least)
}

// How long a call of the class is given before it is given up, under the wait set; none for a call that is not given up
func Deadline(class Class, wait time.Duration) time.Duration {
	if class != Prompt {
		return 0
	}
	return Waited(wait)
}

// How long a call of the class may send nothing before its server is asked whether it still answers, under the wait set; none for a call
// that is never asked after
func Quiet(class Class, wait time.Duration) time.Duration {
	if class != Stream {
		return 0
	}
	return Waited(wait)
}

// The call of the procedure in words, the service and then what it does, such as Session list for /icebath.sessions.v1.SessionService/List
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

// A name written in parts that each begin with a capital, such as LocalModels, as words: Local models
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

// Words a procedure's method begins with that only read: a call of one changes nothing, so asking it again does no harm
var reads = []string{"List", "Get", "Show", "Status", "Read", "Search", "Overview", "Catalog", "Info", "Describe", "Resolve", "Files",
	"Measures", "Events", "Preview", "Diff", "Health", "Stats", "Specs", "Models", "Usage", "Limits", "History", "Receipt", "Contents",
	"Archives", "Snapshots", "Checks", "Lost", "Notices", "Importers", "Importable", "Index", "Sheet", "Roster", "Messages", "Outputs",
	"Output", "Notes", "Blueprints", "Catalogs", "Incidents", "Boards", "Tasks", "Task", "Jobs", "Job", "Servers", "Which",
	"Capabilities", "State", "Log", "Peers", "Work", "Replica", "Methods", "Accounts", "Devices", "Deliveries", "Attempts", "Targets",
	"Services", "Taps", "Bundles", "Modified", "Value", "Report", "Dump", "Insights", "Packs", "Widgets", "Skins", "Prefixes", "Complete",
	"Microphones", "Voice", "Size", "Channels", "Updates", "Env", "Imports", "Trees", "Goals", "Subagents", "Tail", "Chats", "Installed",
	"Hatches", "Drawn", "Quote", "Changes", "Sources", "Thumbnail", "Player", "Calls", "Transcript", "Signed", "Pending", "Plan"}

// Whether a call of the procedure may be asked again with no harm: its service says it changes nothing or changes nothing more for being
// asked twice (the idempotency of its method, given as the level connect carries), else the name of its method begins with a word that
// only reads. Any other call may have changed something before its answer was lost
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

// A call its server did not answer within the wait set. One that may change something may have been done on the server already
type TimedOut struct {
	Procedure string
	Wait      time.Duration
	Changes   bool
}

func (t *TimedOut) Error() string {
	return t.Said() + " Try again, and if it keeps happening, the logs of the server say why."
}

// What went unanswered in a sentence, and that it may have been done already where it changes something
func (t *TimedOut) Said() string {
	said := "icebath did not answer " + Title(t.Procedure) + " within " + strs.Span(t.Wait)
	if t.Changes {
		return said + ", and it may have been done already."
	}
	return said + "."
}

// A stream that sent nothing for the wait set, whose server then did not answer either
type Silent struct {
	Procedure string
	Wait      time.Duration
}

func (s *Silent) Error() string {
	return "icebath sent nothing on " + Title(s.Procedure) + " for " + strs.Span(s.Wait) + " and did not answer when asked, so it is " +
		"connected again."
}

// Procedures of the services long by their nature, which wait as long as they take: they install, download, upload, build, run what a
// person or the agent made, import or export, audit or wait on another party. Each service by its name under icebath., then its methods
var long = func() map[string]bool {
	out := map[string]bool{}
	for service, methods := range map[string][]string{
		"backup.v1.BackupService":                       {"Snapshot"},
		"botdesktop.v1.DesktopService":                  {"Start"},
		"debug.v1.DebugService":                         {"Collect", "Share"},
		"extensions.v1.ExtensionService":                {"Inspect", "Update", "Install", "CheckUpdates", "Restart", "InstallPack", "Validate"},
		"migrate.v1.MigrateService":                     {"Clean"},
		"peers.v1.PeersService":                         {"Command"},
		"plugins.agent.v1.AgentService":                 {"Finalize", "Observe"},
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
		"profile.v1.ProfileService":                     {"MigrateIdentity", "Export", "Import", "Plan", "Install", "Update"},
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
	return out
}()
