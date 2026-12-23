package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentprompt "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// initQualityBar defines the quality criteria included in the /init prompt.
const initQualityBar = `Quality bar for the file you write (this is what separates a useful AGENTS.md
from noise):
- CONCISE: target under 100 lines. Agents load this file every session, and every
  line costs context. No essays, no marketing prose, no filler.
- Commands must be EXACT invocations you verified from the repo (package.json
  scripts, Makefile targets, pyproject/tox/CI config, existing docs). Write
  ` + "`npm run test:unit`" + ` or ` + "`scripts/run_tests.sh tests/foo`" + `, never "run the
  tests". NEVER invent a command you didn't see evidence for.
- No generic advice. "Write tests for new code" and "follow best practices"
  are banned. If a line would apply to any repo, cut it.
- Conventions must be OBSERVED, not assumed: naming patterns, module layout,
  error-handling style, commit-message format. Only what the code actually
  shows.
- Include pitfalls that would genuinely trip up a newcomer or an agent
  (required env vars, generated files not to hand-edit, slow test suites,
  ports already in use), if you found any. Skip the section if you found none.
- Markdown structure: a short title + one-paragraph overview, then focused
  sections (e.g. "Dev environment", "Build & test", "Conventions",
  "Pitfalls"). Flat and scannable. No deep nesting.`

// Markers used to detect and parse /init prompts in transcripts.
const (
	initMark  = "[/init] The user wants you to "
	initNotes = "\nUSER NOTES: honor these while authoring (they override the defaults above where they conflict):\n"
)

// Candidate instruction filenames that /init updates if present, and the default filename to create.
var (
	agentsFiles = []string{"AGENTS.md", "agents.md"}
	agentsFile  = "AGENTS.md"
)

// initFinding describes existing instruction files discovered in the target directory.
type initFinding struct {
	target   string
	existing *string
	others   []string
	// Target exists but resolves outside the project or is unreadable by tools, so /init skips it.
	refused bool
}

// initFind inspects folder for AGENTS.md (or agents.md) and other known instruction files.
func (a *Agent) initFind(settings *config.Config, folder string) initFinding {
	found := initFinding{target: filepath.Join(folder, agentsFile)}
	for _, name := range agentsFiles {
		path := filepath.Join(folder, name)
		// Check symlinks (even dangling ones) so /init never writes through a link outside the project.
		if !fsx.Lexists(path) {
			continue
		}
		target, ok := agentprompt.Admitted(settings, a.tools, folder, path)
		if !ok {
			found.target, found.refused = path, true
			break
		}
		if data, err := os.ReadFile(target); err == nil {
			text := strings.ToValidUTF8(strings.TrimPrefix(string(data), "\xef\xbb\xbf"), "\xef\xbf\xbd")
			found.target, found.existing = path, &text
			break
		}
	}
	for _, names := range agentprompt.InstructionFiles {
		for _, name := range names {
			// Skip AGENTS.md regardless of filename casing on case-insensitive filesystems.
			if !slices.Contains(agentsFiles, name) && fsx.IsFile(filepath.Join(folder, name)) {
				found.others = append(found.others, filepath.ToSlash(name))
			}
		}
	}
	rules := agentprompt.CursorRuleFiles(folder)
	for _, rule := range rules {
		found.others = append(found.others, ".cursor/rules/"+filepath.Base(rule))
	}
	return found
}

