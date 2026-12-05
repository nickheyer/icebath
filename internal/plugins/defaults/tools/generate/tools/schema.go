package tools

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/generate/shape"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

func promptProperty() map[string]any {
	return tools.Property("string", "The text prompt describing the desired image (text-to-image) or the edit to apply (image-to-image). Be detailed and descriptive.")
}

func aspectProperty() map[string]any {
	return map[string]any{"type": "string", "enum": generation.Aspects, "default": generation.DefaultAspect,
		"description": "The generated image's aspect ratio. 'landscape' is 16:9 wide, 'portrait' is 16:9 tall, 'square' is 1:1."}
}

// Schema of image_generate before the service in use is known
func imageSchema() map[string]any {
	return tools.Schema("Generate or edit images with the configured model. Edit/reference capabilities are rendered at serving time.", []string{"prompt"},
		map[string]any{"prompt": promptProperty(), "aspect_ratio": aspectProperty()})
}

// control returns the schema image_generate offers for one of the service's creative controls: the property its own arguments' schema
// states for it, otherwise any value, which the service checks.
func control(takes generation.ImageTakes, name string) map[string]any {
	properties, _ := takes.Arguments["properties"].(map[string]any)
	if property, ok := properties[name].(map[string]any); ok {
		return property
	}
	return map[string]any{"description": "Value for the service's " + name + " control. The service refuses a value it does not accept."}
}

// references returns the schema for a reference image list: limited to the service's stated count, unlimited for shape.Uncapped.
func references(most int, description string) map[string]any {
	out := map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": description}
	if most != shape.Uncapped {
		out["maxItems"] = most
	}
	return out
}

// limit words a picture count after a description, nothing for shape.Uncapped.
func limit(most int) string {
	if most == shape.Uncapped {
		return ""
	}
	return fmt.Sprintf(", up to %d", most)
}

// Schema of image_generate for what the model of the service in use takes: the arguments it can't use left out
func imageSchemaFor(takes generation.ImageTakes) map[string]any {
	properties := map[string]any{"prompt": promptProperty(), "aspect_ratio": aspectProperty()}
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
	// The service's declared arguments, checked against its schema when the tool is called
	own := takes.Properties()
	for name, property := range own {
		properties[name] = property
	}
	arguments := ""
	if len(own) > 0 {
		arguments = "The configured service also takes " + strs.And(slices.Sorted(maps.Keys(own))) + ". Omit them for the user's own values. "
	}
	return tools.Schema(lead+" "+edit+arguments+"Use this rather than calling image APIs or scripts directly. Returns the result in the `image` field, "+
		"a URL or an absolute file path. Reference it in your response using the current platform's file-delivery convention.", []string{"prompt"},
		properties)
}

// Schema of image_upscale for the factors the service in use enlarges by, any whole factor before it is known
func upscaleSchema(factors []int) map[string]any {
	factor := map[string]any{"type": "integer", "minimum": 2, "description": "How many times larger the picture becomes. Omit for the service's default."}
	if len(factors) > 0 {
		factor = map[string]any{"type": "integer", "enum": factors, "default": factors[0],
			"description": fmt.Sprintf("How many times larger the picture becomes. Omit for %dx.", factors[0])}
	}
	return tools.Schema("Upscale an existing image with the configured image service: a larger, sharper version of it, kept in the image cache. "+
		"Use it when a picture must be bigger or crisper than it was made. Returns the result in the `image` field, a URL or an absolute file "+
		"path. Reference it in your response using the current platform's file-delivery convention.", []string{"image_url"}, map[string]any{
		"image_url": tools.Property("string", "The image to upscale: a public URL or an absolute local file path from the conversation."),
		"factor":    factor,
		"prompt":    tools.Property("string", "Description of the image's content, used by some upscalers for sharpening. Optional."),
	})
}

// Description of video_generate whatever service is in use
const videoDescription = "Generate video from text, a still image or reference images (configured model). Pass `image_url` to animate an image or " +
	"`reference_image_urls` for reference-to-video. Video edit/extend workflows are not part of this unified surface, so use a dedicated provider-specific " +
	"tool when one is available. The user configures the backend and model family in /videos, and the agent does not pick them. Long-running generations " +
	"may take 30 seconds to several minutes, and the call blocks until the video is ready. Returns the result in the `video` field, either an HTTP URL or an " +
	"absolute file path. Reference it in your response using the current platform's file-delivery convention."

func videoProperties() map[string]map[string]any {
	return map[string]map[string]any{
		"prompt":       tools.Property("string", "Text instruction describing the desired video, motion, subject, style, camera movement, etc."),
		"duration":     tools.Property("integer", "Desired video duration in seconds. Providers clamp to their supported range. Omit for the provider default."),
		"aspect_ratio": {"type": "string", "enum": generation.VideoAspects, "description": "Output aspect ratio.", "default": generation.DefaultVideoAspect},
		"resolution":   {"type": "string", "enum": generation.VideoResolutions, "description": "Output resolution.", "default": generation.DefaultVideoResolution},
	}
}

// Schema of video_generate before the service in use is known
func videoSchema() map[string]any {
	properties := map[string]any{}
	for name, property := range videoProperties() {
		properties[name] = property
	}
	return tools.Schema(videoDescription, []string{"prompt"}, properties)
}

// Schema of video_generate for the service in use and the model the settings name: the description says what it makes videos from, the
// arguments are those it takes with the values it takes
func videoSchemaFor(takes generation.VideoTakes, model *generation.Model) map[string]any {
	static := videoProperties()
	parts := []string{videoDescription}
	// The model's own inputs, with any the service covers by sending the call to another of its models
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
	properties := map[string]any{"prompt": static["prompt"]}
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
			"description": "Video duration in seconds, one of the lengths the model takes. Omit for the provider default."}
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

// listed returns the schema for a text argument with the listed values, and the default when the list contains it.
func listed(values []string, description, fallback string) map[string]any {
	out := map[string]any{"type": "string", "enum": values, "description": description}
	if slices.Contains(values, fallback) {
		out["default"] = fallback
	}
	return out
}
