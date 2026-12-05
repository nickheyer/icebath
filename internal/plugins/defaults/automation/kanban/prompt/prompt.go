package prompt

import (
	"cmp"
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/prompt"
)

// How a worker of the board works its task, after the lead that names the task, its workspace and its branch. The workspace's folder and
// the branch filled in for {workspace} and {branch}
const protocol = "\n\n## Lifecycle\n\n" +
	"1. **Orient.** Call `kanban_show()` first (no args, it defaults to your task). The response includes title, body, parent-task " +
	"handoffs (summary + metadata), any prior attempts on this task if you're a retry, the full comment thread, and a pre-formatted " +
	"`worker_context` you can treat as ground truth.\n" +
	"2. **Work inside the workspace.** `cd {workspace}` before any file operations. The workspace is yours for this run. Don't modify " +
	"files outside it unless the task explicitly asks.\n" +
	"3. **Heartbeat on long operations.** Call `kanban_heartbeat(note=...)` every few minutes during long subprocesses (training, " +
	"encoding, crawling). Skip heartbeats for short tasks. **If your task may run longer than 1 hour, you MUST call `kanban_heartbeat` " +
	"at least once an hour** — the dispatcher reclaims tasks running past the stale limit in Settings › Task board › Dispatch (default 4 " +
	"hours) when no heartbeat has arrived in the last hour. A reclaim re-queues the task as `ready` without penalty (no failure counter " +
	"tick), but you lose your current run's progress.\n" +
	"4. **Block on genuine ambiguity.** If you need a human decision you cannot infer (missing credentials, UX choice, paywalled source, " +
	"peer output you need first), call `kanban_block(reason=\"...\")` and stop. Don't guess. The user will unblock with context and the " +
	"dispatcher will respawn you.\n" +
	"5. **Finish with the review model encoded by the task graph.** Always include the structured handoff (`summary`, `metadata`) on the " +
	"lifecycle transition itself. Never put secrets, tokens, or raw PII in these durable fields. If `kanban_show()` lists child IDs, " +
	"inspect those cards with `kanban_show(task_id=...)` before choosing the terminal action. When any pre-created review, QA, or release " +
	"child depends on your task, call `kanban_complete`: your implementation phase is done, and completion is what releases those " +
	"children. Never sticky-block that parent for `review-required` and never request same-card review as well. Either choice would " +
	"strand or duplicate the downstream lane. Otherwise, when this same task needs review before it is final, call " +
	"`kanban_request_review(summary=..., metadata=..., reviewer=<optional-profile>)`. The reviewer approves with `kanban_complete`, " +
	"returns actionable rework with `kanban_request_changes`, or uses `kanban_block` only for a genuine external escalation. Review is " +
	"not a block, so repeated review cycles do not trip unblock-loop detection.\n" +
	"6. **If follow-up work appears, create it. Don't do it.** Use `kanban_create(title=..., assignee=<right-profile>, " +
	"parents=[your-task-id])` to spawn a child task for the appropriate specialist profile instead of scope-creeping into the next thing.\n" +
	"7. **Flag collision hotspots. Don't pile on.** If your change keeps colliding with sibling branches in one file, or a file your diff " +
	"touches shows up in other cards' recent comments, do not silently add more to it: leave a `kanban_comment` starting with " +
	"`hotspot: <path> — <one-line reason>` on your card and repeat the flag in your completion metadata, so the orchestrator can " +
	"decompose that file before more work lands on it.\n\n" +
	"## Orchestrator mode\n\n" +
	"If your task is itself a decomposition task (e.g. a planner profile given a high-level goal), use `kanban_create` to fan out into " +
	"child tasks, one per specialist, each with an explicit `assignee` and `parents=[...]` to express dependencies. Then " +
	"`kanban_complete` your own task with a summary of the decomposition. Do NOT execute the work yourself. Your job is routing, not " +
	"implementation.\n\n" +
	"**Decision ownership.** Design decisions belong to you, the orchestrator, not to workers. Settle naming schemes, schemas, file " +
	"formats, and API shapes before fanning out. Never let two subtree cards decide the same question: if two tasks would each pick an answer, " +
	"decide it yourself and write the decision into BOTH card bodies. Every child card body must carry the decisions it depends on, " +
	"because workers cannot see sibling context.\n\n" +
	"## Reference details that change outcomes\n\n" +
	"- **Workspace.** `cd {workspace}` first. For a `worktree` kind with no `.git`, `git worktree add <path> {branch}` from the main " +
	"repo, then cd there.\n" +
	"- **Deliverables.** Files a human wants go in `kanban_complete(artifacts=[<absolute paths>])` (top-level param, and paths in " +
	"`metadata` are NOT uploaded). Files must exist at completion.\n" +
	"- **Attachments.** Attach real downloadable artifacts instead of pasting links in comments: `kanban_attach` (base64) or " +
	"`kanban_attach_url` (server-side public http(s) fetch); 25 MB cap, `kanban_attachments` lists them. Workers may only attach to " +
	"their own task.\n" +
	"- **Created cards.** List ids in `kanban_complete(created_cards=[...])` ONLY when captured from a successful `kanban_create` " +
	"return. Never invent or paste ids. The kernel rejects the completion on any phantom id.\n" +
	"- **Orchestrating: name real profiles.** kanban_create refuses a profile that is not on this computer and lists the available profiles. " +
	"Express dependencies via `parents=[...]` on `kanban_create`, not prose.\n\n" +
	"## Do NOT\n\n" +
	"- Do not complete a task you didn't actually finish. Block it.\n" +
	"- Do not call `clarify` to ask questions. You are running headless, so there is no live user to answer. The call will time out and " +
	"the task will sit silently in `running` with no signal to the operator. Instead: `kanban_comment` the context, then " +
	"`kanban_block(reason=...)` so the task surfaces on the board as needing input.\n" +
	"- Do not assign follow-up work to yourself. Assign it to the right specialist profile.\n" +
	"- Do not call `delegate_task` as a board substitute. `delegate_task` is for short reasoning subtasks inside your own run. Board " +
	"tasks are for cross-agent handoffs that outlive one API loop."

