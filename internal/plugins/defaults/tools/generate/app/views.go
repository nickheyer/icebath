package app

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/generation"
	generatetools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/generate/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Views of what the image and video tools made
type views struct{}

// The image that image_generate made or image_upscale enlarged is drawn in the window as its terminal draws images, under a line naming what
// made it and above where it is kept. A video, from video_generate or any tool handing back a video's envelope, is that line and where the
// video is
func (v *views) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: generatetools.Image, Result: v.picture},
		{Tool: generatetools.Upscale, Result: v.picture},
		{Tool: generatetools.Video, Result: film},
	}
}

// What a result says, as far as the window shows it
type result struct {
	Success  bool    `json:"success"`
	Image    string  `json:"image"`
	Cached   string  `json:"cached_image"`
	Video    string  `json:"video"`
	Model    string  `json:"model"`
	Provider string  `json:"provider"`
	Modality string  `json:"modality"`
	Duration float64 `json:"duration"`
	Visible  string  `json:"agent_visible_image"`
	Revised  string  `json:"revised_prompt"`
	Notice   string  `json:"storage_notice"`
	Public   string  `json:"public_url"`
}

// Line naming what made the result
func head(kind string, r result, look theme.Theme) string {
	var about []string
	for _, part := range []string{r.Provider, r.Model} {
		if part != "" {
			about = append(about, part)
		}
	}
	if r.Modality == "image" {
		about = append(about, "from an image")
	}
	if r.Modality == "reference" {
		about = append(about, "from references")
	}
	if r.Duration > 0 {
		about = append(about, strs.Span(time.Duration(r.Duration*float64(time.Second)).Round(time.Second)))
	}
	return render.Heading(kind, look) + render.Dim("  "+strings.Join(about, " · "), look)
}

// The image drawn with where it is kept under it. A result that is no image the tool made reads as its failure
func (v *views) picture(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r result
	if !call.Decode(&r) || !r.Success {
		return toolsapp.Failure(call, look)
	}
	shown := &toolsapp.Shown{Head: head("Image", r, look), Open: true}
	if data, _, err := generation.Inline(call.Display); err == nil {
		kept := r.Image
		if filepath.IsAbs(r.Cached) {
			kept = r.Cached
		}
		shown.Pictures = toolsapp.Pictures(toolsapp.PictureOf(data, kept, 0))
	}
	lines := []string{r.Image, sandbox(r.Visible)}
	if r.Public != r.Image {
		lines = append(lines, r.Public)
	}
	for _, line := range append(lines, revised(r.Revised), r.Notice) {
		if line = strings.TrimSpace(line); line != "" {
			shown.Rows = append(shown.Rows, render.Truncate(render.Dim(line, look), max(width-2, 8), look))
		}
	}
	return shown
}

// Path the agent's commands see the image at, said under its own
func sandbox(path string) string {
	if path == "" {
		return ""
	}
	return "In the sandbox: " + path
}

func revised(prompt string) string {
	if prompt == "" {
		return ""
	}
	return "Revised prompt: " + prompt
}

// Line of the video and where it is. A result that is no video the tool made reads as its failure
func film(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r result
	if !call.Decode(&r) || !r.Success {
		return toolsapp.Failure(call, look)
	}
	shown := &toolsapp.Shown{Head: head("Video", r, look), Open: true}
	lines := []string{r.Video}
	if r.Public != r.Video {
		lines = append(lines, r.Public)
	}
	for _, line := range append(lines, r.Notice) {
		if line = strings.TrimSpace(line); line != "" {
			shown.Rows = append(shown.Rows, render.Truncate(render.Dim(line, look), max(width-2, 8), look))
		}
	}
	return shown
}
