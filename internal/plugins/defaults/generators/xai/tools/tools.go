package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/generation"
	xaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/xai/config"
	xaigenerate "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/xai/generate"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Tool names for xAI video editing and extension.
const (
	Edit   = "xai_video_edit"
	Extend = "xai_video_extend"
)

type registrant struct {
	services *xaigenerate.Services
	// guard enforces file access restrictions on tool inputs.
	guard *tools.Registry
}

func Register(registry *tools.Registry, services *xaigenerate.Services) {
	registry.Register(registrant{services: services, guard: registry})
}

// videoURL is the schema property of the source video URL, built on first use.
var videoURL = sync.OnceValue(func() map[string]any {
	return tools.Property("string", "The source video's public HTTPS MP4 URL: the `video` or `public_url` from an earlier xAI result.")
})

// schema builds the JSON schema for an xAI video operation.
func schema(verb, noun, action string, extra map[string]any) map[string]any {
	properties := map[string]any{
		"prompt":    tools.Property("string", "Instruction for how xAI should "+action+" the source video."),
		"video_url": videoURL(),
	}
	for name, property := range extra {
		properties[name] = property
	}
	return tools.Schema(fmt.Sprintf("%s an existing video with xAI. This is separate from `video_generate` because video %s is provider-specific. "+
		"`video_url` must be the public HTTPS MP4 URL from an earlier xAI result (`video` or `public_url` on files-cdn).", verb, noun), []string{"prompt", "video_url"}, properties)
}

// extensionDuration builds the duration schema property, bounded by most if known.
func extensionDuration(most int) map[string]any {
	if most > 0 {
		return map[string]any{"type": "integer", "minimum": 1, "maximum": most,
			"description": fmt.Sprintf("Extension duration in seconds (1-%d). Omit for xAI's default.", most)}
	}
	return tools.Property("integer", "Extension duration in seconds. Omit for xAI's default.")
}

func (r registrant) Tools() []tools.Def {
	check := func(env *tools.Env) bool {
		return generation.On(env.Config, generation.Video) && generation.Chosen(env.Config, generation.Video) == xaiconfig.Name && r.services.Ready(env.Config)
	}
	// Keep full tool output in transcript previews so the video card renders properly.
	whole := tools.Preview{Whole: true}
	return []tools.Def{
		{Name: Edit, Toolset: "video_gen", Title: "Edit video", About: "Edit an existing xAI video", Group: "Videos",
			Icon: tools.IconEdit, Subject: "prompt", View: generation.VideoTool, ViewKind: tools.ViewMediaVideo,
			Schema: schema("Edit", "editing", "modify", nil), Handler: r.edit, Returns: generation.Returned("video"),
			Check: check, Lacks: lacks, Unfocused: true, Preview: whole},
		{Name: Extend, Toolset: "video_gen", Title: "Extend video", About: "Extend an existing xAI video", Group: "Videos",
			Icon: tools.IconEdit, Subject: "prompt", View: generation.VideoTool, ViewKind: tools.ViewMediaVideo,
			Schema: schema("Extend", "extension", "continue", map[string]any{"duration": extensionDuration(0)}),
			Dynamic: func(env *tools.Env) map[string]any {
				return schema("Extend", "extension", "continue", map[string]any{"duration": extensionDuration(r.services.ExtensionLimit(env.Config))})
			}, Handler: r.extend, Returns: generation.Returned("video"), Check: check, Lacks: lacks, Unfocused: true, Preview: whole},
	}
}

func (r registrant) edit(ctx context.Context, call *tools.Call) string {
	return r.run(call, "edit", func(job *generation.Job, prompt, video string) generation.Result {
		return r.services.Edit(ctx, job, prompt, video)
	})
}

func (r registrant) extend(ctx context.Context, call *tools.Call) string {
	seconds := generation.Whole(call.Args["duration"])
	return r.run(call, "extend", func(job *generation.Job, prompt, video string) generation.Result {
		return r.services.Extend(ctx, job, prompt, video, seconds)
	})
}

// run validates inputs and active video provider config before executing operation.
func (r registrant) run(call *tools.Call, operation string, do func(job *generation.Job, prompt, video string) generation.Result) string {
	prompt, _ := call.Args["prompt"].(string)
	video, _ := call.Args["video_url"].(string)
	prompt, video = strings.TrimSpace(prompt), strings.TrimSpace(video)
	lower := strings.ToLower(video)
	switch {
	case prompt == "":
		return tools.ErrorResult(fmt.Errorf("prompt is required for xAI video %s", operation))
	case !strings.HasPrefix(lower, "https://"):
		return tools.ErrorResult(errors.New("video_url must be a public HTTPS MP4 URL (the `video` or `public_url` from an earlier xAI result)"))
	case !generation.On(call.Env.Config, generation.Video) || generation.Chosen(call.Env.Config, generation.Video) != xaiconfig.Name:
		return tools.JSON(map[string]any{"success": false, "error": "Editing and extending videos requires Videos enabled with xAI selected in /videos.",
			"error_type": "provider_not_configured", "provider": xaiconfig.Name})
	}
	cfg := call.Env.Config
	result := do(&generation.Job{Config: cfg, Guard: func(path string) string { return r.guard.Unreadable(cfg, path) }}, prompt, video)
	if !result.OK {
		result.Prompt = strs.Filled(result.Prompt, prompt)
	}
	return tools.JSON(result.Envelope(generation.Video))
}

// lacks describes why the xAI video tools are currently unavailable.
func lacks(*tools.Env) string {
	return "Requires Videos enabled with xAI selected in /videos and an xAI account connected."
}
