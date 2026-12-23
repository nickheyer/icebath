package slash

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	verifyserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/server"
	verifytools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/tools"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	verifyv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/verify/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage lists what /verify takes.
const usage = "[@profile] [status | <folder>] [bootstrap|build|test|start ...] [--detect] [--save] [--skip-start] [--port <n>] " +
	"[--limit <seconds>] [--wait <seconds>]"

// guide describes /verify.
const guide = "**/verify** builds, tests and starts the project in a folder on the server's computer, and reports each step.\n\n" +
	"- bare: every step in the session's folder\n" +
	"- `<folder>`: the project in that folder, relative to the session's folder\n" +
	"- `bootstrap`, `build`, `test`, `start`: only the steps named, in that order\n" +
	"- `--detect`: show the recipe it would run without running it, and `--save` saves the recipe to .icebath/environment.json\n" +
	"- `--skip-start` leaves the app unstarted, `--port <n>` polls another port for the started app\n" +
	"- `--limit <seconds>` limits each command, and `--wait <seconds>` limits the wait for the app to answer\n" +
	"- `status [<folder>]`: what the last check of the folder found, without running anything\n\n" +
	"Each command runs through the approvals of the session. Only a client on the server's computer runs /verify. Start with @profile " +
	"to use another profile's settings."

type commands struct {
	verbs *verifyserver.Verbs
}

// Register adds /verify to registry. verbs are what VerifyService does, which /verify does too.
func Register(registry *slash.Registry, verbs *verifyserver.Verbs) {
	c := commands{verbs: verbs}
	registry.Register(slash.Commands{{Name: "verify", Usage: usage, Help: "Build, test and start the project in this folder",
		LocalOnly: true, Sessionless: true, ReadOnly: true, UiAction: slash.OpenView("verify"), Run: c.run}})
}

// run answers /verify: it verifies the project of a folder, or tells what the last check of a folder found.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	cfg, rest := call.Config, strings.TrimSpace(call.Argument)
	if named, after := profile.Split(rest); named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, rest = reached, strings.TrimSpace(after)
	}
	words, err := strs.Chat(rest)
	if err != nil {
		return slash.Answered("", slash.Wrong("verify", usage, err.Error()))
	}
	if len(words) > 0 && slash.Helping(words[0].Text) {
		return guide, nil
	}
	given, err := slash.Parse("verify", "", usage, slash.Options{Flags: "detect save skip-start", Values: "port limit wait"}, rest, words)
	if err != nil {
		return slash.Answered("", err)
	}
	return slash.Answered(c.verify(ctx, cfg, call, given))
}

// verify does what the words and options given say.
func (c commands) verify(ctx context.Context, cfg *config.Config, call *slash.Call, given slash.Given) (string, error) {
	args := given.Words
	if len(args) > 0 && strings.EqualFold(args[0], "status") {
		if len(args) > 2 {
			return "", given.Wrong("/verify status takes at most one folder.")
		}
		folder := call.Cwd
		if len(args) == 2 {
			folder = located(call, args[1])
		}
		if folder == "" && call.SessionID == "" {
			return "", given.Wrong("Name the project folder, since there is no session folder to check.")
		}
		st, err := c.verbs.Status(ctx, cfg, &verifyv1.StatusRequest{SessionId: call.SessionID, Cwd: folder})
		if err != nil {
			return "", err
		}
		return stood(st), nil
	}
	request := &verifyv1.RunRequest{SessionId: call.SessionID, Save: given.Has("save"), DetectOnly: given.Has("detect"),
		SkipStart: given.Has("skip-start")}
	for _, word := range args {
		step := strings.ToLower(word)
		switch {
		case slices.Contains(verifytools.Steps(), step):
			if !slices.Contains(request.Phases, step) {
				request.Phases = append(request.Phases, step)
			}
		case request.GetFolder() == "":
			request.Folder = located(call, word)
		default:
			return "", given.Wrong("Name one folder, then the steps " + strs.Or(verifytools.Steps()) + ".")
		}
	}
	if request.GetFolder() == "" {
		request.Folder = call.Cwd
	}
	if request.GetFolder() == "" {
		return "", given.Wrong("Name the project folder, since there is no session folder to verify.")
	}
	for name, field := range map[string]*float64{"limit": &request.Timeout, "wait": &request.ReadyTimeout} {
		if text := given.Value(name); text != "" {
			seconds, err := strconv.ParseFloat(text, 64)
			if err != nil || seconds <= 0 {
				return "", given.Wrong("--" + name + " takes a number of seconds above 0.")
			}
			*field = seconds
		}
	}
	if text := given.Value("port"); text != "" {
		port, err := strconv.Atoi(text)
		if err != nil || port < 1 || port > 65535 {
			return "", given.Wrong("--port takes a port number from 1 to 65535.")
		}
		request.Port = int32(port)
	}
	report, err := c.verbs.Run(ctx, cfg, request, nil)
	if err != nil {
		return "", err
	}
	return reported(report, request.GetDetectOnly()), nil
}

