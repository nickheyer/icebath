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

	"github.com/nickheyer/icebath/v2/internal/config"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the file /init writes has to meet, as the model is told it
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

// How the turn message of /init starts, and the line the user's notes follow
const (
	initMark  = "[/init] The user wants you to "
	initNotes = "\nUSER NOTES: honor these while authoring (they override the defaults above where they conflict):\n"
)

// Names an existing AGENTS.md may have, which /init updates rather than writes again. And the one it writes when there is none
var (
	agentsFiles = []string{"AGENTS.md", "agents.md"}
	agentsFile  = "AGENTS.md"
)

// What /init found of the folder: the file it writes or updates, the text of that file when it is there, and the other instruction
// files the folder holds by the names a user reads
type initFinding struct {
	target   string
	existing *string
	others   []string
	// The AGENTS.md is there but leads outside the project or to a file the tools may not read, so /init leaves it alone
	refused bool
}

// The instruction files of the folder: AGENTS.md or agents.md to update, otherwise AGENTS.md to write, and every other file of the one list
// the prompt reads that the folder holds
func (a *Agent) initFind(settings *config.Config, folder string) initFinding {
	found := initFinding{target: filepath.Join(folder, agentsFile)}
	for _, name := range agentsFiles {
		path := filepath.Join(folder, name)
		// A link whose target is gone counts too, so /init never has the model write through one that leads outside the project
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
			// The file written is the AGENTS.md, whatever case the name has where names are the same in any case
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

// The turn message of /init: the file to generate, or to update with the merge discipline when one is there with its text, the other
// instruction files the folder holds to read and leave as they are, the quality bar, then the user's notes
func initPrompt(folder string, found initFinding, notes string) string {
	notes = strings.TrimSpace(notes)
	update := found.existing != nil
	verb, write := "generate an", "."
	if update {
		verb, write = "UPDATE the existing", " — but this is an UPDATE, so follow the merge discipline below."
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
				other += " Note that Icebath loads " + name + " in this folder in place of AGENTS.md, so tell the user so in your summary."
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

// The command as the user typed it of a turn message of /init, which the queue and the transcript show in its place. false for any other
// text
func initTyped(text string) (string, bool) {
	if !strings.HasPrefix(text, initMark) || !strings.Contains(text, initQualityBar) {
		return "", false
	}
	_, notes, _ := strings.Cut(text, initQualityBar+"\n"+initNotes)
	return strings.TrimSpace("/init " + strings.TrimSpace(notes)), true
}

// Runs the turn of /init: the agent studies the folder the session works in and writes its AGENTS.md, or updates the one there, the
// notes the user gave honored. Once the turn ends the session's prompt is built again, so the instructions written are what it reads
// from its next message on. The transcript, the queue and the title show the command as typed, the model alone reads the rules of the turn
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
		return "", errors.New("This session's folder is gone, so /init has no project to study. Start a session in the project's folder.")
	}
	folder, _ = filepath.Abs(folder)
	found := a.initFind(a.settings(r), folder)
	if found.refused {
		return "", errors.New(filepath.Base(found.target) + " in this folder leads outside the project or to a file the tools may not read, so " +
			"/init leaves it alone. Replace it with a file inside the project and run /init again.")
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

// What hears of the turn of a message of /init, a message queued again after a restart among them: once it ends, however it ends, the
// session's prompt is built again on its next turn, so the instruction file written is read. nil for any other message
func (a *Agent) initTurn(r *run, text string) *ticket {
	if _, ok := initTyped(text); !ok {
		return nil
	}
	turn := newTicket()
	turn.told = func(turnEnd) {
		// Told under the run's lock, so the store is written in the background: the refresh only marks the prompt to be built again
		refresh := func() {
			store, err := a.store()
			if err == nil {
				_, _, err = store.RefreshPrompts(context.WithoutCancel(a.ctx), r.sessionID())
			}
			if err != nil {
				log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not have the session read its new instruction file")
			}
		}
		a.outside(refresh)
	}
	return turn
}
