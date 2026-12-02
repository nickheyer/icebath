package tools

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

const (
	// Task a call names, which a worker's own task stands in for
	taskID = "Task id. A worker started by the board defaults to its own task; any other caller passes one (kanban_list shows the ids)."
	// Board a call works on, which every tool takes
	boardSlug = "Board slug to target. When omitted, a worker's own board, or the board in use. A worker can't name another board."
)

// Kinds of block a worker names, and the efforts of reasoning a task's worker runs at, those a model can be told as /kanban takes them
var (
	blockKinds = []string{board.Dependency, board.NeedsInput, board.Capability, board.Transient}
	efforts    = provider.Efforts
)

// Schema of a tool: what the model reads of it, its required arguments and its properties, with the board every tool takes
func schema(description string, required []string, properties map[string]any) map[string]any {
	properties["board"] = tools.Property("string", boardSlug)
	return tools.Schema(description, required, properties)
}

// Property that takes a list of text
func texts(description string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": description}
}

// Property that takes one of the words
func choice(description string, words []string) map[string]any {
	return map[string]any{"type": "string", "enum": words, "description": description}
}

func showSchema() map[string]any {
	return schema("Read a task's full state: body, assignee, parent handoffs, attempts, comments. It also carries the title and recent "+
		"events. Use this to (re)orient yourself before starting work, especially on retries. The response includes a pre-formatted "+
		"``worker_context`` string suitable for inclusion verbatim in your reasoning. Outside a dispatcher-spawned worker there is no "+
		"default task: a bare call returns a pointer to ``kanban_list`` instead of task state.", []string{}, map[string]any{
		"task_id": tools.Property("string", taskID),
	})
}

func listSchema() map[string]any {
	return schema("List Kanban task summaries so an orchestrator can discover work to route. Filters: assignee, status, tenant, project, "+
		"include_archived and limit. Returns compact rows with ids, title, status, assignee, priority, parent/child ids, and counts. "+
		"Bounded to 50 rows by default, 200 max, with truncation metadata. Also recomputes ready tasks before listing. Orchestrator-only "+
		"— dispatcher-spawned task workers never see this tool.", []string{}, map[string]any{
		"assignee":         tools.Property("string", "Optional assignee/profile filter."),
		"status":           choice("Optional task status filter.", board.Statuses),
		"tenant":           tools.Property("string", "Optional tenant filter."),
		"project":          tools.Property("string", "Optional project filter, by its slug, id or name; none for the tasks of no project."),
		"include_archived": tools.Property("boolean", "Include archived tasks. Defaults to false."),
		"limit":            tools.Property("integer", "Optional maximum rows to return (default 50, max 200)."),
	})
}

func completeSchema() map[string]any {
	return schema("Mark your current task done with a structured handoff for others. Prefer ``summary`` for a human-readable 1-3 "+
		"sentence description of what you did; put machine-readable facts in ``metadata`` (changed_files, tests_run, decisions, findings, "+
		"etc). At least one of ``summary`` or ``result`` is required. If you created new tasks via ``kanban_create`` during this run, "+
		"list their ids in ``created_cards`` — the board verifies them so phantom references are caught before they leak into downstream "+
		"automation. If you produced deliverable files (charts, PDFs, spreadsheets, generated images), list their absolute paths in "+
		"``artifacts`` — the board will upload them as native attachments to the human who subscribed to the task, so the deliverable "+
		"lands in their chat alongside the summary instead of being a path they have to fetch by hand.", []string{}, map[string]any{
		"task_id": tools.Property("string", taskID),
		"summary": tools.Property("string", "Human-readable handoff, 1-3 sentences. Appears in downstream workers' context."),
		"metadata": tools.Property("object", "Free-form dict of structured facts about this attempt — {\"changed_files\": [...], "+
			"\"tests_run\": 12, \"findings\": [...]}. Surfaced to downstream workers alongside ``summary``."),
		"result": tools.Property("string", "Short result log line, kept as the task's result beside the summary. Give ``summary`` for the "+
			"handoff; a completion needs at least one of the two."),
		"created_cards": texts("Optional structured manifest of task ids you created via ``kanban_create`` during this run. The board " +
			"verifies each id exists and was created by this worker's profile; any phantom id blocks the completion with an error listing " +
			"what went wrong (auditable in the task's events). Only list ids you got back from a successful ``kanban_create`` call — do " +
			"not invent or remember ids from prose. Omit the field if you did not create any cards."),
		"artifacts": texts("Optional list of absolute paths to deliverable files you produced during this run — generated charts, PDFs, " +
			"spreadsheets, images, archives. Examples: [\"~/.icebath/cache/scratch/q3-revenue.png\", " +
			"\"~/.icebath/cache/scratch/report.pdf\"]. The board uploads each path as a native attachment to the subscribed chat (images " +
			"embed inline, everything else uploads as a file) so the deliverable lands with the completion notification. Skip intermediate " +
			"scratch files and references that are not the deliverable. The path must exist on disk at completion. Files inside a managed " +
			"scratch workspace are copied to durable task attachments before cleanup; a missing declared scratch artifact keeps the task " +
			"in-flight so you can fix the path and retry."),
	})
}