// located resolves a folder typed in a session against the session's folder.
func located(call *slash.Call, path string) string {
	path = fsx.ExpandHome(path)
	if !filepath.IsAbs(path) && call.Cwd != "" {
		path = filepath.Join(call.Cwd, path)
	}
	return filepath.Clean(path)
}

// reported says what a verification found: the recipe, each step's outcome with the end of its output when it failed, whether the
// started app answered, and the approval notes.
func reported(report *verifyv1.Report, detected bool) string {
	recipe := report.GetRecipe()
	from := "detected"
	if recipe.GetManifest() {
		from = "from .icebath/environment.json"
	}
	lines := []string{fmt.Sprintf("**%s** (%s), %s, in %s", recipe.GetName(), recipe.GetKind(), from, report.GetRoot())}
	if detected {
		for _, step := range []struct {
			name     string
			commands []string
		}{{"bootstrap", recipe.GetBootstrap()}, {"build", recipe.GetBuild()}, {"test", recipe.GetTest()}} {
			for _, command := range step.commands {
				lines = append(lines, "- "+step.name+": `"+command+"`")
			}
		}
		if start := recipe.GetStart(); start != "" {
			lines = append(lines, fmt.Sprintf("- start: `%s`, ready when port %d answers at %s", start, recipe.GetPort(), recipe.GetReadinessPath()))
		}
		for _, evidence := range recipe.GetEvidence() {
			lines = append(lines, "  "+evidence)
		}
	}
	for _, phase := range report.GetPhases() {
		outcome := "passed"
		switch {
		case phase.GetTimedOut():
			outcome = "ran out of time"
		case !phase.GetOk() && phase.ExitCode != nil:
			outcome = "failed with exit code " + strconv.Itoa(int(phase.GetExitCode()))
		case !phase.GetOk():
			outcome = "failed"
		}
		lines = append(lines, fmt.Sprintf("- %s `%s` %s in %s.", phase.GetPhase(), phase.GetCommand(), outcome, seconds(phase.GetSeconds())))
		if tail := strings.TrimSpace(phase.GetTail()); !phase.GetOk() && tail != "" {
			lines = append(lines, "```", tail, "```")
		}
	}
	if ready := report.GetReadiness(); ready != nil {
		switch {
		case ready.GetReady() && ready.Status != nil:
			lines = append(lines, fmt.Sprintf("- The app answered %s with status %d in %s.", ready.GetUrl(), ready.GetStatus(), seconds(ready.GetSeconds())))
		case ready.GetReady():
			lines = append(lines, fmt.Sprintf("- The app answered %s in %s.", ready.GetUrl(), seconds(ready.GetSeconds())))
		default:
			lines = append(lines, "- The app did not answer at "+ready.GetUrl()+". "+strs.Full(ready.GetError()))
			if tail := strings.TrimSpace(ready.GetTail()); tail != "" {
				lines = append(lines, "```", tail, "```")
			}
		}
	}
	for _, note := range report.GetNotes() {
		lines = append(lines, "Note: "+strs.Full(note))
	}
	if saved := recipe.GetSaved(); saved != "" {
		lines = append(lines, "Saved the recipe to "+saved+".")
	}
	switch {
	case detected:
	case report.GetOk():
		lines = append(lines, "Verified.")
	default:
		lines = append(lines, "Verification failed.")
	}
	return strings.Join(lines, "\n")
}

// stood says what the last check of a workspace found.
func stood(st *verifyv1.StatusResponse) string {
	var said string
	switch st.GetStatus() {
	case "disabled":
		return "Verification tracking is off for this profile."
	case "not_applicable":
		return "That folder is not in a project workspace."
	case "unverified":
		said = "Nothing has checked " + st.GetRoot() + " yet."
	case "stale":
		said = st.GetRoot() + " changed since its last check."
	default:
		said = "The last check of " + st.GetRoot() + " " + st.GetStatus() + "."
	}
	if e := st.GetEvidence(); e != nil {
		said += fmt.Sprintf("\nLast check: `%s` (%s, %s), %s at %s.", e.GetCommand(), e.GetKind(), e.GetScope(), e.GetStatus(), e.GetCreatedAt())
		if summary := strings.TrimSpace(e.GetOutputSummary()); summary != "" {
			said += "\n" + summary
		}
	}
	if changed := st.GetChangedPaths(); len(changed) > 0 {
		said += "\nChanged since: " + strs.AndMore(changed, 10) + "."
	}
	return said
}

// seconds formats a duration in seconds for an answer.
func seconds(s float64) string {
	return strconv.FormatFloat(s, 'f', 1, 64) + "s"
}
