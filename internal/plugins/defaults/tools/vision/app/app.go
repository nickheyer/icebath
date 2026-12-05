// Package app shows vision_analyze and video_analyze calls in a window: the image or video beside the title, and below it the image
// with the analysis.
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

// views shows the vision tools.
type views struct{}

func (v views) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: visiontools.Image, Line: imageLine, Result: v.image},
		{Tool: visiontools.Video, Result: video},
	}
}

// looked has an image call's arguments: the image location and its zoom region.
type looked struct {
	Source string `json:"image_url"`
	Region []any  `json:"region"`
}

// The image looked at, an image given inline said as such, and the region zoomed into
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

// image shows the image with the helper model's analysis, or with a note that the agent received the image directly.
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
		// A result that was too long for the session was saved to a file, and the guard leaves it to a view with a picture in its call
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

// video shows the helper model's video analysis.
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