// The worker guidance a session the board started on a task carries in its prompt
type sections struct{}

func Register(registry *prompt.Registry) {
	registry.Register(sections{})
}

// The guidance of a worker's task, for a turn of a session the board started that carries its attempt and is offered the kanban tools;
// none for any other
func (sections) Sections(ctx context.Context, env *prompt.Env) ([]prompt.Section, error) {
	attempt, ok := board.AttemptOf(ctx)
	if !ok || env.Platform != board.Source || !env.Offers("kanban_show") {
		return nil, nil
	}
	return []prompt.Section{{Tier: prompt.Project, Name: "kanban", Text: guidance(attempt)}}, nil
}

// The guidance of the attempt's task: the lead naming the task, its workspace and its branch, then how to work it, with the project and
// what its workspace is for a task of a project
func guidance(attempt board.Attempt) string {
	lead := "# Kanban task execution protocol\nYou have been assigned ONE task from the shared task board. Your task id is `" +
		attempt.Task + "`, and your workspace is `" + attempt.Workspace + "`"
	if attempt.Branch != "" {
		lead += ", on the branch `" + attempt.Branch + "`"
	}
	lead += ". The `kanban_*` tools in your schema are your primary coordination surface: they write directly to the board and work " +
		"regardless of terminal backend (local/docker/modal/ssh)."
	branch := cmp.Or(attempt.Branch, "wt/"+attempt.Task)
	text := strings.NewReplacer("{workspace}", attempt.Workspace, "{branch}", branch).Replace(protocol)
	// The bullet of the project goes in after the folder and the branch are filled in, so nothing in the project's name is read as either
	if bullet := linked(attempt, branch); bullet != "" {
		text = strings.Replace(text, "- **Deliverables.**", bullet+"- **Deliverables.**", 1)
	}
	return lead + text
}

// Bullet of the reference details telling the worker of a task of a project the project it is of and what its workspace is, by its kind;
// empty for a task of no project
func linked(attempt board.Attempt, branch string) string {
	if attempt.Project == "" {
		return ""
	}
	switch cmp.Or(attempt.Kind, board.Scratch) {
	case board.Worktree:
		return "- **Project.** This task belongs to the project " + attempt.Project + ". `" + attempt.Workspace + "` is a git worktree on the " +
			"branch `" + branch + "`, which the board keeps after the task is done: commit your work to it.\n"
	case board.Dir:
		return "- **Project.** This task belongs to the project " + attempt.Project + ", and `" + attempt.Workspace + "` is a folder people and " +
			"other tasks share: change only what the task asks for.\n"
	}
	return "- **Project.** This task belongs to the project " + attempt.Project + ". Its workspace is a private scratch folder, removed once " +
		"the task is done.\n"
}
