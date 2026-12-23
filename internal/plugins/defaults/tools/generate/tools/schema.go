package tools

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/generation/shape"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

func promptProperty() map[string]any {
	return tools.Property("string", "The text prompt describing the desired image (text-to-image) or the edit to apply (image-to-image). Be detailed and descriptive.")
}

func aspectProperty() map[string]any {
	return map[string]any{"type": "string", "enum": generation.Aspects, "default": generation.DefaultAspect,
		"description": "The generated image's aspect ratio. 'landscape' is 16:9 wide, 'portrait' is 16:9 tall, 'square' is 1:1."}
}

func modelProperty() map[string]any {
	return tools.Property("string", "Model ID for this call only, from the service's model list. Omit to use the configured model.")
}

// imageSchema returns the fallback schema for image_generate before a service is active.
func imageSchema() map[string]any {
	return tools.Schema("Generate or edit images with the configured model. Edit/reference capabilities are rendered at serving time.", []string{"prompt"},
		map[string]any{"prompt": promptProperty(), "aspect_ratio": aspectProperty(), "model": modelProperty()})
}

// control returns the schema property for creative control name, or a generic description if unspecified.
func control(takes generation.ImageTakes, name string) map[string]any {
	properties, _ := takes.Arguments["properties"].(map[string]any)
	if property, ok := properties[name].(map[string]any); ok {
		return property
	}
	return map[string]any{"description": "Value for the service's " + name + " control. The service refuses a value it does not accept."}
}

// references builds the array schema for reference image URLs, capping maxItems unless shape.Uncapped.
func references(most int, description string) map[string]any {
	out := map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": description}
	if most != shape.Uncapped {
		out["maxItems"] = most
	}
	return out
}

// limit formats a ", up to N" suffix unless most is shape.Uncapped.
func limit(most int) string {
	if most == shape.Uncapped {
		return ""
	}
	return fmt.Sprintf(", up to %d", most)
}

// imageSchemaFor builds the image_generate schema tailored to takes.
func imageSchemaFor(takes generation.ImageTakes) map[string]any {
	properties := map[string]any{"prompt": promptProperty(), "aspect_ratio": aspectProperty(), "model": modelProperty()}
	lead, edit := "Generate images from text with the configured model (it cannot edit images).", ""
	if takes.Edits {
		refs := ""
		if takes.Style {
			lead, edit = "Generate images, optionally styled on reference images, via configured model.", "Pass style references in image_url. "
			properties["prompt"] = tools.Property("string", "The subject and scene to generate. Be detailed and descriptive, since reference images supply only the look.")
			properties["image_url"] = tools.Property("string", "Style reference: its look is copied, the image itself is not edited. A public URL or an absolute local "+
				"file path. Describe the subject in the prompt. Omit for text-to-image.")
			refs = "More style references" + limit(takes.References) + ". URLs or absolute local paths."
		} else {
			lead, edit = "Generate or edit images using the configured image model.", "Pass image_url to edit / transform an existing image. "
			if takes.References > 1 {
				lead = "Generate or edit images (with reference images) using the configured model."
			}
			properties["image_url"] = tools.Property("string", "Source image to edit/transform (image-to-image). A public URL or an absolute local file path from "+
				"the conversation. Omit for text-to-image.")
			refs = "Additional reference images (style, character, or composition) guiding an edit" + limit(takes.References) +
				". URLs or absolute local paths."
		}
		if takes.References > 1 {
			properties["reference_image_urls"] = references(takes.References, refs)
		}
	}
	if takes.Upscale {
		properties["upscale"] = tools.Property("boolean", "Post-generation high-resolution pass with the service's upscaler (extra cost/latency), off by default. "+
			"A creative enhancer that can alter fine detail (rendered text, faces), so use it only when resolution matters more than fidelity.")
	}
	for _, name := range takes.Controls {
		properties[name] = control(takes, name)
	}
	// Include service-specific arguments validated at call time.
	own := takes.Properties()
	for name, property := range own {
		properties[name] = property
	}
	arguments := ""
	if len(own) > 0 {
		arguments = "The configured service also accepts " + strs.And(slices.Sorted(maps.Keys(own))) + ". Omit them to use the configured defaults. "
	}
	return tools.Schema(lead+" "+edit+arguments+"Use this rather than calling image APIs or scripts directly. Returns the result in the `image` field, "+
		"a URL or an absolute file path. Reference it in your response using the current platform's file-delivery convention.", []string{"prompt"},
		properties)
}

// upscaleSchema builds the image_upscale schema for supported scale factors.
func upscaleSchema(factors []int) map[string]any {
	factor := map[string]any{"type": "integer", "minimum": 2, "description": "Upscale multiplier. Omit to use the service default."}
	if len(factors) > 0 {
		factor = map[string]any{"type": "integer", "enum": factors, "default": factors[0],
			"description": fmt.Sprintf("Upscale multiplier. Omit for %dx.", factors[0])}
	}
	return tools.Schema("Upscale an existing image with the configured image service to produce a higher-resolution, sharper copy in the image cache. "+
		"Returns the result in the `image` field (a URL or absolute file path). Reference it using the current platform's file-delivery convention.",
		[]string{"image_url"}, map[string]any{
			"image_url": tools.Property("string", "The image to upscale: a public URL or an absolute local file path from the conversation."),
			"factor":    factor,
			"prompt":    tools.Property("string", "Description of the image's content, used by some upscalers for sharpening. Optional."),
		})
}

