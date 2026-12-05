package auxiliary

import (
	"context"
	"slices"
	"strings"

	"github.com/spf13/cast"
	"google.golang.org/protobuf/proto"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How images reach the main model
const (
	// As they are when the model sees images, otherwise described by a helper model
	ImagesAuto   = "auto"
	ImagesNative = "native"
	// Always described by a helper model
	ImagesText = "text"
)

// Kinds whose tool results take images, whatever their models
var toolMedia = []string{"openrouter", "vertex", "bedrock", "anthropic", "openai-codex", "openai-api", "azure-foundry"}

// toolMediaRefused lists the kinds, and the model makers on an aggregator, that refuse images inside tool results even for models that see
// images.
var toolMediaRefused = []string{"opencode-go", "xiaomi"}

// ToolMedia is the request part a provider's refusal of images inside tool results is kept under in a model's learned facts
// (provider.Facts.Refused), with the remedy drop. After that, images that a tool returns are described to the model instead.
const ToolMedia = "tool_media"

// toolMediaFields lists the request paths whose learned refusal means a model takes no images inside tool results: ToolMedia, and the
// function response parts that the Gemini wire learns its refusals under.
var toolMediaFields = []string{ToolMedia, "contents.parts.functionResponse.parts"}

// Sees reports whether the route's model sees images, and whether that is known. The facts come from the profile's overrides, the
// provider's listing, the provider's past replies, the models.dev registry, and for a model on this computer the server itself.
func (c *Client) Sees(ctx context.Context, route provider.Route) (bool, bool) {
	if route.Model == "" {
		return false, false
	}
	catalog := c.Tasks.catalog()
	if catalog == nil {
		return false, false
	}
	facts := catalog.Facts(ctx, c.Config, route)
	if len(facts.Inputs) == 0 {
		return false, false
	}
	return facts.Takes("image"), true
}

// RefusedToolImages records that the route's provider refused images inside a tool result for the route's model, so tools' images are
// described to it after that.
func (c *Client) RefusedToolImages(route provider.Route) {
	if catalog := c.Tasks.catalog(); catalog != nil {
		catalog.Learn(c.Config, route, func(learned *provider.Facts) { learned.Refuse(ToolMedia, provider.RemedyDrop) })
	}
}

// Whether the images a message hands the main model reach it as they are, rather than being left out for it, as Shown sends them
func (c *Client) TakesImages(ctx context.Context) bool {
	return c.mode(ctx) == ImagesNative
}

// Whether images a tool hands back go to the main model as they are, rather than being described to it by the vision task
func (c *Client) NativeImages(ctx context.Context) bool {
	return c.mode(ctx) == ImagesNative && c.toolImages(ctx, c.Main)
}

// How images reach the main model this turn: as they are when the setting says so, or when left to icebath for a model that sees and no
// vision model of its own is set. Otherwise as the vision task's descriptions
func (c *Client) mode(ctx context.Context) string {
	switch c.ImageInput {
	case ImagesNative, ImagesText:
		return c.ImageInput
	}
	if c.visionPinned() {
		return ImagesText
	}
	if sees, known := c.Sees(ctx, c.Main); known && sees {
		return ImagesNative
	}
	return ImagesText
}

// Whether the vision task names its own provider, model or endpoint, which then sees every image
func (c *Client) visionPinned() bool {
	task, ok := c.Tasks.Task("vision")
	return ok && c.settings(task).explicit()
}

// toolImages reports whether the route accepts images inside tool results. It is false after the provider refused them for the model, and
// on a kind or a model maker that refuses them. It is true on a kind with image tool results for every model or with models that see
// images in tool messages. Otherwise it is true when the model is known to see images.
func (c *Client) toolImages(ctx context.Context, route provider.Route) bool {
	if route.Model == "" || slices.Contains(toolMediaRefused, route.Spec) {
		return false
	}
	var facts provider.Facts
	if catalog := c.Tasks.catalog(); catalog != nil {
		facts = catalog.Facts(ctx, c.Config, route)
	}
	for _, field := range toolMediaFields {
		if !facts.Sends(field) {
			return false
		}
	}
	if spec, ok := c.Providers.RouteSpec(route); ok && spec.Aggregator && slices.Contains(toolMediaRefused, strings.ToLower(facts.Vendor)) {
		return false
	}
	if slices.Contains(toolMedia, route.Spec) {
		return true
	}
	if spec, ok := c.Providers.RouteSpec(route); ok && (spec.Vision || spec.VisionToolMessages) {
		return true
	}
	return len(facts.Inputs) > 0 && facts.Takes("image")
}

// Messages as the main model gets them. Images of the turn under way always go. Earlier ones only for the most recent keep of them, in
// batches of keep so the prompt cache holds between turns, and none at all where the model can't take them. A message whose images are left
// out says so in its text
func (c *Client) Shown(ctx context.Context, messages []*sessionsv1.Message, keep int) []*sessionsv1.Message {
	if !slices.ContainsFunc(messages, func(message *sessionsv1.Message) bool { return len(message.GetMedia()) > 0 }) {
		return messages
	}
	sees := c.mode(ctx) == ImagesNative
	tools := sees && c.toolImages(ctx, c.Main)
	turn := len(messages)
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].GetRole() == sessionsv1.Role_ROLE_USER {
			turn = i
			break
		}
	}
	total := 0
	for _, message := range messages[:turn] {
		total += len(message.GetMedia())
	}
	from := 0
	if keep <= 0 {
		from = total
	} else if total > keep {
		from = (total - keep) / keep * keep
	}
	out := make([]*sessionsv1.Message, len(messages))
	slot := 0
	for i, message := range messages {
		out[i] = message
		count := len(message.GetMedia())
		if count == 0 {
			continue
		}
		first := slot
		slot += count
		takes := sees
		if message.GetRole() == sessionsv1.Role_ROLE_TOOL {
			takes = tools
		}
		if takes && (i >= turn || first >= from) {
			continue
		}
		note := "[" + strs.Count(count, "image") + " no longer shown]"
		if !takes {
			note = "[" + strs.Count(count, "image") + " left out: the model in use can't take images here]"
		}
		dropped := proto.CloneOf(message)
		dropped.Media = nil
		dropped.Text = strings.TrimSpace(dropped.GetText() + "\n\n" + note)
		out[i] = dropped
	}
	return out
}

// Temperature the image task is told, its setting held between 0 and 2 by its bounds
func VisionTemperature(cfg *config.Config) float64 {
	return cast.ToFloat64(cfg.Get(Task{Name: auxiliaryconfig.Vision}.Key(auxiliaryconfig.Temperature)))
}
