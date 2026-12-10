package promptcache

import (
	"encoding/json"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The split of a sent request into what its cache holds and what is billed as plain input on every replay counts each picture at the image
// price it is given, on its own side of the last cache marker: a learned price moves each side by the difference for the pictures on that
// side (owner's item 4; the prompt cache sizes a request at the learned price of its route)
func TestTheCacheSplitPricesEachPictureOnItsSide(t *testing.T) {
	t.Parallel()
	picture := func(text string) map[string]any {
		return map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,iVBORw0KGgo="}, "text": text}
	}
	for _, c := range []struct {
		name string
		body map[string]any
		// Pictures before and after the last cache marker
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
					t.Errorf("at %d tokens an image the split is %d cached and %d plain, not %d and %d", learned, cached, plain,
						cachedFlat+int64(c.cached)*shift, plainFlat+int64(c.plain)*shift)
				}
			}
		})
	}
}
