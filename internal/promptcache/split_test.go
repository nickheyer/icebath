package promptcache

import (
	"encoding/json"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Verify Split scales cached and uncached token estimates by the provided per-image token price on each side of the last marker.
func TestTheCacheSplitPricesEachPictureOnItsSide(t *testing.T) {
	t.Parallel()
	picture := func(text string) map[string]any {
		return map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,iVBORw0KGgo="}, "text": text}
	}
	for _, c := range []struct {
		name string
		body map[string]any
		// Image counts before and after the last cache marker
		cached, plain int
	}{
		{name: "marked", cached: 2, plain: 1, body: map[string]any{"system": "You read screenshots.", "messages": []any{
			map[string]any{"role": "user", "content": []any{picture("first"), picture("second")}},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Two charts.",
				"cache_control": map[string]any{"type": "ephemeral"}}}},
			map[string]any{"role": "user", "content": []any{picture("third")}}}}},
		{name: "unmarked", cached: 3, plain: 0, body: map[string]any{"messages": []any{
			map[string]any{"role": "user", "content": []any{picture("first"), picture("second")}},
			map[string]any{"role": "user", "content": []any{picture("third")}}}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			raw, err := json.Marshal(c.body)
			if err != nil {
				t.Fatal(err)
			}
			sent := &provider.Sent{Mode: provider.ModeAnthropicMessages, Body: raw}
			cachedFlat, plainFlat := Split(sent, provider.ImageTokens)
			for _, learned := range []int{4000, 1000} {
				cached, plain := Split(sent, learned)
				shift := int64(learned - provider.ImageTokens)
				if cached != cachedFlat+int64(c.cached)*shift || plain != plainFlat+int64(c.plain)*shift {
					t.Errorf("imageTokens=%d: got (%d cached, %d plain), want (%d, %d)", learned, cached, plain,
						cachedFlat+int64(c.cached)*shift, plainFlat+int64(c.plain)*shift)
				}
			}
		})
	}
}
