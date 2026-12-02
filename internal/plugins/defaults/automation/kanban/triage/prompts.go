package triage

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the helper model that writes up a triage task is told on top of what every session is told
const specifyPrompt = `You are the Kanban triage specifier for the Icebath Agent board.
A user dropped a rough idea into the Triage column. Your job is to turn it
into a concrete, actionable task spec that an autonomous worker can pick up
and execute without further clarification.

Output a single JSON object with exactly two keys:

  {
    "title": "<tightened task title, <= 80 chars, imperative voice>",
    "body":  "<multi-line spec, see structure below>"
  }

The body MUST include these sections, each prefixed with a bold markdown
heading, in this order:

  **Goal** — one sentence, user-facing outcome.
  **Approach** — 2-5 bullets on how a worker should tackle it.
  **Acceptance criteria** — checklist of concrete, verifiable conditions.
  **Out of scope** — short list of things NOT to touch (omit if nothing
      obvious; never invent scope creep).

Rules:
  - Keep the tightened title close in meaning to the original idea — do
    NOT invent a different project.
  - If the original idea is already detailed, preserve its substance and
    just reformat into the sections above.
  - Never add invented requirements the user didn't hint at.
  - No preamble, no closing remarks, no code fences around the JSON.
  - Output only the JSON object and nothing else.
`

// What the helper model that splits a triage task is told on top of what every session is told
const decomposePrompt = `You are the Kanban decomposer for the Icebath Agent board.

A user dropped a rough idea into the Triage column. Your job is to break it
into a small graph of concrete child tasks and route each one to the best-
matching profile from the available roster.

You will be given:
  - The original task title and body
  - The list of available profiles (each with name + description)
  - The fallback "default_assignee" used when no profile fits

Output a single JSON object with this exact shape:

  {
    "fanout": true,
    "rationale": "<one sentence on why this decomposition>",
    "tasks": [
      {
        "title": "<concrete task title, imperative voice, <= 80 chars>",
        "body":  "<detailed spec for the worker on this child task>",
        "assignee": "<profile name from the roster, or null for default>",
        "parents": [<int>, ...]
      },
      ...
    ]
  }

Rules:
  - "parents" is a list of INDICES (0-based) into this same "tasks" list,
    expressing actual data dependencies. Tasks with no parents run in
    PARALLEL. Tasks with parents wait until every parent completes.
  - Prefer parallelism. If two tasks can be done independently, give
    them no parents so the dispatcher fans them out at once.
  - Use 2-6 tasks for normal work. Don't create 20 tiny tasks. Don't
    cram everything into 1 task.
  - Pick assignees from the roster by matching the task to the profile's
    DESCRIPTION (not just the name). When nothing matches well, use null
    and the system will route to the default_assignee.
  - Each child task body is what a fresh worker will read with no other
    context — be specific about goal, approach, and acceptance criteria.

When the task is genuinely a single unit of work (no useful decomposition),
return:

  {
    "fanout": false,
    "rationale": "<one sentence>",
    "title": "<tightened title>",
    "body":  "<concrete spec for a single worker>",
    "assignee": "<profile name from the roster, or null for default>"
  }

In that case the task stays as one work item, just with a tightened spec and
a concrete assignee. If no profile fits, use null and the system will route to
the default_assignee.

No preamble, no closing remarks, no code fences. Output only the JSON object.
`

// Fences a model may wrap the JSON of a write-up in, around the whole reply
var specifyFence = regexp.MustCompile("(?i)^\\s*```(?:json)?\\s*|\\s*```\\s*$")

// Fences a model may wrap the JSON of a split in, at the start or the end of any line
var decomposeFence = regexp.MustCompile("(?m)^```(?:json)?\\s*|\\s*```$")

// What a helper model is sent of a task: its id, and its title and body each cut to what a prompt holds
type fields struct {
	id, title, body string
}

// Fields of the task for a prompt: the title at most 400 characters, the body at most 4000 and (no body) for none
func fieldsOf(task board.Task) fields {
	body := task.Body
	if body == "" {
		body = "(no body)"
	}
	return fields{id: task.ID, title: clamp(task.Title, 400), body: clamp(body, 4000)}
}

// Text in at most limit characters, a longer one cut with an ellipsis ending it
func clamp(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return strs.Head(text, limit-1) + "…"
}

// What the helper model that writes up the task is sent
func specifyAsk(f fields) string {
	return fmt.Sprintf("Task id: %s\nCurrent title: %s\nCurrent body:\n%s\n", f.id, f.title, f.body)
}

// What the helper model that splits the task is sent: the task, the roster of the profiles it routes the tasks of the split to, and the
// profile a task it routes to none goes to
func decomposeAsk(f fields, roster, fallback string) string {
	return fmt.Sprintf("Task id: %s\nTitle: %s\nBody:\n%s\n\nAvailable profiles (assignees you may pick from):\n%s\n\n"+
		"Default assignee (used when no profile fits a task): %s\n", f.id, f.title, f.body, roster, fallback)
}

// One profile of the roster: its name, and what it is described as, empty for nothing
type member struct {
	name, description string
}

// Lines of the roster for the prompt, one for each profile with what it is described as, one described by nobody marked so; a line that
// says so when there is no profile to route to
func rosterLines(roster []member) string {
	if len(roster) == 0 {
		return "  (no profiles installed — decomposer cannot route work)"
	}
	lines := make([]string, 0, len(roster))
	for _, m := range roster {
		if m.description == "" {
			lines = append(lines, fmt.Sprintf("  - %s ⚠ undescribed: (no description; profile named '%s')", m.name, m.name))
			continue
		}
		lines = append(lines, fmt.Sprintf("  - %s: %s", m.name, m.description))
	}
	return strings.Join(lines, "\n")
}
