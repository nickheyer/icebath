package runner

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
)

// prompt builds the review instruction text and the list of allowed tool names.
func (s Scope) prompt(cfg *config.Config, focus string) (string, []string) {
	text := combinedReview
	switch s {
	case Memory:
		text = memoryReview
	case Skills:
		text = skillReview
	}
	if focus = strings.TrimSpace(focus); focus != "" {
		text += "\n\nThe user requested this review with the following focus, which takes priority over the general guidance above:\n" + focus
	}
	allowed := append(slices.Clone(skills.Tools), reading...)
	callable := "the skill tools"
	if s != Skills {
		allowed = append(allowed, "memory")
		callable = "the memory and skill tools"
	}
	var extra []string
	for _, name := range cfg.GetStringSlice(taskKey(memoryconfig.ReviewExtraTools)) {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(extra, name) && !slices.Contains(allowed, name) {
			extra = append(extra, name)
		}
	}
	slices.Sort(extra)
	text += "\n\nIn this review you can call " + callable + ", read_file, and search_files. All other tools are disabled."
	if len(extra) > 0 {
		text += " These additional tools are also enabled: " + strings.Join(extra, ", ") + "."
	}
	return text, append(allowed, extra...)
}

// Shared memory routing instructions for memory and combined reviews.
const memoryRouting = "There are two stores, and each fact goes to one of them:\n" +
	"- USER.md (the memory tool, target 'user'): who the user is: persona, preferences, communication and work style, shared personal " +
	"details, and behavioral expectations.\n" +
	"- MEMORY.md (the memory tool, target 'memory'): environment facts: tool quirks, project conventions, configuration gotchas, and key " +
	"paths and endpoints.\n\n" +
	"Never write one fact to both. Doing so fills both files toward their limits and stores facts where the next session will not look. " +
	"When the tool schema lists only one target, use that store.\n\n" +
	"Save only facts grounded in this conversation: a user message or a tool result you can cite. Never infer user traits, skill level, " +
	"role, mood, or preferences from the topic, tone, or tools used. Never turn a one-off request into a standing preference unless the " +
	"user stated it applies generally ('always', 'from now on', 'remember') or stated a lasting like or dislike ('I hate X', 'stop doing Y'). " +
	"When unsure, leave it out: an incorrect fact misleads later sessions.\n\n"

// Prompt for memory-only reviews.
const memoryReview = "Review the conversation above and decide whether anything belongs in memory.\n\n" + memoryRouting +
	"If something stands out, save it once, in the right store, with the memory tool. If nothing is worth saving, reply 'Nothing to save.' " +
	"and stop."

// Skill structure and authoring rules.
const skillShape = "A skill defines instructions for doing a class of task efficiently and correctly to this user's specifications: " +
	"the procedure, working tools and commands, step order, expected output format, and time-saving pitfalls. A later session should be able " +
	"to follow it and get the expected result on the first try. To write one well:\n" +
	"- Procedure first: list steps in order with concrete commands, tool calls, and decision points. Place each pitfall with the step it " +
	"affects.\n" +
	"- Write each pitfall as an imperative rule with a brief reason why: 'Search the tests for the symbol before widening a helper's " +
	"signature, because handwritten mocks retain the old shape and fail where you did not run them.' Do not narrate this session.\n" +
	"- Omit PR or issue numbers, dates, ticket IDs, and quoted chatter. Each rule must make sense without the incident behind it. Keep a short " +
	"quote only when it states the rule most clearly.\n" +
	"- Merge duplicate lessons into one rule. Before adding one, search the skill and its references/ directory and refine it there instead " +
	"of repeating it.\n" +
	"- Omit details already provided by the environment: project AGENTS.md files, tool descriptions, and standard session context. A skill " +
	"documents the workflow and its pitfalls, not a code map or tool parameters.\n" +
	"- Rules that always apply, such as standing user preferences, live directly in SKILL.md. Store deeper material needed only occasionally " +
	"(decision tables, recipes, domain notes) in references/, with one topic per file and never named after a date or incident. Extend an " +
	"existing references/ file before creating a new one.\n" +
	"- When a skill is wrong, fix the misleading sentence directly instead of appending a correction underneath.\n\n"

