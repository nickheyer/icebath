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

func answers(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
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
		shown.Head = "No answer came in time"
	case tools.Undelivered:
		shown.Head = "No one could be asked"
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
		switch {
		case answer != "":
			shown.Rows = append(shown.Rows, look.Glyphs.Check+" "+response.Question+" → "+render.Good(answer, look))
		case response.Status == "skipped":
			shown.Rows = append(shown.Rows, render.Dim(look.Glyphs.Skip+" "+response.Question+" → skipped", look))
		default:
			shown.Rows = append(shown.Rows, render.Dim(look.Glyphs.Bullet+" "+response.Question+" → no answer", look))
		}
	}
	return shown
}
