package tokenizers

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	tokenize "github.com/nickheyer/icebath/v2/pkg/tokenizers"
	"github.com/nickheyer/icebath/v2/pkg/tokenizers/chat"
)

// wordTokenizer counts a token for each word of a text, the words parted by white space
type wordTokenizer struct {
	tokenize.Tokenizer
}

func (wordTokenizer) Count(text string, _ tokenize.Options) (int, error) {
	return len(strings.Fields(text)), nil
}

// A chat template that renders each message's role and content, and the reasoning a message carries as reasoning_content after the word
// thinking
const reasoningTemplate = `{%- for message in messages -%}
{{ message['role'] }} says {{ message['content'] }}{% if message['reasoning_content'] is defined %} thinking {{ message['reasoning_content'] }}{% endif %}
{% endfor -%}
{%- if add_generation_prompt %}assistant says{% endif -%}`

// wordModel returns a tokenizer of words framed as the chat format given, by reasoningTemplate where that is a template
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

// pictured returns a user's message of the text with the pictures given
func pictured(text string, pictures int) *sessionsv1.Message {
	m := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text}
	for range pictures {
		m.Media = append(m.Media, &sessionsv1.Media{MimeType: "image/png", Data: []byte("\x89PNG")})
	}
	return m
}

// A model's tokenizer counts each picture of a request at the image price it is given, the framing of the chat format the same at every
// price: a learned price moves the count by the difference for each picture and nothing else, and a price below zero prices a picture at
// nothing (owner's item 4; upstream agent/image_token_cost.py, every estimate prices an image at the learned price of its route)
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
		{name: "a chat template", framing: Template},
		{name: "the cookbook's chat count", framing: OpenAI},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := wordModel(t, c.framing)
			unpriced := m.Request(request, 0, nil)
			for _, image := range []int{provider.ImageTokens, 4000, 64} {
				if got, want := m.Request(request, image, nil), unpriced+3*image; got != want {
					t.Errorf("at %d tokens an image a request of three pictures counted %d tokens, not %d", image, got, want)
				}
				if got, want := m.Messages(request.Messages, image, nil), m.Request(Request{Messages: request.Messages}, image, nil); got != want {
					t.Errorf("at %d tokens an image the messages counted %d tokens alone and %d as a request of them", image, got, want)
				}
			}
			if got := m.Request(request, -1, nil); got != unpriced {
				t.Errorf("a price below zero counted %d tokens, not the %d of the request with its pictures at nothing", got, unpriced)
			}
		})
	}
}

// The reasoning of the newest reply is counted once: by the chat template that renders it when nothing prices the reasoning replayed,
// and by the replayed price alone when the wire priced it, the template then rendering the reply without it. The reasoning of an older
// reply, which no template renders, is counted only by its replayed price. The estimate the host gives where no tokenizer is loaded
// counts the same reasoning once in the same way (owner's item 4, FX5 point 6: the newest reply's reasoning is not counted by the
// tokenizer and again by the replay pricing)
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
		// The template renders the newest reasoning as " thinking " and its four words
		if got, want := m.Request(Request{Messages: messages}, image, nil), bare+1+len(strings.Fields(newest)); got != want {
			t.Errorf("at %d tokens an image with no replayed price the request counted %d tokens, not %d: the newest reasoning once, as the "+
				"template renders it", image, got, want)
		}
		if got, want := m.Request(Request{Messages: messages}, image, replayed), bare+6+9; got != want {
			t.Errorf("at %d tokens an image with the replayed price the request counted %d tokens, not %d: each reasoning once, at its "+
				"replayed price", image, got, want)
		}
		if got, want := m.Request(Request{Messages: messages}, image, replayed[:4]), m.Request(Request{Messages: messages}, image, nil); got != want {
			t.Errorf("a replayed price of another length counted %d tokens, not the %d of none", got, want)
		}
	}
	if messages[3].GetReasoning() != newest {
		t.Error("counting the request took the reasoning off the newest reply given")
	}

	cfg := config.New(t.TempDir())
	host := New(cfg, nil, nil, nil)
	route := provider.Route{Provider: "acme", Model: "fast-1"}
	for _, image := range []int{provider.ImageTokens, 4000} {
		bare := contexts.Size("", plain, nil, image, nil)
		count := host.Request(t.Context(), cfg, route, Request{Messages: messages}, image, replayed)
		if count.How != Estimated || count.Tokens != bare+6+9 {
			t.Errorf("at %d tokens an image with the replayed price the host gave %d tokens (%v), not the estimate %d with each reasoning "+
				"once", image, count.Tokens, count.How, bare+6+9)
		}
		count = host.Request(t.Context(), cfg, route, Request{Messages: messages}, image, nil)
		if want := bare + contexts.EstimateText(newest); count.Tokens != want {
			t.Errorf("at %d tokens an image with no replayed price the host gave %d tokens, not the estimate %d with the newest "+
				"reasoning once", image, count.Tokens, want)
		}
		look := Request{Messages: []*sessionsv1.Message{pictured("Look at this.", 1)}}
		withPicture := host.Request(t.Context(), cfg, route, look, image, nil).Tokens
		if flat := host.Request(t.Context(), cfg, route, look, provider.ImageTokens, nil).Tokens; withPicture-flat != image-provider.ImageTokens {
			t.Errorf("at %d tokens an image the host's estimate of one picture moved %d tokens from the default, not %d", image,
				withPicture-flat, image-provider.ImageTokens)
		}
	}
}