// Anti-patterns to exclude from skills.
const notSkills = "Never write these into a skill, because they become brittle rules when the environment changes:\n" +
	"- Environment-specific failures: missing programs, fresh-install errors, moved paths, unset credentials, or uninstalled packages. " +
	"The user can fix those, so they are not lasting rules.\n" +
	"- Claims that a tool or feature does not work. They harden into refusals later sessions cite long after the bug is fixed.\n" +
	"- Transient errors that resolved before the conversation ended. When a retry succeeded, record the retry rather than the failure.\n" +
	"- One-off tasks. Summarizing today's news or reviewing a single pull request is not a reusable class of work.\n" +
	"- Methods that never worked. When a session ended without a working approach, do not document failed attempts as a workflow. Reply " +
	"'Nothing to save.', or write only a method you know actually works.\n\n" +
	"When a tool failed due to configuration, document the fix (installation, setting, or environment variable) in a setup skill, never just " +
	"'this tool does not work'.\n\n"

// Priority order for choosing which skill to update.
const skillOrder = "Pick the first option that fits:\n" +
	"1. A skill loaded in this conversation via /skill-name or skill_view. If it covers the lesson, patch it regardless of author. The only " +
	"exception is a skill locked by the user on the Curator screen: skill_manage refuses it, so do not retry or recreate it under another " +
	"name; put your proposed change in your reply instead.\n" +
	"2. An existing skill for the broader task class, found with skills_list and skill_view. Patch it by adding a section, adding a pitfall, " +
	"or widening its scope.\n" +
	"3. A supporting file under an existing skill, written with skill_manage action write_file under references/, templates/, or scripts/: " +
	"references/<topic>.md for occasional depth, templates/<name> for starter files, scripts/<name> for ready-to-run scripts. Add a link " +
	"in SKILL.md.\n" +
	"4. A new skill for the task class when no existing skill covers it. Title it after the class, never after a PR, error, codename, " +
	"library, or today's specific task.\n\n" +
	"Read before writing: skill_manage rejects edits to a SKILL.md or supporting file not yet loaded with skill_view in this review " +
	"(quoted conversation text does not count). New skills and new files do not require a read. If rejected for this reason, view the skill " +
	"once and retry.\n\n"

// Prompt for skill-only reviews.
const skillReview = "Review the conversation above and update the skills. Most conversations teach at least one lesson worth keeping, so a " +
	"pass that changes nothing should be rare.\n\n" +
	"The library should contain skills for broad task classes, each with a SKILL.md of core rules and a few supporting files under " +
	"references/. Avoid creating narrow single-session skills or dumping per-session files into one skill.\n\n" +
	skillShape +
	"Any of the following is reason to update a skill:\n" +
	"- The user corrected your style, tone, format, or length, or said 'stop doing X', 'too long', 'just give me the answer', or " +
	"'remember this'. Save the preference into the task's skill so future sessions know it upfront.\n" +
	"- The user corrected your approach or step order. Document it as a step or pitfall in that skill.\n" +
	"- A useful technique, fix, workaround, or debugging approach came up.\n" +
	"- A skill used in this conversation was wrong, missed a step, or is outdated. Fix it now.\n\n" +
	skillOrder +
	"Preferences for handling a task belong in that skill's SKILL.md. Memory captures who the user is and environment state; skills capture " +
	"how to perform a class of tasks.\n\n" +
	"If two skills overlap, note that in your reply so the curator can merge them. Never delete a skill here.\n\n" +
	notSkills +
	"If the conversation went smoothly and taught nothing new, reply 'Nothing to save.' and stop. Otherwise, act."

// Prompt for combined memory and skill reviews.
const combinedReview = "Review the conversation above and update memory and skills.\n\n" +
	"Memory. " + memoryRouting +
	"Skills: how to perform a class of tasks. Most conversations teach at least one lesson worth keeping, so a pass that changes nothing " +
	"should be rare.\n\n" +
	"The library should contain skills for broad task classes, each with a SKILL.md of core rules and a few supporting files under " +
	"references/.\n\n" +
	skillShape +
	"Any of the following is reason to update a skill:\n" +
	"- The user corrected your style, tone, format, length, or approach. Save the lesson into the task's skill.\n" +
	"- A useful technique, fix, workaround, or debugging approach came up.\n" +
	"- A skill used in this conversation was wrong, missed a step, or is outdated. Fix it now.\n\n" +
	skillOrder +
	"Store each user preference in one place: in the task's skill if one applies, or in USER.md if no skill covers it. Never duplicate it " +
	"across both.\n\n" +
	"If two skills overlap, note that in your reply so the curator can merge them. Never delete a skill here.\n\n" +
	notSkills +
	"Act on whichever store has something worth saving. If neither does, reply 'Nothing to save.' and stop."
