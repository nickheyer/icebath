package auxiliary

import (
	"bytes"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Schema of the answers of the test: a verdict and a score from 0 to 10
var verdict = map[string]any{"type": "object", "required": []any{"verdict", "score"}, "additionalProperties": false,
	"properties": map[string]any{"verdict": map[string]any{"type": "string", "enum": []any{"bug", "feature"}},
		"score": map[string]any{"type": "integer", "minimum": 0, "maximum": 10}}}

func TestJSONAnswerCheckedAgainstTheSchema(t *testing.T) {
	stopped := &provider.Response{FinishReason: "stop"}
	for _, answer := range []string{`{"verdict": "bug", "score": 7}`, "```json\n{\"verdict\": \"bug\", \"score\": 7}\n```",
		`Here it is: {"verdict": "bug", "score": 7} as asked.`} {
		raw, why, err := judged(stopped, answer, 0, verdict)
		if err != nil || why != "" || raw != `{"verdict": "bug", "score": 7}` {
			t.Fatalf("%q came to %q, %q, %v", answer, raw, why, err)
		}
	}
	for answer, want := range map[string]string{
		`{"verdict": "bug", "score": 11}`:             "it does not fit the schema: score is 11, more than the most, 10",
		`{"verdict": "question", "score": 1}`:         `it does not fit the schema: verdict is "question", none of "bug", "feature"`,
		`{"verdict": "bug"}`:                          `it does not fit the schema: it lacks "score"`,
		`{"verdict": "bug", "score": 1, "why": "x"}`:  `it does not fit the schema: it has "why", which it may not have`,
		`I think it is a bug.`:                        "it holds no JSON value: I think it is a bug.",
		"   ":                                         "it is empty",
		`{"verdict": "bug", "score": "seven"} thanks`: "it does not fit the schema: score is string where integer is wanted",
	} {
		_, why, err := judged(stopped, answer, 0, verdict)
		if err != nil || why != want {
			t.Fatalf("%q was judged %q, %v; want %q", answer, why, err, want)
		}
	}
	_, _, err := judged(&provider.Response{FinishReason: "content_filter"}, "I can't help with that.", 0, verdict)
	if err == nil || err.Error() != "The model refused to answer: I can't help with that." {
		t.Fatalf("a refusal came to %v", err)
	}
	_, _, err = judged(&provider.Response{FinishReason: "length"}, `{"verdict": "bug", "sco`, 64, verdict)
	if err == nil || !strings.Contains(err.Error(), "cut off at its cap of 64 tokens before its JSON ended") {
		t.Fatalf("an answer cut at its cap came to %v", err)
	}
	if raw, _, err := judged(&provider.Response{FinishReason: "length"}, `{"verdict": "feature", "score": 2}`, 64, verdict); err != nil || raw == "" {
		t.Fatalf("a whole answer that reached the cap was refused: %v", err)
	}
	_, _, err = judged(&provider.Response{FinishReason: "stop", Cut: &provider.Cut{Stream: true}}, `{"verdict": "bug", "score": 3`, 0, verdict)
	if err == nil || !strings.Contains(err.Error(), "cut off before its JSON ended") {
		t.Fatalf("an answer whose stream broke came to %v", err)
	}
}

func TestSchemaAskedForInWords(t *testing.T) {
	format := &provider.Format{Name: "triage", Schema: verdict}
	given := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_SYSTEM, Text: "Sort issues."}, {Role: sessionsv1.Role_ROLE_USER, Text: "It crashes."}}
	asked := instructed(given, format)
	if len(asked) != 2 || !strings.HasPrefix(asked[0].GetText(), "Sort issues.\n\nAnswer with one JSON value and nothing else") ||
		!strings.Contains(asked[0].GetText(), `JSON schema named triage:`) || !strings.Contains(asked[0].GetText(), `"maximum": 10`) {
		t.Fatalf("the system message became %q", asked[0].GetText())
	}
	if given[0].GetText() != "Sort issues." {
		t.Fatal("asking for the schema in words changed the messages given")
	}
	bare := instructed(given[1:], format)
	if len(bare) != 2 || bare[0].GetRole() != sessionsv1.Role_ROLE_SYSTEM || bare[1].GetText() != "It crashes." {
		t.Fatalf("with no system message the messages became %v", bare)
	}
	if again := mending("it holds no JSON value", format); !strings.HasPrefix(again, "That answer can't be used: it holds no JSON value. ") {
		t.Fatalf("the model is asked to mend with %q", again)
	}
}

func TestPicturesBounded(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	media, err := Pictured([]Picture{{Data: png}, {Mime: "image/heic", Data: []byte{0, 0, 0, 24, 'f', 't', 'y', 'p'}}})
	if err != nil || len(media) != 2 || media[0].GetMimeType() != "image/png" || media[1].GetMimeType() != "image/heic" ||
		!bytes.Equal(media[0].GetData(), png) {
		t.Fatalf("pictures came to %v, %v", media, err)
	}
	many := make([]Picture, MostImages+1)
	for i := range many {
		many[i] = Picture{Data: png}
	}
	if _, err := Pictured(many); err == nil || !strings.Contains(err.Error(), "more than the 16 one call takes") {
		t.Fatalf("too many pictures came to %v", err)
	}
	if _, err := Pictured([]Picture{{Data: png}, {Data: make([]byte, MostImageBytes)}}); err == nil ||
		!strings.Contains(err.Error(), "more than 20 MB") {
		t.Fatalf("pictures past the bound came to %v", err)
	}
	if _, err := Pictured([]Picture{{Mime: "image/png", Data: []byte("<html><body>hi</body></html>")}}); err == nil ||
		!strings.Contains(err.Error(), "holds text, not a picture") {
		t.Fatalf("text said to be a picture came to %v", err)
	}
	if _, err := Pictured([]Picture{{Mime: "application/pdf", Data: png}}); err == nil || !strings.Contains(err.Error(), "of the type application/pdf") {
		t.Fatalf("a document came to %v", err)
	}
	if _, err := Pictured([]Picture{{}}); err == nil || err.Error() != "Picture 1 of the call holds nothing." {
		t.Fatalf("an empty picture came to %v", err)
	}
}

func TestCallsCountedForWhomTheyAreMade(t *testing.T) {
	a := &Auxiliary{spent: tallies{kept: map[tallyKey]*tally{}}}
	a.spent.kept[tallyKey{profile: "default", task: "extensions", of: "acme"}] = &tally{calls: 2, unpriced: 2, usage: provider.Usage{Output: 5}}
	a.spent.kept[tallyKey{profile: "default", task: "extensions"}] = &tally{calls: 1, unpriced: 1, usage: provider.Usage{Output: 1}}
	if _, err := a.Move("default", "work"); err != nil {
		t.Fatal(err)
	}
	summed := a.Tallied()["work"]
	if len(summed) != 1 || summed[0].Calls != 3 || summed[0].Usage.Output != 6 || summed[0].For != "" {
		t.Fatalf("the measures read %+v", summed)
	}
	if kept := a.spent.kept[tallyKey{profile: "work", task: "extensions", of: "acme"}]; kept == nil || kept.calls != 2 {
		t.Fatal("the calls made for an extension were not moved with the profile")
	}
}
