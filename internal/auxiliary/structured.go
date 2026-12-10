package auxiliary

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/schema"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The picture limits for one helper model call: the most pictures, and the most bytes for all of them.
const (
	MostImages     = 16
	MostImageBytes = 20 << 20
)

// quotedAnswer is the budget for the model's own answer quoted back to it when the answer is asked to be mended: a longer answer is cut
// and ends with "...".
const quotedAnswer = 300

// Body of a code fence an answer may hold its JSON in
var fence = regexp.MustCompile("(?s)```[A-Za-z0-9_-]*\\s*(.*?)```")

// An answer that is not the JSON its schema asks for, even once it was sent back to be mended, said in words. Another route may answer
// it as asked
type Unshaped struct{ Text string }

func (e *Unshaped) Error() string { return e.Text }

// Messages of a request for structured output on a route that takes no format of its own: what the answer must be, told at the end of the
// system message, or in one put first when there is none. The messages given left as they are
func instructed(messages []*sessionsv1.Message, format *provider.Format) []*sessionsv1.Message {
	shape, _ := json.MarshalIndent(format.Schema, "", "  ")
	named := ""
	if format.Name != "" {
		named = " named " + format.Name
	}
	words := "Answer with one JSON value and nothing else: no words before or after it and no code fences. It must follow this JSON schema" +
		named + ":\n" + string(shape)
	out := slices.Clone(messages)
	if len(out) > 0 && out[0].GetRole() == sessionsv1.Role_ROLE_SYSTEM {
		first := proto.CloneOf(out[0])
		first.Text = strings.TrimSpace(first.GetText() + "\n\n" + words)
		out[0] = first
		return out
	}
	return append([]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_SYSTEM, Text: words}}, out...)
}

// What the model is told of an answer that is not the JSON asked for, as it is asked again
func mending(why string, format *provider.Format) string {
	shape, _ := json.MarshalIndent(format.Schema, "", "  ")
	return "That answer can't be used: " + why + ". Answer again with one JSON value and nothing else, no words around it and no code " +
		"fences, that follows this JSON schema:\n" + string(shape)
}

// The first whole JSON value of an answer: the answer itself, the body of a code fence, or the first value that starts at a brace or a
// bracket, each tried in order, so a stray brace in the words before the JSON never hides it. Words after the value are dropped. false
// when it holds none
func jsonIn(text string) (json.RawMessage, bool) {
	text = strings.TrimSpace(text)
	if json.Valid([]byte(text)) {
		return json.RawMessage(text), true
	}
	if found := fence.FindStringSubmatch(text); found != nil {
		if body := strings.TrimSpace(found[1]); json.Valid([]byte(body)) {
			return json.RawMessage(body), true
		}
	}
	for at := 0; at < len(text); at++ {
		next := strings.IndexAny(text[at:], "{[")
		if next < 0 {
			break
		}
		at += next
		var raw json.RawMessage
		if json.NewDecoder(strings.NewReader(text[at:])).Decode(&raw) == nil {
			return raw, true
		}
	}
	return nil, false
}

// judged returns a structured output answer's outcome: its JSON when it fits the schema, or the reason it does not, which goes to the model
// with a request to fix it, or an error in words that ends the request, for a refusal or an answer cut at its token cap, or broken off,
// before its JSON ended.
func judged(response *provider.Response, text string, most int, shape map[string]any) (string, string, error) {
	if response.FinishReason == "content_filter" {
		said := strs.Line(text)
		if said == "" {
			return "", "", errors.New("The model refused to answer without a reason.")
		}
		return "", "", errors.New("The model refused to answer: " + strs.Full(said))
	}
	raw, found := jsonIn(text)
	why := ""
	switch {
	case !found && strs.Line(text) == "":
		why = "it is empty"
	case !found:
		why = "it has no JSON value: " + strs.Fit(strs.Line(text), quotedAnswer, "...")
	default:
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			why = "its JSON is invalid: " + err.Error()
		} else if misfit := schema.Misfit(shape, value); misfit != "" {
			why = "it does not fit the schema: " + misfit
		}
	}
	cut := response.FinishReason == "length" || response.Cut != nil
	switch {
	case why == "":
		return string(raw), "", nil
	case cut && most > 0:
		return "", "", fmt.Errorf("The model's answer was cut off at its cap of %d tokens before its JSON ended. Ask for a smaller answer or "+
			"allow more tokens.", most)
	case cut:
		return "", "", errors.New("The model's answer was cut off before its JSON ended. Ask for a smaller answer or allow more tokens.")
	}
	return "", why, nil
}

