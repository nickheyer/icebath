// Package app renders vision_analyze and video_analyze tool results in the UI.
package app

import (
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/generation"
	visiontools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/vision/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// openRows is the row limit for a result that shows open before it folds.
const openRows = 12

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

// views registers UI renderers for vision tools.
type views struct{}

func (v views) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: visiontools.Image, Line: imageLine, Result: v.image},
		{Tool: visiontools.Video, Result: video},
	}
}

// looked decodes vision_analyze image URL and crop region arguments.
type looked struct {
	Source string `json:"image_url"`
	Region []any  `json:"region"`
}

// imageLine formats the summary line for a vision_analyze call.
func imageLine(call toolsapp.Call) string {
	var args looked
	if !call.Args(&args) {
		return ""
	}
	line := strings.TrimSpace(args.Source)
	if strings.HasPrefix(strings.ToLower(line), "data:") {
		line = "inline image"
	}
	if len(args.Region) != 4 {
		return line
	}
	at := make([]string, 4)
	for i, value := range args.Region {
		n, ok := value.(float64)
		if !ok {
			return line
		}
		at[i] = strconv.FormatFloat(n, 'f', -1, 64)
	}
	return line + " · from " + at[0] + ", " + at[1] + " to " + at[2] + ", " + at[3]
}

// image renders the analyzed image and either its analysis text or a native-load notice.
func (v views) image(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var args looked
	call.Args(&args)
	file := ""
	if source := strings.TrimSpace(args.Source); filepath.IsAbs(source) && args.Region == nil {
		file = source
	}
	data, _, _ := generation.Inline(call.Display)
	picture := toolsapp.PictureOf(data, file, 0)
	if strings.HasPrefix(strings.TrimSpace(call.Result), visiontools.Loaded) {
		return &toolsapp.Shown{Head: render.Dim("Shown to the agent", look), Pictures: toolsapp.Pictures(picture), Open: true}
	}
	var r struct {
		Analysis string `json:"analysis"`
		Scale    string `json:"scale_note"`
	}
	if !call.Decode(&r) {
		// Oversized results saved to disk still have a thumbnail in call.Display, so delegate only the result text.
		return toolsapp.Saved(toolsapp.Call{Result: call.Result}, look)
	}
	if r.Scale != "" {
		r.Analysis = strings.TrimPrefix(r.Analysis, "["+r.Scale+"] ")
	}
	lines := toolsapp.Text(r.Analysis)
	head := strs.Count(len(lines), "line")
	if picture != nil {
		head = "Image · " + head
	}
	return &toolsapp.Shown{Head: render.Dim(head, look), Rows: lines, Pictures: toolsapp.Pictures(picture),
		Open: picture != nil || len(lines) <= openRows}
}

// video renders the video analysis output.
func video(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Analysis string `json:"analysis"`
	}
	if !call.Decode(&r) {
		return nil
	}
	lines := toolsapp.Text(r.Analysis)
	return &toolsapp.Shown{Head: render.Dim(strs.Count(len(lines), "line"), look), Rows: lines, Open: len(lines) <= openRows}
}