// Base description for video_generate across all services.
const videoDescription = "Generate video from text, a still image or reference images (configured model). Pass `image_url` to animate an image or " +
	"`reference_image_urls` for reference-to-video. Video edit/extend workflows are not part of this unified surface, so use a dedicated provider-specific " +
	"tool when one is available. The user configures the service and default model in /videos, and `model` overrides the model for one call. Long-running generations " +
	"may take 30 seconds to several minutes, and the call blocks until the video is ready. Returns the result in the `video` field, either an HTTP URL or an " +
	"absolute file path. Reference it in your response using the current platform's file-delivery convention."

func videoProperties() map[string]map[string]any {
	return map[string]map[string]any{
		"prompt":       tools.Property("string", "Text instruction describing the desired video, motion, subject, style, camera movement, etc."),
		"model":        modelProperty(),
		"duration":     tools.Property("integer", "Desired video duration in seconds. Providers clamp to their supported range. Omit for the provider default."),
		"aspect_ratio": {"type": "string", "enum": generation.VideoAspects, "description": "Output aspect ratio.", "default": generation.DefaultVideoAspect},
		"resolution":   {"type": "string", "enum": generation.VideoResolutions, "description": "Output resolution.", "default": generation.DefaultVideoResolution},
	}
}

// videoSchema returns the fallback schema for video_generate.
func videoSchema() map[string]any {
	properties := map[string]any{}
	for name, property := range videoProperties() {
		properties[name] = property
	}
	return tools.Schema(videoDescription, []string{"prompt"}, properties)
}

// videoSchemaFor builds the video_generate schema tailored to takes and model capabilities.
func videoSchemaFor(takes generation.VideoTakes, model *generation.Model) map[string]any {
	static := videoProperties()
	parts := []string{videoDescription}
	// Merge model-specific modalities with service-level fallbacks.
	modalities := takes.Modalities
	if model != nil && len(model.Modalities) > 0 {
		modalities = slices.Clone(model.Modalities)
		for _, covered := range takes.Modalities {
			if !slices.Contains(modalities, covered) {
				modalities = append(modalities, covered)
			}
		}
	}
	stills, text := slices.Contains(modalities, "image"), slices.Contains(modalities, "text")
	switch {
	case stills && !text:
		parts = append(parts, "- image-to-video only: image_url is REQUIRED")
	case !stills:
		parts = append(parts, "- text-to-video only (no image input)")
	}
	for _, note := range takes.Notes {
		parts = append(parts, "- "+note)
	}
	properties := map[string]any{"prompt": static["prompt"], "model": static["model"]}
	if stills {
		properties["image_url"] = tools.Property("string", "Public HTTPS URL for a still image to animate (image-to-video). Omit for text-to-video.")
	}
	if takes.References > 0 {
		properties["reference_image_urls"] = references(takes.References, "Public HTTPS reference image URLs (style or character refs)"+
			limit(takes.References)+".")
	}
	lo, hi := takes.MinDuration, takes.MaxDuration
	if model != nil && model.MaxDuration > 0 {
		lo, hi = model.MinDuration, model.MaxDuration
	}
	duration := static["duration"]
	if lo > 0 && hi > 0 {
		duration = map[string]any{"type": "integer", "minimum": lo, "maximum": hi,
			"description": fmt.Sprintf("Video duration in seconds (%d-%d). Omit for the provider default.", lo, hi)}
	}
	if model != nil && len(model.Durations) > 0 {
		duration = map[string]any{"type": "integer", "enum": model.Durations,
			"description": "Video duration in seconds from the model's supported values. Omit for the provider default."}
	}
	properties["duration"] = duration
	aspect, resolution := static["aspect_ratio"], static["resolution"]
	if len(takes.Aspects) > 0 {
		aspect = listed(takes.Aspects, "Output aspect ratio.", generation.DefaultVideoAspect)
	}
	if len(takes.Resolutions) > 0 {
		resolution = listed(takes.Resolutions, "Output resolution.", generation.DefaultVideoResolution)
	}
	properties["aspect_ratio"], properties["resolution"] = aspect, resolution
	if takes.Negative {
		properties["negative_prompt"] = tools.Property("string", "Content to avoid in the output.")
	}
	if takes.Audio {
		properties["audio"] = tools.Property("boolean", "Enable native audio generation (affects pricing tier).")
	}
	if takes.Seed {
		properties["seed"] = tools.Property("integer", "Seed for reproducible outputs.")
	}
	if takes.Upscale {
		properties["upscale"] = tools.Property("boolean", "High-resolution pass via the backend's video upscaler (extra cost/latency). Omit for native resolution.")
	}
	if takes.AudioAlways && !takes.Audio {
		parts = append(parts, "- audio: native stereo audio is generated with every video (always on, with no toggle), so describe the desired sound in the prompt")
	}
	return tools.Schema(strings.Join(parts, "\n"), []string{"prompt"}, properties)
}

// listed builds a string enum property, setting default when fallback is in values.
func listed(values []string, description, fallback string) map[string]any {
	out := map[string]any{"type": "string", "enum": values, "description": description}
	if slices.Contains(values, fallback) {
		out["default"] = fallback
	}
	return out
}