func blockSchema() map[string]any {
	return schema("Stop work on this task and route it according to WHY you're stuck. Set ``kind`` to say which: 'dependency' (waiting "+
		"on another task — goes to todo and auto-resumes when that task finishes, no human needed), 'needs_input' (you need a human "+
		"decision/answer), 'capability' (a hard wall: no access, missing credentials, an action no agent can do), or 'transient' (a flaky "+
		"failure that may clear). ``reason`` is shown to the human on the board. If a task keeps getting unblocked and re-blocked for the "+
		"same reason, it is auto-escalated to triage. Use for genuine blockers only — don't block on things you can resolve yourself.",
		[]string{"reason"}, map[string]any{
			"task_id": tools.Property("string", taskID),
			"reason": tools.Property("string", "What you need answered or what stopped you, in one or two sentences. Don't paste the whole "+
				"conversation; the human has the board and can ask follow-ups via comments."),
			"kind": choice("Why you're blocked. 'dependency' waits in todo and resumes automatically when an incomplete parent finishes; if "+
				"no parent is open it is recorded as needs_input instead. The others surface to a human. Omit only if none apply.",
				blockKinds),
		})
}

func scheduleSchema() map[string]any {
	return schema("Park your task as 'scheduled' while it waits for a time or an external event. This ends the current run. With until, "+
		"the board wakes it on its own at that time; without, it waits until someone unblocks it.", []string{}, map[string]any{
		"task_id": tools.Property("string", taskID),
		"reason": tools.Property("string", "Optional reason or machine-readable wake-up marker recorded on the completed run and scheduled "+
			"event."),
		"until": tools.Property("string", "When the task wakes on its own: an RFC 3339 time such as 2026-12-01T09:00:00Z, or a length "+
			"from now such as 2h or 3d."),
	})
}

func reviewSchema() map[string]any {
	return schema("Hand a finished, self-verified task to a human or reviewer before it is done. Moves the task to the 'review' column "+
		"and notifies the subscriber. Unlike ``kanban_block`` this is NOT a blocker — it never counts toward unblock-loop detection, so a "+
		"task can cycle through review across follow-ups without ever being falsely escalated to triage. Use this instead of blocking "+
		"with a free-form 'review-required:' reason.", []string{"summary"}, map[string]any{
		"task_id": tools.Property("string", taskID),
		"summary": tools.Property("string", "What was implemented and how it was verified, in one or two sentences — shown to the "+
			"reviewer. Don't paste the whole diff; the reviewer has the board and the PR."),
		"reviewer": tools.Property("string", "Optional reviewer profile. When provided, the task is reassigned to that profile before "+
			"review dispatch."),
		"metadata": map[string]any{"type": "object", "description": "Optional structured handoff facts for the reviewer, such as " +
			"changed_files, tests_run, commit, or decisions.", "additionalProperties": true},
		"artifacts": texts("Optional list of absolute paths to deliverable files this handoff names — generated charts, PDFs, " +
			"spreadsheets, images, archives. Examples: ['~/.icebath/cache/scratch/q3-revenue.png', '~/.icebath/cache/scratch/report.pdf']. " +
			"A review handoff is the last implementer transition, so the kernel copies these into the task's durable attachments before " +
			"the reviewer's completion cleans the scratch workspace up, and the board uploads them as native attachments to the subscribed " +
			"chat. A missing declared scratch artifact keeps the task in place so you can fix the path and retry."),
	})
}

