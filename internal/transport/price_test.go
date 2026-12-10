package transport

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The rough size of a request body counts each picture at the image price it is given, in every shape a wire carries a picture in, so a
// learned price moves the size by the difference for each picture and nothing else (owner's item 4; upstream agent/image_token_cost.py, one
// learned price per route in every estimate)
func TestEachPictureOfARequestIsPricedAtTheImagePrice(t *testing.T) {
	t.Parallel()
	data := "data:image/png;base64,iVBORw0KGgo="
	for _, c := range []struct {
		name     string
		body     map[string]any
		pictures int
	}{
		{name: "chat completions", pictures: 2, body: map[string]any{"messages": []any{
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "What changed between these?"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": data}},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": data}}}}}}},
		{name: "messages with a system prompt", pictures: 1, body: map[string]any{"system": "You read screenshots.", "messages": []any{
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "image", "source": map[string]any{"type": "base64",
				"media_type": "image/png", "data": "iVBORw0KGgo="}}}}}}},
		{name: "responses", pictures: 1, body: map[string]any{"instructions": "Be brief.", "input": []any{
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_image", "image_url": data}}}}}},
		{name: "converse", pictures: 1, body: map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"image": map[string]any{"format": "png", "source": map[string]any{"bytes": "iVBORw0KGgo="}}}}}}}},
		{name: "native contents", pictures: 2, body: map[string]any{"contents": []any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": "iVBORw0KGgo="}},
			map[string]any{"inlineData": map[string]any{"mimeType": "image/jpeg", "data": "/9j/4AAQ"}}}}}}},
		{name: "no picture", pictures: 0, body: map[string]any{"messages": []any{map[string]any{"role": "user", "content": "Hello there."}}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			flat := Tokens(c.body, provider.ImageTokens)
			for _, learned := range []int{4000, 1000, 1500} {
				if got, want := Tokens(c.body, learned), flat+c.pictures*(learned-provider.ImageTokens); got != want {
					t.Errorf("at %d tokens an image the body of %d pictures came to %d tokens, not %d", learned, c.pictures, got, want)
				}
			}
		})
	}
}
