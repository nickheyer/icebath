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

// views draws the results from the image and video tools.
type views struct{}

// Views returns the image and video views. The window draws the image that image_generate made or image_upscale enlarged with the
// terminal graphics protocol, under a line with the provider and the model and above the saved path. A video from video_generate, or from
// any tool that returns a video envelope, shows that line and the saved path.
func (v *views) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: generatetools.Image, Result: v.picture},
		{Tool: generatetools.Upscale, Result: v.picture},
		{Tool: generatetools.Video, Result: film},
	}
}

// result is the part of a tool result that the window shows.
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

// head returns the head line: the result kind, then the provider, the model, the source and the duration when the result has them.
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
	return render.Heading(kind, look) + render.Dim(" · "+strings.Join(about, " · "), look)
}

// picture draws the image with the saved path under it. A result that does not decode or did not succeed shows as a failure.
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
	shown.Rows = savedRows(r, r.Image, width, look, render.Fact{Label: "In the sandbox", Value: r.Visible},
		render.Fact{Label: "Revised prompt", Value: strings.TrimSpace(r.Revised)})
	return shown
}

// savedRows returns the rows under a made image or video at the width: where it is saved, its public address and the extra facts as kit facts,
// then the storage notice.
func savedRows(r result, file string, width int, look theme.Theme, more ...render.Fact) []string {
	public := ""
	if r.Public != file {
		public = r.Public
	}
	facts := append([]render.Fact{{Label: "Saved", Value: file}, {Label: "Public", Value: public}}, more...)
	var notice []string
	for _, line := range toolsapp.Text(r.Notice) {
		notice = append(notice, render.Dim(line, look))
	}
	return render.Blocks(render.Facts(facts, width, look), notice)
}

// film shows the video head line and the saved path. A result that does not decode or did not succeed shows as a failure.
func film(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r result
	if !call.Decode(&r) || !r.Success {
		return toolsapp.Failure(call, look)
	}
	shown := &toolsapp.Shown{Head: head("Video", r, look), Open: true}
	shown.Rows = savedRows(r, r.Video, width, look)
	return shown
}
