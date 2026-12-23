package tokenizers

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	tokenize "github.com/lotekrelay/icebath/v2/pkg/tokenizers"
	"github.com/lotekrelay/icebath/v2/pkg/tokenizers/chat"
)

// wordTokenizer counts one token per whitespace-separated word.
type wordTokenizer struct {
	tokenize.Tokenizer
}

func (wordTokenizer) Count(text string, _ tokenize.Options) (int, error) {
	return len(strings.Fields(text)), nil
}

// reasoningTemplate renders each message's role, content, and optional reasoning_content.
const reasoningTemplate = `{%- for message in messages -%}
{{ message['role'] }} says {{ message['content'] }}{% if message['reasoning_content'] is defined %} thinking {{ message['reasoning_content'] }}{% endif %}
{% endfor -%}
{%- if add_generation_prompt %}assistant says{% endif -%}`

// wordModel returns a wordTokenizer configured with the given chat framing.
func wordModel(t *testing.T, framing Chat) *Model {
	t.Helper()
	m := &Model{name: "acme-words", tok: wordTokenizer{}, chat: framing, tokens: map[string]string{}, memo: newMemo()}
	if framing == Template {
		template, err := chat.Parse(reasoningTemplate, chat.HuggingFace)
		if err != nil {
			t.Fatal(err)
		}
		m.template = template
	}
	return m
}

// pictured builds a user message containing text and the specified number of PNG images.
func pictured(text string, pictures int) *sessionsv1.Message {
	m := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text}
	for range pictures {
		m.Media = append(m.Media, &sessionsv1.Media{MimeType: "image/png", Data: []byte("\x89PNG")})
	}
	return m
}

// Verify that each image adds the exact configured image token price across all chat framings, and negative prices add zero.
func TestATokenizerPricesEachPictureAtTheImagePrice(t *testing.T) {
	t.Parallel()
	request := Request{System: "You read screenshots.", Messages: []*sessionsv1.Message{
		pictured("Compare these two charts.", 2),
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "The second one is higher."},
		pictured("And this one?", 1),
	}}
	for _, c := range []struct {
		name    string
		framing Chat
	}{
		{name: "plain text", framing: Plain},
		{name: "chat template", framing: Template},
		{name: "OpenAI cookbook", framing: OpenAI},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := wordModel(t, c.framing)
			unpriced := m.Request(request, 0, nil)
			for _, image := range []int{provider.ImageTokens, 4000, 64} {
				if got, want := m.Request(request, image, nil), unpriced+3*image; got != want {
					t.Errorf("image=%d: got %d tokens for 3 images, want %d", image, got, want)
				}
				if got, want := m.Messages(request.Messages, image, nil), m.Request(Request{Messages: request.Messages}, image, nil); got != want {
					t.Errorf("image=%d: Messages returned %d, Request returned %d", image, got, want)
				}
			}
			if got := m.Request(request, -1, nil); got != unpriced {
				t.Errorf("negative image price: got %d tokens, want %d", got, unpriced)
			}
		})
	}
}

// Verify that the latest assistant reasoning is counted once: by the chat template when replayed is nil, or by replayed when provided (with older reasoning only counted via replayed).
func TestTheNewestRepliesReasoningIsCountedOnce(t *testing.T) {
	t.Parallel()
	reply := func(text, reasoning string) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text, Reasoning: reasoning}
	}
	older, newest := "check the clock skew first", "short light scatters more"
	messages := []*sessionsv1.Message{pictured("Why is the build late?", 0), reply("The clock was off.", older),
		pictured("Why is the sky blue?", 0), reply("Scattering.", newest), pictured("And sunsets?", 0)}
	plain := make([]*sessionsv1.Message, len(messages))
	for i, m := range messages {
		plain[i] = contexts.Copy(m)
		plain[i].Reasoning = ""
	}
	replayed := []int{0, 6, 0, 9, 0}
	m := wordModel(t, Template)
	for _, image := range []int{provider.ImageTokens, 4000} {
		bare := m.Request(Request{Messages: plain}, image, nil)
		// The template renders the newest reasoning as " thinking <words>".
		if got, want := m.Request(Request{Messages: messages}, image, nil), bare+1+len(strings.Fields(newest)); got != want {
			t.Errorf("image=%d (no replayed): got %d tokens, want %d", image, got, want)
		}
		if got, want := m.Request(Request{Messages: messages}, image, replayed), bare+6+9; got != want {
			t.Errorf("image=%d (with replayed): got %d tokens, want %d", image, got, want)
		}
		if got, want := m.Request(Request{Messages: messages}, image, replayed[:4]), m.Request(Request{Messages: messages}, image, nil); got != want {
			t.Errorf("mismatched replayed slice length: got %d tokens, want %d", got, want)
		}
	}
	if messages[3].GetReasoning() != newest {
		t.Error("Request mutated the latest assistant message's Reasoning field")
	}

	cfg := config.New(t.TempDir())
	host := New(cfg, nil, nil, nil)
	route := provider.Route{Provider: "acme", Model: "fast-1"}
	for _, image := range []int{provider.ImageTokens, 4000} {
		bare := contexts.Size("", plain, nil, image, nil)
		count := host.Request(t.Context(), cfg, route, Request{Messages: messages}, image, replayed)
		if count.How != Estimated || count.Tokens != bare+6+9 {
			t.Errorf("image=%d (host with replayed): got %d (%v), want %d (Estimated)", image, count.Tokens, count.How, bare+6+9)
		}
		count = host.Request(t.Context(), cfg, route, Request{Messages: messages}, image, nil)
		if want := bare + contexts.EstimateText(newest); count.Tokens != want {
			t.Errorf("image=%d (host without replayed): got %d, want %d", image, count.Tokens, want)
		}
		look := Request{Messages: []*sessionsv1.Message{pictured("Look at this.", 1)}}
		withPicture := host.Request(t.Context(), cfg, route, look, image, nil).Tokens
		if flat := host.Request(t.Context(), cfg, route, look, provider.ImageTokens, nil).Tokens; withPicture-flat != image-provider.ImageTokens {
			t.Errorf("image=%d: single-image delta was %d, want %d", image, withPicture-flat, image-provider.ImageTokens)
		}
	}
}