// initPrompt builds the /init instruction prompt for folder using found and optional user notes.
func initPrompt(folder string, found initFinding, notes string) string {
	notes = strings.TrimSpace(notes)
	update := found.existing != nil
	verb, write := "generate an", "."
	if update {
		verb, write = "UPDATE the existing", ", but this is an UPDATE, so follow the merge discipline below."
	}
	parts := []string{
		initMark + verb + " AGENTS.md project-instructions file for the project at: " + folder + "\n",
		"AGENTS.md is the instruction file coding agents (Icebath included) load as project context every session. It should teach an agent " +
			"how to work in THIS repo: what the project is, how to set up, the exact build/test/lint commands, the conventions the code actually " +
			"follows, and the pitfalls that waste time.\n",
		"Do this:\n" +
			"1. Inspect the project with your read-only tools (`read_file`, `search_files`). Start with manifests and toolchain files " +
			"(package.json, pyproject.toml, Cargo.toml, go.mod, Makefile, CI workflow configs, lockfiles), then the directory layout, existing " +
			"README/docs, and test/lint configuration. Learn the real commands, don't guess them.\n" +
			"2. Write the file to " + found.target + " with `write_file`" + write + "\n" +
			"3. Confirm to the user the exact path you wrote and summarize in one or two lines what the file covers.\n",
	}
	if update {
		parts = append(parts, "MERGE DISCIPLINE: an AGENTS.md already exists (its current content is below). Do NOT overwrite or regenerate "+
			"it from scratch. Preserve the user's existing content (their wording, their sections, their rules) and merge in only what is "+
			"missing or verifiably stale (e.g. a command that no longer exists in the repo). When existing content conflicts with your "+
			"observations, prefer minimal surgical edits over rewrites, and keep the user's intent. The result must still meet the quality bar.\n\n"+
			"CURRENT AGENTS.md CONTENT:\n"+
			"<<<EXISTING_AGENTS_MD\n"+
			*found.existing+"\n"+
			"EXISTING_AGENTS_MD\n")
	}
	if len(found.others) > 0 {
		other := "OTHER INSTRUCTION FILES: this project already has instructions for agents in " + strs.And(found.others) + ". Read them " +
			"first: carry into AGENTS.md everything that applies to any agent working in this repo (commands, conventions, pitfalls), so AGENTS.md is " +
			"self-contained, and never contradict them. Do NOT edit, move or delete those files. Their tools still read them."
		for _, name := range found.others {
			if slices.Contains(agentprompt.InstructionFiles[0], name) || name == "AGENTS.override.md" {
				other += " Note that Icebath loads " + name + " in this folder instead of AGENTS.md, so mention this in your summary."
				break
			}
		}
		parts = append(parts, other+"\n")
	}
	parts = append(parts, initQualityBar)
	if notes != "" {
		parts = append(parts, initNotes+notes)
	}
	return strings.Join(parts, "\n")
}

// initTyped extracts the /init command text from a generated prompt, or returns false.
func initTyped(text string) (string, bool) {
	if !strings.HasPrefix(text, initMark) || !strings.Contains(text, initQualityBar) {
		return "", false
	}
	_, notes, _ := strings.Cut(text, initQualityBar+"\n"+initNotes)
	return strings.TrimSpace("/init " + strings.TrimSpace(notes)), true
}

// Init queues a /init turn to generate or update AGENTS.md in the session directory and marks prompts for refresh when the turn ends.
func (a *Agent) Init(ctx context.Context, id, notes string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	store, err := a.store()
	if err != nil {
		return "", err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return "", err
	}
	folder := session.GetDirectory()
	if folder == "" || !fsx.IsDir(folder) {
		return "", errors.New("This session's directory no longer exists, so /init has no project to inspect. Start a session in the project directory.")
	}
	folder, _ = filepath.Abs(folder)
	found := a.initFind(a.settings(r), folder)
	if found.refused {
		return "", errors.New(filepath.Base(found.target) + " in this directory points outside the project or to an unreadable file, so " +
			"/init skipped it. Replace it with a file inside the project and run /init again.")
	}
	verb := "Generating"
	if found.existing != nil {
		verb = "Updating"
	}
	note := verb + " " + filepath.Base(found.target) + " from a project scan..."
	later := fmt.Sprintf("%s %s once the current reply finishes.", verb, filepath.Base(found.target))
	text := initPrompt(folder, found, notes)
	return a.enqueue(ctx, id, queued{text: text, display: strings.TrimSpace("/init " + strings.TrimSpace(notes)), ticket: a.initTurn(r, text)},
		note, later)
}

// initTurn returns a ticket that marks session prompts for refresh after a /init turn finishes, or nil for other messages.
func (a *Agent) initTurn(r *run, text string) *ticket {
	if _, ok := initTyped(text); !ok {
		return nil
	}
	turn := newTicket()
	turn.told = func(turnEnd) {
		// Run refresh outside the run lock because it only marks prompts stale.
		refresh := func() {
			store, err := a.store()
			if err == nil {
				_, _, err = store.RefreshPrompts(context.WithoutCancel(a.ctx), r.sessionID())
			}
			if err != nil {
				log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to refresh session prompts after /init")
			}
		}
		a.outside(refresh)
	}
	return turn
}
