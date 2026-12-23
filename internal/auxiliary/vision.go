package auxiliary

import (
	"context"
	"slices"
	"strings"

	"github.com/spf13/cast"
	"google.golang.org/protobuf/proto"

	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Image input modes for the session's main model.
const (
	// Send images directly when supported; otherwise describe them via a vision helper model.
	ImagesAuto   = "auto"
	ImagesNative = "native"
	// Always describe images via a vision helper model.
	ImagesText = "text"
)

// ToolMedia is the capability key recorded in learned model facts when a provider rejects images inside tool results.
const ToolMedia = "tool_media"

// toolMediaFields lists learned refusal keys indicating images are unsupported inside tool results.
var toolMediaFields = []string{ToolMedia, "contents.parts.functionResponse.parts"}

// Sees reports whether route's model supports image inputs and whether that capability is known.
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

// RefusedToolImages records that route's provider rejected images inside tool results for this model.
func (c *Client) RefusedToolImages(route provider.Route) {
	if catalog := c.Tasks.catalog(); catalog != nil {
		catalog.Learn(c.Config, route, func(learned *provider.Facts) { learned.Refuse(ToolMedia, provider.RemedyDrop) })
	}
}

// TakesImages reports whether user/assistant message images are sent natively to the main model.
func (c *Client) TakesImages(ctx context.Context) bool {
	return c.mode(ctx) == ImagesNative
}

// NativeImages reports whether images in tool results are sent natively to the main model.
func (c *Client) NativeImages(ctx context.Context) bool {
	return c.mode(ctx) == ImagesNative && c.toolImages(ctx, c.Main)
}

// mode resolves the effective image handling mode (native vs. text description) for the current turn.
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

// visionPinned reports whether the vision task is explicitly configured with its own provider or model.
func (c *Client) visionPinned() bool {
	task, ok := c.Tasks.Task("vision")
	return ok && c.settings(task).explicit()
}

// toolImages reports whether route accepts images inside tool results.
func (c *Client) toolImages(ctx context.Context, route provider.Route) bool {
	if route.Model == "" {
		return false
	}
	spec, hasSpec := c.Providers.RouteSpec(route)
	if hasSpec && spec.RefuseToolImages {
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
	if hasSpec && spec.Aggregator && facts.Vendor != "" {
		if vendor, ok := c.Providers.Spec(strings.ToLower(facts.Vendor)); ok && vendor.RefuseToolImages {
			return false
		}
	}
	if hasSpec && (spec.Vision || spec.VisionToolMessages) {
		return true
	}
	return len(facts.Inputs) > 0 && facts.Takes("image")
}

// Shown filters historical images in messages to keep at most keep recent prior images in prompt-cache-aligned
// batches while always keeping images in the current turn. Stripped images are replaced with a placeholder note.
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
		note := "[" + strs.Count(count, "image") + " omitted]"
		if !takes {
			note = "[" + strs.Count(count, "image") + " omitted: current model does not support images here]"
		}
		dropped := proto.CloneOf(message)
		dropped.Media = nil
		dropped.Text = strings.TrimSpace(dropped.GetText() + "\n\n" + note)
		out[i] = dropped
	}
	return out
}

// VisionTemperature returns the configured sampling temperature for the vision task.
func VisionTemperature(cfg *config.Config) float64 {
	return cast.ToFloat64(cfg.Get(Task{Name: auxiliaryconfig.Vision}.Key(auxiliaryconfig.Temperature)))
}