// Makes sure a request for structured output was answered as asked: the JSON read out of the answer, words and code fences around it
// dropped, and checked against the schema. An answer that is no JSON or does not fit sent back once with why, one that still is not an
// *Unshaped error. A refusal or an answer cut before its JSON ended an error in words. The answer's text is the JSON alone, and its usage
// what both calls took. A mended reply with tool calls comes back with its calls and text unchecked, since the JSON comes after them
func (c *Client) shaped(ctx context.Context, task Task, client provider.Client, call *provider.Request, request Request, response *provider.Response,
	out Answer, window, stall time.Duration) (Answer, error) {
	format := request.Format
	raw, why, err := judged(response, out.Text, call.MaxTokens, format.Schema)
	switch {
	case err != nil:
		return Answer{}, err
	case why == "":
		out.Text = raw
		return out, nil
	}
	again := *call
	again.Messages = append(slices.Clone(call.Messages), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: out.Text},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: mending(why, format)})
	// A transport that learns during the call that the model has no tool support sends the call again without the tools, so the call
	// compares the lesson before and after the answer, as the first call does
	refused := len(again.Tools) > 0 && c.refusesTools(out.Route)
	watched := c.preCall(ctx, task, out.Route, &again)
	mended, err := c.stream(helping(ctx, task), client, &again, window, stall, request.Progress)
	c.postCall(ctx, watched, &again, mended, err)
	if err != nil {
		return Answer{}, err
	}
	if mended.Usage != nil {
		if c.Used != nil {
			c.Used(task.Name, out.Route, *mended.Usage)
		}
		out.Usage = out.Usage.Add(*mended.Usage)
	}
	c.Tasks.spend(ctx, c.Config, task.Name, request.For, out.Route, mended.Usage)
	if len(again.Tools) > 0 && !refused && c.refusesTools(out.Route) {
		return Answer{}, c.toolless(out.Route)
	}
	text, err := answer(task, mended, false)
	if err != nil {
		return Answer{}, err
	}
	out.Reasoning = mended.Message.GetReasoning()
	// A mended reply with tool calls is a step toward the answer, so it comes back without the schema check
	if calls := mended.Message.GetToolCalls(); len(calls) > 0 {
		out.Text, out.Calls, out.Finish, out.Model = text, calls, mended.FinishReason, cmp.Or(mended.Model, out.Model)
		return out, nil
	}
	raw, why, err = judged(mended, text, again.MaxTokens, format.Schema)
	switch {
	case err != nil:
		return Answer{}, err
	case why != "":
		return Answer{}, &Unshaped{Text: "The model's answer is not the JSON asked for, even when it was asked again: " + why + "."}
	}
	out.Text, out.Finish, out.Model = raw, mended.FinishReason, cmp.Or(mended.Model, out.Model)
	return out, nil
}

// One picture a call hands a helper model: its bytes, and the type it is said to be, such as image/png, empty to tell it from the bytes
type Picture struct {
	Mime string
	Data []byte
}

// Pictured returns the media for the pictures a call gives a helper model, each typed from its bytes when it has no type. It refuses in
// words when a picture is empty or not a picture, or when the call has more pictures, or more picture bytes, than one call accepts.
func Pictured(pictures []Picture) ([]*sessionsv1.Media, error) {
	if len(pictures) > MostImages {
		return nil, fmt.Errorf("The call has %d pictures, more than the limit of %d.", len(pictures), MostImages)
	}
	var out []*sessionsv1.Media
	total := 0
	for i, picture := range pictures {
		if len(picture.Data) == 0 {
			return nil, fmt.Errorf("Picture %d is empty.", i+1)
		}
		if total += len(picture.Data); total > MostImageBytes {
			return nil, fmt.Errorf("The pictures total more than the %d MB limit per call.", MostImageBytes>>20)
		}
		sniffed := http.DetectContentType(picture.Data)
		mime := strings.ToLower(strings.TrimSpace(picture.Mime))
		if mime == "" {
			mime = sniffed
		}
		switch {
		case !strings.HasPrefix(mime, "image/"):
			return nil, fmt.Errorf("Picture %d has the type %s. Send pictures as image/png, image/jpeg or similar.", i+1, mime)
		case strings.HasPrefix(sniffed, "text/") && mime != "image/svg+xml":
			return nil, fmt.Errorf("Picture %d is declared as %s but contains text, not a picture.", i+1, mime)
		}
		out = append(out, &sessionsv1.Media{MimeType: mime, Data: picture.Data})
	}
	return out, nil
}
