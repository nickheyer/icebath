package tools

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	verifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/nudges"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/recipes"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

const (
	// Changed paths the nudge names, and characters of the newest check's output it quotes
	pathsShown   = 8
	summaryShown = 1200
	// Characters of a check that did not count the nudge quotes
	hiddenShown = 200
)

// How to verify, added to the nudge unless tools.verify.guidance turns it off
const Guidance = "[Coding] Before you run tests/linters or call this done: if this is creative UI/visual work, hold off on tests and linters until " +
	"the user says they like the result or you're about to commit. And before every commit, clean your work: keep it KISS/DRY, match the " +
	"surrounding code style, and be elitist, shorthand, clever, concise, efficient, and elegant."

const hiddenWarning = " Your last check run (`%s`) did not count: the shell could not tell the check's own exit status apart from the commands " +
	"around it. Run the check directly. If you pipe it, keep the check as the first command in the pipeline. The terminal already truncates long " +
	"output and spills the rest to a file."

// Characters most a project's own check words may run to
const wordsShown = 2000

// The instruction the agent is told, the project's own words over the user's over the built-in ones
func worded(cfg *config.Config, root, builtIn string) string {
	project := ""
	if data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(verifyconfig.ProjectWords))); err == nil {
		project = contexts.Elide(strings.TrimSpace(string(data)), wordsShown)
	}
	return nudges.Words(project, cfg.GetString(verifyconfig.Words), builtIn)
}

// Folders of the changed paths, each once in order: a folder itself, otherwise a file's parent
func folders(paths []string) []string {
	var out []string
	for _, path := range paths {
		if path == "" {
			continue
		}
		dir := fsx.Written(path)
		if !fsx.IsDir(dir) {
			dir = filepath.Dir(dir)
		}
		if !slices.Contains(out, dir) {
			out = append(out, dir)
		}
	}
	return out
}

// State and project of the first changed workspace that lacks passing evidence, otherwise of the first workspace found
func (l *Ledger) snapshot(ctx context.Context, cfg *config.Config, session string, paths []string) (*status, *tools.Project, error) {
	var first *status
	var firstProject *tools.Project
	for _, dir := range folders(paths) {
		project, ok := tools.ProjectOf(dir)
		if !ok {
			continue
		}
		st, err := l.status(ctx, cfg, session, dir)
		if err != nil {
			return nil, nil, err
		}
		if first == nil {
			first, firstProject = &st, &project
		}
		if st.State != "passed" {
			return &st, &project, nil
		}
	}
	return first, firstProject, nil
}

// Whether verify can run the workspace: it saves a manifest, or its files make a recipe that starts the app
func runnable(root string) bool {
	if fsx.IsFile(recipes.ManifestPath(root)) {
		return true
	}
	recipe, err := recipes.Detect(root)
	return err == nil && recipe != nil && recipe.Start != ""
}

// The state with the newest check and the end of its output
func detail(st *status) string {
	if st.Event == nil {
		return st.State
	}
	parts := []string{st.State}
	if command := cmp.Or(st.Event.Canonical, st.Event.Command); command != "" {
		parts = append(parts, "last command `"+command+"`")
	}
	if summary := strings.TrimSpace(st.Event.Summary); summary != "" {
		parts = append(parts, "last output:\n"+contexts.Elide(summary, summaryShown))
	}
	return strings.Join(parts, "\n")
}

// Changed paths as a list, the rest counted
func listed(paths []string) string {
	var lines []string
	for _, path := range paths[:min(len(paths), pathsShown)] {
		lines = append(lines, "- `"+path+"`")
	}
	if len(paths) > pathsShown {
		lines = append(lines, fmt.Sprintf("- ... and %d more", len(paths)-pathsShown))
	}
	return strings.Join(lines, "\n")
}

// Message sending the agent back to check the code it changed in the turn while its workspace has no fresh passing evidence, pointing at
// verify_project when the session is offered it. Empty when the changes are prose alone, lie in no project or were checked
func (l *Ledger) nudge(ctx context.Context, cfg *config.Config, session string, changed []string, offered bool) (string, error) {
	paths := nudges.Due(changed, cfg.GetStringSlice(verifyconfig.Kinds))
	if len(paths) == 0 {
		return "", nil
	}
	st, project, err := l.snapshot(ctx, cfg, session, paths)
	if err != nil || project == nil || st.State == "passed" {
		return "", err
	}
	since := ""
	if st.Event != nil {
		since = st.Event.Created
	}
	warning := ""
	if command := l.hidden(st.Session, st.Root, since); command != "" {
		warning = fmt.Sprintf(hiddenWarning, contexts.Elide(command, hiddenShown))
	}
	var commands []string
	for _, command := range project.Verify {
		if command = strings.TrimSpace(command); command != "" {
			commands = append(commands, command)
		}
	}
	recipe := offered && runnable(project.Root)
	var instruction string
	switch {
	case len(commands) > 0:
		var quoted []string
		for _, command := range commands[:min(len(commands), 3)] {
			quoted = append(quoted, "`"+command+"`")
		}
		more := ""
		if len(commands) > 3 {
			more = ", ..."
		}
		instruction = "Run the relevant verification command now (" + strings.Join(quoted, ", ") + more + "), read any failure, repair the code, and " +
			"summarize what passed."
		if recipe {
			instruction += " For a full check that also starts the app and waits for it to answer, prefer the verify_project tool. A passing " +
				"run records verification evidence for this workspace."
		}
	case recipe:
		instruction = "No canonical test, lint or build command was detected, but the project has a runnable verification recipe. Call the " +
			"verify_project tool, which builds, tests, starts the app and waits for it to answer. A passing run records verification evidence for " +
			"this workspace. Read any failure, repair the code, and summarize what passed."
	default:
		instruction = "No canonical test/lint/build command was detected. Create a focused temporary verification script under `" + fsx.Written(l.temps(cfg, session)[0]) +
			"` using an OS-safe `tempfile` path with a `icebath-verify-` filename prefix, run it against the changed behavior, clean it up when " +
			"possible, and summarize it explicitly as ad-hoc verification rather than suite green."
	}
	addendum := ""
	if cfg.GetBool(verifyconfig.Guidance) {
		addendum = "\n\n" + Guidance
	}
	// The project's own words, otherwise the user's, stand in for the built-in instruction
	instruction = worded(cfg, project.Root, instruction)
	return "[System: You edited code in this turn, but the workspace does not have fresh passing verification evidence yet.\n\n" +
		"Verification status: " + detail(st) + "\n\n" +
		"Changed paths:\n" + listed(paths) + "\n\n" +
		instruction + warning + " If verification is not possible, explain the concrete blocker instead of claiming the work is fully verified." +
		addendum + "]", nil
}
