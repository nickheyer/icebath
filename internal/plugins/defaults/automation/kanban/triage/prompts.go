package triage

import (
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// System instructions for the triage specification helper model.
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

  **Goal**: one sentence, user-facing outcome.
  **Approach**: 2-5 bullets on how a worker should tackle it.
  **Acceptance criteria**: checklist of concrete, verifiable conditions.
  **Out of scope**: short list of things NOT to touch (omit if nothing
      obvious, and never invent scope creep).

Rules:
  - Keep the tightened title close in meaning to the original idea. Do
    NOT invent a different project.
  - If the original idea is already detailed, preserve its substance and
    just reformat into the sections above.
  - Never add invented requirements the user didn't hint at.
  - No preamble, no closing remarks, no code fences around the JSON.
  - Output only the JSON object and nothing else.
`

// System instructions for the triage decomposition helper model.
const decomposePrompt = `You are the Kanban decomposer for the Icebath Agent board.

A user dropped a rough idea into the Triage column. Your job is to break it
into a small graph of concrete child tasks and route each one to the best-
matching profile from the available roster.

You will be given:
  - The original task title and body
  - The list of available profiles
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
  - Pick assignees from the roster when a profile clearly fits the task.
    When nothing matches well, use null and the system will route to the
    default_assignee.
  - Each child task body is what a fresh worker will read with no other
    context. Be specific about goal, approach, and acceptance criteria.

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

// Matches leading or trailing markdown code fences wrapping a specification JSON response.
var specifyFence = lazyRegexp("(?i)^\\s*```(?:json)?\\s*|\\s*```\\s*$")

// Matches markdown code fences at line boundaries in a decomposition JSON response.
var decomposeFence = lazyRegexp("(?m)^```(?:json)?\\s*|\\s*```$")

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// fields holds the task ID, title, and body sent to a triage helper model.
type fields struct {
	id, title, body string
}

// fieldsOf builds the prompt fields for task, substituting "(no body)" when Body is empty.
func fieldsOf(task board.Task) fields {
	body := task.Body
	if body == "" {
		body = "(no body)"
	}
	return fields{id: task.ID, title: task.Title, body: body}
}

// specifyAsk formats the user prompt sent to the triage specification helper.
func specifyAsk(f fields) string {
	return fmt.Sprintf("Task id: %s\nCurrent title: %s\nCurrent body:\n%s\n", f.id, f.title, f.body)
}

// decomposeAsk formats the user prompt sent to the triage decomposition helper.
func decomposeAsk(f fields, roster, fallback string) string {
	return fmt.Sprintf("Task id: %s\nTitle: %s\nBody:\n%s\n\nAvailable profiles (assignees you may pick from):\n%s\n\n"+
		"Default assignee (used when no profile fits a task): %s\n", f.id, f.title, f.body, roster, fallback)
}

// member describes an available profile in the decomposer roster: its name, display name, and what it is good at.
type member struct {
	name, display, description string
}

// rosterLines formats the profile roster list for the decomposer prompt, appending each profile's description when it has one.
func rosterLines(roster []member) string {
	if len(roster) == 0 {
		return "  (no profiles installed, decomposer cannot route work)"
	}
	lines := make([]string, 0, len(roster))
	for _, m := range roster {
		line := "  - " + m.name
		if m.display != "" && m.display != m.name {
			line += " (" + m.display + ")"
		}
		if m.description != "" {
			line += ": " + strs.Line(m.description)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
