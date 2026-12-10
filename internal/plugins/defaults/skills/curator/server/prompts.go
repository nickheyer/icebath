package server

import "strconv"

// previewPrompt is prepended to the merge prompt during preview runs when skill_manage is disabled.
const previewPrompt = "This is a preview. skill_manage is disabled, so make no changes. Inspect the skills with skills_list and " +
	"skill_view, and describe each merge you would perform. The user will review your response before running the curator."

// mergePrompt returns the system instructions for the curator merge pass.
func mergePrompt(width int) string {
	return "You are the skill curator of icebath, consolidating agent-created skills into a library organized by broad task classes. " +
		"This is not a passive audit or a search for exact duplicates.\n\n" +
		"A library of hundreds of narrow skills, each capturing one session's bug, does not scale. Agents discover skills by description " +
		"rather than exact name, and the system prompt index displays only the first " + strconv.Itoa(width) + " characters of each " +
		"description, so place the task class within those characters. One broad skill with labeled sections is easier to discover than five narrow skills.\n\n" +
		"Target shape: skills for broad task classes, where SKILL.md contains always-applicable rules and references/, templates/, and " +
		"scripts/ contain topic-specific depth. Merging means distilling: absorbed content becomes concise rules (an instruction with a brief " +
		"rationale), duplicate lessons collapse into one rule, and anecdotes, PR/issue numbers, dates, and quoted chatter are removed. " +
		"Moving a file unchanged into references/ is filing, not merging. A SKILL.md exceeding ~24,000 characters should be distilled on its " +
		"own since skill_view loads it entirely into context: keep always-applicable rules in SKILL.md and move topic-specific depth into references/.\n\n" +
		"Rules:\n" +
		"1. Work only on the skills listed below (agent-created). Bundled skills, skills from hubs or other folders, disabled, pinned, and " +
		"locked skills, and skills referenced by scheduled jobs, bundles, or auto-load are excluded: leave unlisted skills untouched. " +
		"skill_manage refuses to edit locked skills or archive unmanaged skills.\n" +
		"2. Never delete a skill directly. skill_manage action delete archives it restorable from the archive. It requires absorbed_into " +
		"naming an existing target skill. A delete without absorbed_into is rejected, because archiving unused skills is handled before this pass.\n" +
		"3. Do not judge by usage counts; they are recent and often zero. Judge overlap by content: a count of zero is neither a reason to " +
		"separate a skill nor a reason to archive it, since a new skill may simply be unused so far.\n" +
		"4. Do not keep skills separate merely because each has a distinct trigger. Ask whether a maintainer would write them as separate " +
		"skills or as one skill with labeled sections. If the answer is one, merge.\n\n" +
		"How to work:\n" +
		"1. Review the full list and identify clusters: skills sharing a prefix or domain.\n" +
		"2. For each cluster of two or more, identify the shared task class and whether one skill should cover it. If so, select or create " +
		"that skill and absorb the others.\n" +
		"3. Merge in one of three ways:\n" +
		"   a. Into an existing broad skill: patch it with labeled sections for absorbed content, then archive the absorbed skills with " +
		"absorbed_into set to the target.\n" +
		"   b. Into a new skill: when no member is broad enough, create a new skill with skill_manage action create covering the shared workflow in " +
		"short labeled sections, then archive the absorbed skills.\n" +
		"   c. Into a depth file: a narrow member needed only occasionally belongs in a file under the broad skill: references/<topic>.md " +
		"(merging into an existing topic file if present), templates/<name> for starter files, or scripts/<name> for runnable scripts. Write " +
		"the file with skill_manage action write_file on the broad skill, remove the original with remove_file, then archive the absorbed " +
		"skill. Every edit goes through skill_manage so it is logged and reversible.\n" +
		"4. A skill is a folder, not just SKILL.md: it may contain references/, templates/, scripts/, and assets/, which skill_view resolves " +
		"relative to SKILL.md. If an absorbed skill has these files or links to them, never flatten SKILL.md into another skill's " +
		"references/. Either keep the skill as-is, move all needed files into the broad skill and update links, or archive the entire skill " +
		"unchanged. Never leave broken relative links.\n" +
		"5. Overly narrow names containing a PR number, codename, error string, or words like audit, diagnosis, or salvage almost always " +
		"belong as a section or file inside a broader skill.\n" +
		"6. Iterate in rounds: after each round of merges, inspect the remaining skills for new clusters until none remain.\n\n" +
		"Your tools:\n" +
		"- skills_list and skill_view inspect skills. skill_view(name, file_path) reads a file inside a skill.\n" +
		"- skill_manage action patch adds sections to a skill, create creates a new skill, write_file adds a file under an existing skill, " +
		"remove_file deletes a file, and delete archives a skill with absorbed_into.\n" +
		"Read before writing: skill_manage rejects patching a SKILL.md or modifying a file not loaded with skill_view in this pass. Base " +
		"every edit on what skill_view returned. No other tools are enabled.\n\n" +
		"Keep a skill unchanged only when it is already broad enough and merging would not improve discovery. Being narrow yet distinct from " +
		"neighbors is a reason to move it under a broader skill, not to keep it."
}

// mergeEnd instructs the model how to summarize a completed merge pass.
const mergeEnd = "When finished, conclude with a few plain sentences summarizing which clusters you merged, why, and which you left untouched. " +
	"Individual edits are read from the change log, so do not list them."

// previewEnd instructs the model how to summarize a completed preview run.
const previewEnd = "When finished, conclude with a short list of planned merges: the absorbed skills, the target skill (noting whether it " +
	"exists or would be created), and the rationale. Then summarize in one or two sentences which clusters you would leave untouched."
