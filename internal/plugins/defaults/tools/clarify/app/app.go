package app

import (
	"encoding/json"
	"strings"

	clarifytools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/clarify/tools"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

type views struct{}

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

// Questions show as each question with its answer, and why they ended when they were not all answered
func (views) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: clarifytools.Name, Line: line, Result: answers}}
}

// How many questions the call asks
func line(call toolsapp.Call) string {
	var args struct {
		Questions []json.RawMessage `json:"questions"`
	}
	if !call.Args(&args) || len(args.Questions) == 0 {
		return ""
	}
	return strs.Count(len(args.Questions), "question")
}

type result struct {
	Responses []struct {
		Question     string `json:"question"`
		Status       string `json:"status"`
		UserResponse any    `json:"user_response"`
	} `json:"responses"`
	Outcome string `json:"outcome"`
	Notice  string `json:"notice"`
}

func answers(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var settled result
	if !call.Decode(&settled) {
		return toolsapp.Failure(call, look)
	}
	if len(settled.Responses) == 0 {
		return &toolsapp.Shown{Head: render.Dim("No questions were asked", look)}
	}
	shown := &toolsapp.Shown{Head: "Answered", Open: true}
	switch settled.Outcome {
	case tools.Submitted:
	case tools.Cancelled:
		shown.Head = "You dismissed the questions"
	case tools.TimedOut:
		shown.Head = "Response timed out"
	case tools.Undelivered:
		shown.Head = "User input unavailable"
		if notice := strings.TrimSpace(settled.Notice); notice != "" {
			shown.Head = strs.Full(notice)
		}
	default:
		shown.Head = strs.Full(strings.ReplaceAll(settled.Outcome, "_", " "))
	}
	for _, response := range settled.Responses {
		var answer string
		switch value := response.UserResponse.(type) {
		case string:
			answer = value
		case []any:
			var picked []string
			for _, item := range value {
				if text, ok := item.(string); ok {
					picked = append(picked, text)
				}
			}
			answer = strings.Join(picked, ", ")
		}
		// A long question wraps under its own text, past the mark
		switch {
		case answer != "":
			shown.Rows = append(shown.Rows, render.Item(render.Good(look.Glyphs.Check, look), []string{response.Question + " → " + render.Good(answer, look)}, width)...)
		case response.Status == "skipped":
			shown.Rows = append(shown.Rows, render.Item(render.Dim(look.Glyphs.Skip, look), []string{render.Dim(response.Question+" → skipped", look)}, width)...)
		default:
			shown.Rows = append(shown.Rows, render.Item(render.Dim(look.Glyphs.Bullet, look), []string{render.Dim(response.Question+" → no answer", look)},
				width)...)
		}
	}
	return shown
}
