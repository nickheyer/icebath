// How a window shows vision_analyze and video_analyze: the image or video looked at beside the title, and under it the picture of the
// image with what was seen in it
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

// Most rows a result shows open before it folds
const openRows = 12

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

// Views of the vision tools
type views struct{}

func (v views) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: visiontools.Image, Line: imageLine, Result: v.image},
		{Tool: visiontools.Video, Result: video},
	}
}

// What an image call was given: where the image is and the region it zooms into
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

// The image drawn with what the helper model saw in it, or with the word that the agent was handed it to see itself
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
		// A result too long for the session that went to a file, which the guard leaves to a view whose call carries a picture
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

// What the helper model saw in the video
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