func changesSchema() map[string]any {
	return schema("Reviewer verdict: send the task back to its implementer with required changes. This closes the review run, "+
		"reapplies parent dependency gating, and requeues the task without using block-loop accounting. Only use from a task claimed from "+
		"the review column; use kanban_block only for a genuine external blocker.", []string{"reason"}, map[string]any{
		"task_id": tools.Property("string", taskID),
		"reason":  tools.Property("string", "Specific, actionable changes the implementer must make before requesting another review."),
	})
}

func heartbeatSchema() map[string]any {
	return schema("Signal you're still alive during a long operation (training, encoding, crawls). Call every few minutes so humans see "+
		"liveness. Pure side effect — no work changes.", []string{}, map[string]any{
		"task_id": tools.Property("string", taskID),
		"note":    tools.Property("string", "Optional short note describing current progress. Shown in the event log."),
	})
}

func commentSchema() map[string]any {
	return schema("Append a comment to a task's thread. Use for durable notes that should outlive this run (questions for the next "+
		"worker, partial findings, rationale). Ephemeral reasoning doesn't belong here — use your normal response instead.",
		[]string{"task_id", "body"}, map[string]any{
			"task_id": tools.Property("string", "Task id. Required (may be your own task or another's — comment threads are per-task). "+
				"Outside a dispatcher-spawned worker there is no default; use kanban_list to discover ids."),
			"body": tools.Property("string", "Markdown-supported comment body."),
		})
}

func attachSchema() map[string]any {
	return schema("Attach a file to a task by passing its bytes inline (base64). Use for genuine file artifacts the next worker or a "+
		"human should be able to download — generated reports, images, exports. The file is stored as a real attachment (not a comment "+
		"link) under the task's attachments dir, capped at 25 MB. Prefer kanban_attach_url when you only have a URL.",
		[]string{"filename", "content_base64"}, map[string]any{
			"task_id": tools.Property("string", taskID),
			"filename": tools.Property("string", "File name to store it under (e.g. 'report.pdf'). Directory components are stripped; "+
				"only the leaf is kept."),
			"content_base64": tools.Property("string", "The file contents, base64-encoded. Max 25 MB decoded."),
			"content_type":   tools.Property("string", "Optional MIME type (e.g. 'application/pdf')."),
		})
}

func attachURLSchema() map[string]any {
	return schema("Attach a file to a task by URL (Icebath downloads it server-side, max 25 MB). Use when you have a link rather than "+
		"the bytes. Only http/https URLs are accepted.", []string{"url"}, map[string]any{
		"task_id":      tools.Property("string", taskID),
		"url":          tools.Property("string", "http(s) URL to fetch and store."),
		"filename":     tools.Property("string", "Optional name to store it under. Defaults to the URL path's leaf component."),
		"content_type": tools.Property("string", "Optional MIME type override. Defaults to the Content-Type the server returns."),
	})
}

func attachmentsSchema() map[string]any {
	return schema("List a task's attached files, with the absolute on-disk path you can read. Rows carry id, filename, content_type, "+
		"size and uploader.", []string{}, map[string]any{
		"task_id": tools.Property("string", taskID),
	})
}

