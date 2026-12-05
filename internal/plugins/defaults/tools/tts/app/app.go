// How a window shows text_to_speech: the words spoken beside its title, and the files it wrote under the service that spoke them
package app

import (
	"strings"

	ttstools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/tts/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

type views struct{}

func (views) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: ttstools.Name, Line: line, Result: result}}
}

// Words spoken on one line, or the voices searched for
func line(call toolsapp.Call) string {
	var args struct {
		Text  string         `json:"text"`
		Find  map[string]any `json:"find_voices"`
		Voice string         `json:"voice_id"`
	}
	if !call.Args(&args) {
		return ""
	}
	if args.Find != nil {
		if query, _ := args.Find["query"].(string); query != "" {
			return "finding voices for “" + query + "”"
		}
		return "finding voices"
	}
	text := strs.Line(args.Text)
	if args.Voice != "" {
		text += " · voice " + args.Voice
	}
	return text
}

// Files written and the service that spoke them. A voice search as its count and names
func result(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Success  bool     `json:"success"`
		Error    string   `json:"error"`
		Files    []string `json:"file_paths"`
		Provider string   `json:"provider"`
		Bubble   bool     `json:"voice_compatible"`
		Chunks   int      `json:"chunk_count"`
		Voices   []struct {
			ID   string `json:"voice_id"`
			Name string `json:"name"`
		} `json:"voices"`
		Count int `json:"count"`
	}
	if !call.Decode(&r) || !r.Success {
		return toolsapp.Failure(call, look)
	}
	if r.Voices != nil || r.Count > 0 {
		shown := &toolsapp.Shown{Head: render.Dim(strs.Count(r.Count, "voice")+" found", look)}
		rows := make([][]string, len(r.Voices))
		for i, v := range r.Voices {
			rows[i] = []string{v.Name, render.Dim(v.ID, look)}
		}
		if len(rows) > 0 {
			shown.Rows = strings.Split(render.Table([]render.Column{{}, {Flex: 1}}, rows, width, look), "\n")
		}
		return shown
	}
	about := []string{"Spoken"}
	if r.Provider != "" {
		about[0] += " by " + r.Provider
	}
	if r.Chunks > 1 {
		about = append(about, strs.Count(r.Chunks, "piece"))
	}
	if r.Bubble {
		about = append(about, "voice message")
	}
	shown := &toolsapp.Shown{Head: render.Dim(strings.Join(about, " · "), look), Open: true}
	for _, file := range r.Files {
		shown.Rows = append(shown.Rows, strings.Split(render.Wrap(file, width), "\n")...)
	}
	return shown
}
