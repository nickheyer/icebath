package app

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
	"time"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// How a session shows the tool that starts subagents: the goal or the count of subagents on its line, and one result line per subagent
type delegateView struct{}

func (delegateView) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: "delegate_task", Line: delegateLine, Result: delegateResult}}
}

func delegateLine(call toolsapp.Call) string {
	var args struct {
		Goal   string `json:"goal"`
		Action string `json:"action"`
		ID     string `json:"subagent_id"`
		Tasks  []struct {
			Goal string `json:"goal"`
		} `json:"tasks"`
	}
	if !call.Args(&args) {
		return ""
	}
	switch {
	case args.Action != "":
		return strings.TrimSpace(args.Action + " " + args.ID)
	case len(args.Tasks) > 1:
		return fmt.Sprintf("%s · %s", strs.Count(len(args.Tasks), "subagent"), strs.Line(args.Tasks[0].Goal))
	case len(args.Tasks) == 1:
		return strs.Line(args.Tasks[0].Goal)
	}
	return strs.Line(args.Goal)
}

// delegateResult returns the call's results, one row for each task with its outcome. A call sent to the background lists the subagents it
// started.
func delegateResult(call toolsapp.Call, _ int, t theme.Theme) *toolsapp.Shown {
	var result struct {
		Status  string  `json:"status"`
		Total   float64 `json:"total_duration_seconds"`
		Note    string  `json:"note"`
		Results []struct {
			Index    int     `json:"task_index"`
			Status   string  `json:"status"`
			Summary  string  `json:"summary"`
			Error    string  `json:"error"`
			Duration float64 `json:"duration_seconds"`
			Model    string  `json:"model"`
			Calls    int     `json:"api_calls"`
		} `json:"results"`
		Count int      `json:"count"`
		ID    string   `json:"delegation_id"`
		Goals []string `json:"goals"`
		Units []struct {
			ID      string `json:"delegation_id"`
			Indexes []int  `json:"task_indexes"`
		} `json:"units"`
	}
	if !call.Decode(&result) {
		return nil
	}
	if result.Status == "dispatched" {
		started := strs.Count(cmp.Or(result.Count, len(result.Goals)), "subagent") + " started in the background"
		if result.ID != "" {
			started += " · " + result.ID
		}
		shown := &toolsapp.Shown{Head: render.Cool(started, t)}
		for i, goal := range result.Goals {
			shown.Rows = append(shown.Rows, markCell(render.Dim(t.Glyphs.Hollow, t))+fmt.Sprintf("%d. %s", i+1, strs.Line(goal)))
		}
		for _, unit := range result.Units {
			tasks := make([]string, len(unit.Indexes))
			for i, index := range unit.Indexes {
				tasks[i] = strconv.Itoa(index + 1)
			}
			shown.Rows = append(shown.Rows, render.Dim(fmt.Sprintf("Subagents %s run together as %s", strings.Join(tasks, ", "), unit.ID), t))
		}
		if result.Note != "" {
			shown.Rows = append(shown.Rows, render.Dim(strs.Line(result.Note), t))
		}
		return shown
	}
	if len(result.Results) == 0 {
		return nil
	}
	done, failed := 0, 0
	var rows []string
	for _, r := range result.Results {
		status := statusOf(r.Status, r.Status)
		if status == "completed" {
			done++
		} else {
			failed++
		}
		var meta []string
		if word := statusWord(status); word != "" {
			meta = append(meta, word)
		}
		if r.Duration > 0 {
			meta = append(meta, render.Elapsed(time.Duration(r.Duration*float64(time.Second))))
		}
		if r.Calls > 0 {
			meta = append(meta, strs.Count(r.Calls, "step"))
		}
		if r.Model != "" {
			meta = append(meta, r.Model)
		}
		text := cmp.Or(firstLine(r.Summary), firstLine(r.Error))
		rows = append(rows, markCell(statusGlyph(status, t))+fmt.Sprintf("%d. %s", r.Index+1, render.Dim(strings.Join(meta, " · "), t))+apart+text)
	}
	head := fmt.Sprintf("%s · %d done", strs.Count(len(result.Results), "subagent"), done)
	if failed > 0 {
		head += fmt.Sprintf(" · %d did not finish", failed)
	}
	if result.Total > 0 {
		head += " · " + render.Elapsed(time.Duration(result.Total*float64(time.Second)))
	}
	if failed > 0 {
		head = render.Warm(head, t)
	} else {
		head = render.Good(head, t)
	}
	return &toolsapp.Shown{Head: head, Rows: rows}
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return line
}
