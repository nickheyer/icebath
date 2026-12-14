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

// views renders tool output cards for image and video generation.
type views struct{}

// Views registers result renderers for image_generate, image_upscale, and video_generate.
func (v *views) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: generatetools.Image, Result: v.picture},
		{Tool: generatetools.Upscale, Result: v.picture},
		{Tool: generatetools.Video, Result: film},
	}
}

// result decodes the display fields from an image or video tool output.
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

// head formats the card header line with provider, model, modality, and duration.
func head(kind string, r result, look theme.Theme) string {
	var about []string
	for _, part := range []string{render.CleanLine(r.Provider), render.CleanLine(r.Model)} {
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

// picture renders a generated or upscaled image card with metadata rows.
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
	shown.Rows = savedRows(r, r.Image, width, look, render.Fact{Label: "In the sandbox", Value: render.CleanLine(r.Visible)},
		render.Fact{Label: "Revised prompt", Value: render.CleanLine(r.Revised)})
	return shown
}

// savedRows formats saved paths, public URLs, extra metadata facts, and storage notices.
func savedRows(r result, file string, width int, look theme.Theme, more ...render.Fact) []string {
	file = render.CleanLine(file)
	public := ""
	if cleanPublic := render.CleanLine(r.Public); cleanPublic != file {
		public = cleanPublic
	}
	facts := append([]render.Fact{{Label: "Saved", Value: file}, {Label: "Public", Value: public}}, more...)
	var notice []string
	for _, line := range toolsapp.Text(r.Notice) {
		notice = append(notice, render.Dim(line, look))
	}
	return render.Blocks(render.Facts(facts, width, look), notice)
}

// film renders a generated video card with metadata rows.
func film(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r result
	if !call.Decode(&r) || !r.Success {
		return toolsapp.Failure(call, look)
	}
	shown := &toolsapp.Shown{Head: head("Video", r, look), Open: true}
	shown.Rows = savedRows(r, r.Video, width, look)
	return shown
}