func createSchema() map[string]any {
	return schema("Create a kanban task, optionally a child of the current one (via ``parents``). Used by orchestrator workers to fan "+
		"out — decompose work into child tasks with specific assignees, link them into a pipeline, then complete your own task. The "+
		"dispatcher picks up the new tasks on its next tick and spawns the assigned profiles.", []string{"title", "assignee"},
		map[string]any{
			"title": tools.Property("string", "Short task title (required)."),
			"assignee": tools.Property("string", "Profile name that should execute this task (e.g. 'researcher-a', 'reviewer', "+
				"'writer'). Required — tasks without an assignee are never dispatched."),
			"body": tools.Property("string", "Opening post: full spec, acceptance criteria, links. The assigned worker reads this as part "+
				"of its context."),
			"parents": texts("Parent task ids. The new task stays in 'todo' until every parent reaches 'done'; then it auto-promotes to " +
				"'ready'. Typical fan-in: list all the researcher task ids when creating a synthesizer task."),
			"tenant": tools.Property("string", "Optional namespace that keeps groups of tasks apart, such as a client or a team. Defaults "+
				"to the tenant of the task this worker was started on."),
			"project": tools.Property("string", "Project to link the task to, by its slug, id or name; none for no project. A task of a "+
				"project works, unless workspace_kind says otherwise, in a git worktree <repository>/.worktrees/<task id> of the repository "+
				"the project's main folder is in, on the branch <project slug>/<task id>-<title words>, which stays once the task is done; in "+
				"the main folder itself when that is in no repository. Left out, a worker's new task takes the project of its own task, and "+
				"any other task the project of the board when the board has one."),
			"priority": tools.Property("integer", "Dispatcher tiebreaker. Higher = picked sooner when multiple ready tasks share an "+
				"assignee."),
			"workspace_kind": choice("Workspace flavor: 'scratch' (fresh tmp dir, the default for a task of no project), 'dir' (shared "+
				"directory: workspace_path, else the project's main folder, else the board's workdir), 'worktree' (git worktree).",
				[]string{board.Scratch, board.Dir, board.Worktree}),
			"workspace_path": tools.Property("string", "Absolute path for 'dir' or 'worktree' workspace. Relative paths are rejected."),
			"triage": tools.Property("boolean", "If true, the task lands in triage and a helper model writes it up (or splits it) before "+
				"work starts."),
			"idempotency_key": tools.Property("string", "If a non-archived task with this key already exists, return that task's id "+
				"instead of creating a duplicate. Useful for retry-safe automation."),
			"max_runtime_seconds": tools.Property("integer", "Per-task runtime cap. When exceeded, the dispatcher SIGTERMs the worker and "+
				"re-queues the task with outcome='timed_out'."),
			"skills": texts("Skill names to force-load into the dispatched worker. The kanban lifecycle is already injected " +
				"automatically; use this to pin a task to a specialist context — e.g. ['translation'] for a translation task, " +
				"['github-code-review'] for a reviewer task. The names must match skills installed on the assignee's profile."),
			"goal_mode": tools.Property("boolean", "Run the dispatched worker in a goal loop. When true, after each turn an auxiliary "+
				"judge checks the worker's response against this card's title/body; if the work isn't done and budget remains, the worker "+
				"keeps going in the same session until the judge agrees it's complete (or the goal-turn budget is exhausted, which blocks "+
				"the task for human review). Use this for open-ended cards where one shot rarely finishes the work. Defaults to false "+
				"(classic single-shot worker)."),
			"completion_contract": tools.Property("string", "Declare at creation: local-only (default), OWNER/REPO for PR publication, or "+
				"an exact GitHub PR URL. PR tasks cannot complete until repository-required exact-head CI passes. On publication pass "+
				"metadata.published_pr."),
			"goal_max_turns": tools.Property("integer", "Turn budget for goal_mode workers. Caps how many continuation turns the worker "+
				"may take before the task is blocked for review. Ignored unless goal_mode is true. Defaults to the goal-engine default "+
				"(20)."),
			"model": tools.Property("string", "Pin the dispatched worker to this model instead of the assignee profile's configured "+
				"model. Use the exact model name the target provider expects. Omit to use the profile default."),
			"provider": tools.Property("string", "Provider the 'model' belongs to (e.g. 'openrouter', 'anthropic', 'openai-codex'). Set "+
				"this whenever the model is not from the assignee profile's configured provider — a model name alone is resolved against "+
				"the profile's provider and will fail if it belongs to a different one. Requires 'model'."),
			"blocked":          tools.Property("boolean", "Start the task blocked, for work that waits on a person first."),
			"reasoning_effort": choice("Reasoning effort the worker runs at, the profile's own when omitted.", efforts),
		})
}

func unblockSchema() map[string]any {
	return schema("Unblock a task of the board. It moves to ready when all parents are done, or todo while any parent remains open. "+
		"Planner profiles only; workers the board starts never see this tool.", []string{"task_id"}, map[string]any{
		"task_id": tools.Property("string", "Blocked task id to move to ready or parent-gated todo."),
	})
}

func linkSchema() map[string]any {
	return schema("Add a parent→child dependency edge after both tasks already exist. The child won't promote to 'ready' until all "+
		"parents are 'done'. Cycles and self-links are rejected. A running child is rejected unless the active owning worker is linking "+
		"its own card for a dependency handoff.", []string{"parent_id", "child_id"}, map[string]any{
		"parent_id": tools.Property("string", "Parent task id."),
		"child_id":  tools.Property("string", "Child task id."),
	})
}
