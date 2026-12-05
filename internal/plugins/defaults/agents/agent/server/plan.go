package server

import (
	"context"
	"path"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Plan mode turn wording: the rules of the turn, then the task or the ask to infer it, then how a good plan is written
const planCraft = "Write the plan for an implementer with zero context for the codebase and\n" +
	"questionable taste. A good plan makes implementation obvious. If someone has\n" +
	"to guess, the plan is incomplete.\n" +
	"\n" +
	"Structure (include the sections that are relevant):\n" +
	"- Goal: one sentence.\n" +
	"- Current context and assumptions.\n" +
	"- Architecture or proposed approach: two or three sentences.\n" +
	"- Step-by-step tasks. Each task is bite-sized (two to five minutes of focused work),\n" +
	"  names exact file paths (`src/models/user.py`, not \"the model file\"),\n" +
	"  includes complete copy-pasteable code for every code change, and exact\n" +
	"  commands with expected output for verification.\n" +
	"- Tests and validation: for code tasks, follow the TDD cycle per task. Write\n" +
	"  the failing test, run it to verify failure, implement minimally, run to\n" +
	"  verify pass, commit.\n" +
	"- Risks, tradeoffs, and open questions.\n" +
	"\n" +
	"Principles: DRY, YAGNI, TDD, frequent commits. Avoid vague tasks (\"add\n" +
	"authentication\"), incomplete code (\"add validation here\"), and unverifiable\n" +
	"steps (\"test it works\"). Give the exact command and its expected output instead.\n" +
	"\n" +
	"Interaction style:\n" +
	"- If the request is clear enough, write the plan directly.\n" +
	"- If it is genuinely underspecified, ask a brief clarifying question instead\n" +
	"  of guessing.\n" +
	"- After saving the plan, reply briefly with what you planned and the saved\n" +
	"  path, and offer to execute it (for example with subagents), but do not\n" +
	"  start executing in this turn.\n"

// Name of a plan's file inside the plans folder
const planFile = "YYYY-MM-DD_HHMMSS-<slug>.md"

// Rules of a planning turn, the plan saved at the path on the place the session's commands run
func planRules(target, where string) string {
	return "For this turn, you are in PLAN MODE: planning only.\n" +
		"\n" +
		"- Do not implement code.\n" +
		"- Do not edit project files except the plan markdown file itself.\n" +
		"- Do not run mutating terminal commands, commit, push, or perform external\n" +
		"  actions.\n" +
		"- You may inspect the repo or other context with read-only commands and tools\n" +
		"  when needed.\n" +
		"- Your deliverable is a markdown plan saved as `" + target + "` on\n" +
		"  " + where + ", where your commands and file tools work. Create the folder if\n" +
		"  it is missing. If the runtime provides a specific target path, use that exact\n" +
		"  path instead.\n"
}

// Where a planning turn saves its plan, as the session's commands see it: the plans folder of the profile, at the place the backend they
// run on sees the profile's folder, and that place in words
func (a *Agent) planTarget(settings *config.Config) (string, string) {
	local := filepath.Join(settings.ProfileDir(settings.Profile()), "plans", planFile)
	if a.terminal == nil {
		return local, "this computer"
	}
	backend, err := a.terminal.Configured(settings)
	switch {
	case err != nil:
		return local, "this computer"
	case (backend.Container || backend.Remote) && backend.Home != "":
		return path.Join(backend.Home, "plans", planFile), backend.Where
	}
	return local, backend.Where
}

// How the turn message of /plan starts, and the line its task follows
const (
	planMark = "[/plan: plan mode]\n\n"
	planTask = "\nTask to plan:\n"
)

// Turn message of /plan: the plan mode rules with the task, or with the ask to infer it from the session when none is given
func planPrompt(task, target, where string) string {
	block := "\nNo explicit task was given with /plan. Infer the task from the current conversation context (the thing we have been discussing " +
		"or working toward). If the conversation does not imply a task, ask a brief clarifying question.\n"
	if task != "" {
		block = planTask + task + "\n"
	}
	return planMark + planRules(target, where) + block + "\n" + planCraft
}

// The command as the user typed it of a turn message of /plan, which the queue and the transcript show in its place. false for any other
// text
func planTyped(text string) (string, bool) {
	body, ok := strings.CutPrefix(text, planMark)
	if !ok || !strings.HasSuffix(body, "\n"+planCraft) {
		return "", false
	}
	_, task, _ := strings.Cut(strings.TrimSuffix(body, "\n"+planCraft), planTask)
	return strings.TrimSpace("/plan " + strings.TrimSpace(task)), true
}

// Runs a planning turn: the agent writes a markdown plan of the task, or of what the session is working toward, and does nothing else.
// The transcript, the queue and the title show the command as typed, the model alone reads the rules of the turn
func (a *Agent) Plan(ctx context.Context, id, task string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	task = strings.TrimSpace(task)
	note := "Planning from this session's context..."
	if task != "" {
		note = "Planning: " + strs.Line(task)
	}
	target, where := a.planTarget(a.settings(r))
	return a.enqueue(ctx, id, queued{text: planPrompt(task, target, where), display: strings.TrimSpace("/plan " + task)}, note, note)
}
