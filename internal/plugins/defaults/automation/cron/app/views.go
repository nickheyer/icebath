package app

import (
	"strings"
	"time"

	crontools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Maximum number of jobs shown expanded by default in a list tool result.
const jobsOpen = 10

// acting returns the short label for a cronjob tool action in the tool call header, or "" for an action the tool does not know.
func acting(action string) string {
	switch action {
	case "create":
		return "new"
	case "update":
		return "change"
	case "cancel":
		return "stop"
	case "list", "pause", "resume", "remove", "run", "note", "suggest":
		return action
	}
	return ""
}

// results renders cronjob tool call headers and summaries without exposing internal job IDs.
type results struct{}

func (results) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: crontools.Name, Line: jobLine, Result: jobResult}}
}

type jobArguments struct {
	Action string `json:"action"`
	Name   string `json:"name"`
	Title  string `json:"title"`
	Prompt string `json:"prompt"`
	Key    string `json:"key"`
	Value  string `json:"value"`
}

// scheduled represents a job entry in a cronjob tool result.
type scheduled struct {
	Name     string `json:"name"`
	Schedule string `json:"schedule"`
	State    string `json:"state"`
	Next     string `json:"next_run_at"`
	Status   string `json:"last_status"`
	Running  bool   `json:"running"`
	Prompt   string `json:"prompt"`
}

type jobAnswer struct {
	Jobs    []scheduled `json:"jobs"`
	Job     *scheduled  `json:"job"`
	Name    string      `json:"name"`
	Stopped bool        `json:"stopped"`
}

// jobLine formats the header line for a cronjob tool call, sanitizing all user and model strings.
func jobLine(call toolsapp.Call) string {
	var args jobArguments
	call.Args(&args)
	line := strs.Filled(acting(args.Action), plain(args.Action))
	if args.Action == "list" {
		return line
	}
	name := strs.Filled(args.Name, args.Title)
	if args.Action != "create" && args.Action != "suggest" {
		name = ""
	}
	var r jobAnswer
	if call.Decode(&r) {
		switch {
		case r.Job != nil:
			name = r.Job.Name
		case r.Name != "":
			name = r.Name
		}
	}
	if name == "" && args.Action == "create" {
		name = args.Prompt
	}
	parts := []string{line}
	if name = plain(name); name != "" {
		parts = append(parts, name)
	}
	if key := plain(args.Key); args.Action == "note" && key != "" {
		parts = append(parts, key)
	}
	return strings.Join(parts, " · ")
}

// jobResult renders the outcome summary for a cronjob tool call.
func jobResult(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r jobAnswer
	if !call.Decode(&r) {
		return nil
	}
	var args jobArguments
	call.Args(&args)
	switch args.Action {
	case "list":
		return jobsListed(r.Jobs, look)
	case "create":
		return jobShown(render.Good("Scheduled", look), r.Job, look)
	case "update":
		return jobShown(render.Good("Changed", look), r.Job, look)
	case "pause":
		return jobShown(render.Dim("Paused", look), nil, look)
	case "resume":
		return jobShown(render.Good("Resumed", look), r.Job, look)
	case "remove":
		return &toolsapp.Shown{Head: render.Dim("Removed", look)}
	case "run":
		return &toolsapp.Shown{Head: render.Cool("Running in the background", look)}
	case "cancel":
		if r.Stopped {
			return &toolsapp.Shown{Head: render.Warm("Stopped", look)}
		}
		return &toolsapp.Shown{Head: render.Dim("Nothing was running", look)}
	case "note":
		if args.Value == "" {
			return &toolsapp.Shown{Head: render.Dim("Note removed", look)}
		}
		return &toolsapp.Shown{Head: render.Good("Noted", look)}
	case "suggest":
		return &toolsapp.Shown{Head: render.Good("Suggested", look) + render.Dim(" · pending approval under Jobs", look)}
	}
	return nil
}

// jobShown renders a single-job outcome header with schedule, next run time, and prompt.
func jobShown(head string, job *scheduled, look theme.Theme) *toolsapp.Shown {
	shown := &toolsapp.Shown{Head: head, Open: true}
	if job == nil {
		return shown
	}
	var about []string
	if schedule := plain(job.Schedule); schedule != "" {
		about = append(about, schedule)
	}
	if next := nextRun(job.Next); next != "" {
		about = append(about, "next "+next)
	}
	if len(about) > 0 {
		shown.Head += render.Dim(" · "+strings.Join(about, " · "), look)
	}
	if prompt := plain(job.Prompt); prompt != "" {
		shown.Rows = append(shown.Rows, render.Dim(prompt, look))
	}
	return shown
}

// jobsListed renders listed jobs with their schedule and status, preserving the tool's order.
func jobsListed(listed []scheduled, look theme.Theme) *toolsapp.Shown {
	if len(listed) == 0 {
		return &toolsapp.Shown{Head: render.Dim("No jobs", look)}
	}
	shown := &toolsapp.Shown{Head: render.Dim(strs.Count(len(listed), "job"), look), Open: len(listed) <= jobsOpen}
	for _, job := range listed {
		parts := []string{plain(job.Name)}
		if schedule := plain(job.Schedule); schedule != "" {
			parts = append(parts, render.Dim(schedule, look))
		}
		next := nextRun(job.Next)
		switch {
		case job.Running:
			parts = append(parts, render.Cool("running now", look))
		case job.State == "paused":
			parts = append(parts, render.Dim("paused", look))
		case job.State == "completed":
			parts = append(parts, render.Dim("done", look))
		case job.Status == "error":
			parts = append(parts, render.Warm("failed last time", look))
			if next != "" {
				parts = append(parts, render.Dim("next "+next, look))
			}
		case next != "":
			parts = append(parts, render.Dim("next "+next, look))
		}
		shown.Rows = append(shown.Rows, strings.Join(parts, render.Dim(" · ", look)))
	}
	return shown
}

// nextRun formats an RFC3339 timestamp for display, returning empty if invalid.
func nextRun(stamp string) string {
	at, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return ""
	}
	if when := strs.When(at); strings.Contains(when, ":") {
		return when
	}
	return at.Local().Format("Jan 2 15:04")
}
