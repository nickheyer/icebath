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

// Rows of a list of jobs that show without being unfolded
const jobsOpen = 10

// What each action of the jobs tool does, as the line beside the call says it
var acting = map[string]string{"create": "new", "list": "list", "update": "change", "pause": "pause", "resume": "resume", "remove": "remove",
	"run": "run", "cancel": "stop", "note": "note", "suggest": "suggest"}

// How the window shows the jobs tool: what it does to which job beside its title, the jobs listed with when each runs next, and what became
// of a job in a few words, with no id of a job shown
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

// A job as the tool answers with it
type scheduled struct {
	Name     string `json:"name"`
	Schedule string `json:"schedule"`
	State    string `json:"state"`
	Next     string `json:"next_run_at"`
	Status   string `json:"last_status"`
	Running  bool   `json:"running"`
	Preview  string `json:"prompt_preview"`
}

type jobAnswer struct {
	Jobs    []scheduled `json:"jobs"`
	Job     *scheduled  `json:"job"`
	Name    string      `json:"name"`
	Stopped bool        `json:"stopped"`
}

// What the call does, and to which job: the one it makes or suggests by the name it gives, any other by the name the answer gives it
func jobLine(call toolsapp.Call) string {
	var args jobArguments
	call.Args(&args)
	line := strs.Filled(acting[args.Action], args.Action)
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
		name = strs.Clip(strs.Line(args.Prompt), 50)
	}
	parts := []string{line}
	if name = strs.Line(name); name != "" {
		parts = append(parts, name)
	}
	if key := strs.Line(args.Key); args.Action == "note" && key != "" {
		parts = append(parts, key)
	}
	return strings.Join(parts, " · ")
}

// The jobs listed, or what became of the job the call acted on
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
		return &toolsapp.Shown{Head: render.Good("Suggested", look) + render.Dim(" · it waits for you under Jobs", look)}
	}
	return nil
}

// The job under a head saying what became of it: when it runs and when next, and what it does
func jobShown(head string, job *scheduled, look theme.Theme) *toolsapp.Shown {
	shown := &toolsapp.Shown{Head: head, Open: true}
	if job == nil {
		return shown
	}
	var about []string
	if job.Schedule != "" {
		about = append(about, job.Schedule)
	}
	if next := nextRun(job.Next); next != "" {
		about = append(about, "next "+next)
	}
	if len(about) > 0 {
		shown.Head += render.Dim(" · "+strings.Join(about, " · "), look)
	}
	if preview := strs.Line(job.Preview); preview != "" {
		shown.Rows = append(shown.Rows, render.Dim(preview, look))
	}
	return shown
}

// Each job with when it runs and how it stands, those that run first
func jobsListed(listed []scheduled, look theme.Theme) *toolsapp.Shown {
	if len(listed) == 0 {
		return &toolsapp.Shown{Head: render.Dim("No jobs", look)}
	}
	shown := &toolsapp.Shown{Head: render.Dim(strs.Count(len(listed), "job"), look), Open: len(listed) <= jobsOpen}
	for _, job := range listed {
		parts := []string{job.Name}
		if job.Schedule != "" {
			parts = append(parts, render.Dim(job.Schedule, look))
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

// When a job runs next, as the window says a time: the time for today, otherwise the day and the time. Empty for none
func nextRun(stamp string) string {
	at, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return ""
	}
	if when := render.When(at); strings.Contains(when, ":") {
		return when
	}
	return at.Local().Format("Jan 2 15:04")
}
