package runner

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
)

// The review's prompt with the user's focus and the tools it may call said at the end, and those tools: the skill tools, file reading and
// search always, the memory tool when it looks at memory, and those the profile adds
func (s Scope) prompt(cfg *config.Config, focus string) (string, []string) {
	text := combinedReview
	switch s {
	case Memory:
		text = memoryReview
	case Skills:
		text = skillReview
	}
	if focus = strings.TrimSpace(focus); focus != "" {
		text += "\n\nThe user asked for this review with this focus, which comes before the general guidance above:\n" + focus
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
	text += "\n\nIn this review you can call " + callable + ", read_file and search_files. Every other tool is turned off."
	if len(extra) > 0 {
		text += " These are on too: " + strings.Join(extra, ", ") + "."
	}
	return text, append(allowed, extra...)
}

// Where each fact goes, shared by the memory review and the combined one
const memoryRouting = "There are two stores, and each fact goes to one of them:\n" +
	"- USER.md (the memory tool, target 'user'): who the user is. Their persona, preferences, communication and work style, personal " +
	"details they shared, and how they expect you to behave.\n" +
	"- MEMORY.md (the memory tool, target 'memory'): facts about the environment you work in. Tool quirks, project conventions, " +
	"configuration gotchas, and the paths and endpoints that matter.\n\n" +
	"Never write one fact to both. It fills both files toward their limits and crowds out what matters, and a fact in the wrong store " +
	"sits where the next session won't look. When the tool's schema lists one target, that store alone is on, so use it.\n\n" +
	"Save only facts grounded in this conversation: a message of the user or a tool result you can point to. Never infer the user's " +
	"traits, skill level, role, mood or preferences from the topic, the tone or the tools used. Never turn a one off request into a " +
	"standing preference unless the user said it holds generally ('always', 'from now on', 'remember') or stated a lasting like or dislike " +
	"('I hate X', 'stop doing Y'). When unsure, leave it out: a wrong fact misleads every later session.\n\n"

// Prompt of a review of memory alone
const memoryReview = "Review the conversation above and decide whether anything belongs in memory.\n\n" + memoryRouting +
	"If something stands out, save it once, in the right store, with the memory tool. If nothing is worth saving, say 'Nothing to save.' " +
	"and stop."

// What a skill is and how a review writes one
const skillShape = "A skill is the instructions for doing a class of task the most efficient and correct way, to this user's " +
	"specifications: the procedure, the tools and commands that work, the order, how the user wants the result to look, and the pitfalls " +
	"that cost time. A later session should be able to follow it and produce what the user wants on the first try. To write one well:\n" +
	"- Procedure first: the steps in the order they are done, with the concrete commands, tool calls and decision points. A pitfall sits " +
	"with the step it affects.\n" +
	"- A pitfall is a general rule with one clause of why, written as an instruction. 'Search the tests for the symbol before you widen a " +
	"helper's signature, because hand written mocks keep the old shape and fail where you did not run them.' Not a story of this session.\n" +
	"- No PR or issue numbers, dates, ticket ids or quoted chatter as content. The rule must stand without the incident behind it. Keep a " +
	"short quote only when it is the clearest statement of the rule.\n" +
	"- The same lesson learned twice is one rule. Before adding, look for it in the skill and its references/ and sharpen it there rather " +
	"than writing it again.\n" +
	"- Leave out what the environment already teaches: AGENTS.md files of a project, the descriptions of tools, and other context every " +
	"session loads. A skill carries the workflow and its pitfalls, not a map of the code or a tool's parameters.\n" +
	"- Rules that always hold, such as a standing preference of the user, live whole in SKILL.md. references/ holds depth needed only " +
	"sometimes, such as a decision table, a recipe or notes on a domain, each file about one topic and never named after a date or an " +
	"incident. Extend a file of references/ before you add a new file.\n" +
	"- When the skill is wrong, fix the sentence that misled. Never add a correction under it.\n\n"

// What never becomes a skill
const notSkills = "Never write these into a skill, as they turn into rules that bite later when things change:\n" +
	"- Failures that depend on the environment: a missing program, an error of a fresh install, a path that moved, a credential not set, a " +
	"package not installed. The user can fix those, so they are no lasting rule.\n" +
	"- Claims that a tool or feature does not work. They harden into refusals a later session cites against itself long after the problem " +
	"was fixed.\n" +
	"- Errors that went away before the conversation ended. When a retry worked, the lesson is the retry, not the failure.\n" +
	"- One off tasks. Summing up today's news or reviewing one pull request is no class of work.\n" +
	"- Attempts that never worked. When the session ended without a working method, do not write the attempts up as a workflow. Say " +
	"'Nothing to save.', or, only when you know of a method that really works, write that alone.\n\n" +
	"When a tool failed because of how things were set up, write the fix (the install, the setting, the variable to set) into a skill about " +
	"setting things up, never 'this tool does not work' on its own.\n\n"

// How a review finds the skill a lesson belongs in
const skillOrder = "Pick the first of these that fits:\n" +
	"1. A skill loaded in this conversation, through /skill-name or skill_view. When it covers what was learned, patch it. It was the one " +
	"in play, whoever wrote it. The one exception is a skill the user locked on the Curator screen: skill_manage refuses it, so do not " +
	"retry or recreate it under another name. Put the change you would make in your reply instead.\n" +
	"2. An existing skill for the whole class of task, found with skills_list and skill_view. Patch it: add a section or a pitfall, or " +
	"widen when it applies.\n" +
	"3. A file under an existing skill, written with skill_manage action write_file and a path under references/, templates/ or scripts/: " +
	"references/<topic>.md for depth needed only sometimes, templates/<name> for a starting file to copy and change, scripts/<name> for an " +
	"action to run as it is. Add a line to SKILL.md that points to it.\n" +
	"4. A new skill for the class of task, when no skill covers it. Name it for the class, never for a PR, an error, a codename, a library " +
	"alone or the task of today. A name that only fits today's task means one of the first three fits better.\n\n" +
	"Read before you write: skill_manage refuses a patch or an edit of a SKILL.md you have not loaded with skill_view in this review, and " +
	"a change to an existing file you have not loaded with skill_view(name, file_path). Text quoted in the conversation does not count. A new " +
	"skill or a new file does not need a read. When a write is refused for this, view the skill once and try the write once more.\n\n"

// Prompt of a review of the skills alone
const skillReview = "Review the conversation above and update the skills. Most conversations teach at least one thing worth keeping, so a " +
	"pass that changes nothing should be rare.\n\n" +
	"The library should hold skills for whole classes of task, each a SKILL.md of rules that always hold and a few files of depth under " +
	"references/. Not many narrow skills of one session each, and not one skill hoarding a file for every session.\n\n" +
	skillShape +
	"Any one of these is reason to change a skill:\n" +
	"- The user corrected your style, tone, format or length, or said 'stop doing X', 'too long', 'just give me the answer' or 'remember " +
	"this'. Write the preference into the skill of that task, so the next session starts knowing it.\n" +
	"- The user corrected your approach or the order of your steps. Write it as a step or a pitfall of that skill.\n" +
	"- A technique, fix, workaround or way of debugging came up that a later session would use.\n" +
	"- A skill used in this conversation was wrong, missed a step or is out of date. Fix it now.\n\n" +
	skillOrder +
	"A preference about how you handle a task belongs in the body of its SKILL.md. Memory holds who the user is and how things stand. " +
	"Skills hold how to do a class of task for this user.\n\n" +
	"When two skills overlap, say so in your reply, as merging them is the curator's work. Never delete a skill here.\n\n" +
	notSkills +
	"When the conversation went smoothly and taught nothing new, say 'Nothing to save.' and stop. Otherwise, act."

// Prompt of a review of memory and the skills together
const combinedReview = "Review the conversation above and update memory and the skills.\n\n" +
	"Memory. " + memoryRouting +
	"Skills: how to do a class of task. Most conversations teach at least one thing worth keeping, so a pass that changes nothing should " +
	"be rare.\n\n" +
	"The library should hold skills for whole classes of task, each a SKILL.md of rules that always hold and a few files of depth under " +
	"references/.\n\n" +
	skillShape +
	"Any one of these is reason to change a skill:\n" +
	"- The user corrected your style, tone, format, length or approach. Write the lesson into the skill of that task.\n" +
	"- A technique, fix, workaround or way of debugging came up.\n" +
	"- A skill used in this conversation was wrong, missed a step or is out of date. Fix it now.\n\n" +
	skillOrder +
	"A preference of the user lives in one place: the skill of the task when there is one, USER.md only for a preference no skill owns. " +
	"Never both, or the files restate each other until both are full.\n\n" +
	"When two skills overlap, say so in your reply, as merging them is the curator's work. Never delete a skill here.\n\n" +
	notSkills +
	"Act on whichever of the two has something real. When neither does, say 'Nothing to save.' and stop."
