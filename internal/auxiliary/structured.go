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

// Per-call image limits for helper model requests.
const (
	MostImages     = 16
	MostImageBytes = 20 << 20
)

// quotedAnswer is the maximum character length quoted back to the model when requesting JSON repair.
const quotedAnswer = 300

// fence matches a Markdown code block containing a JSON payload.
var fence = regexp.MustCompile("(?s)```[A-Za-z0-9_-]*\\s*(.*?)```")

// Unshaped indicates a response still did not match the requested JSON schema after one repair attempt.
type Unshaped struct{ Text string }

func (e *Unshaped) Error() string { return e.Text }

// instructed returns a cloned message list with JSON schema instructions appended to the system prompt (or prepended if none exists).
func instructed(messages []*sessionsv1.Message, format *provider.Format) []*sessionsv1.Message {
	shape, _ := json.MarshalIndent(format.Schema, "", "  ")
	named := ""
	if format.Name != "" {
		named = " named " + format.Name
	}
	words := "Answer with one JSON value and nothing else: no surrounding text and no code fences. It must follow this JSON schema" +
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

// mending formats a follow-up prompt asking the model to fix an invalid structured-output response.
func mending(why string, format *provider.Format) string {
	shape, _ := json.MarshalIndent(format.Schema, "", "  ")
	return "That answer cannot be used: " + why + ". Reply again with one JSON value and nothing else, no surrounding text and no code " +
		"fences, matching this JSON schema:\n" + string(shape)
}

// jsonIn extracts the first valid JSON object or array from text (raw, inside a code fence, or starting at the first '{' or '[').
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

// judged validates a structured response against shape, returning extracted JSON, a repair reason, or a terminal error.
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
		why = "no JSON value was found: " + strs.Fit(strs.Line(text), quotedAnswer, "...")
	default:
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			why = "the JSON is invalid: " + err.Error()
		} else if misfit := schema.Misfit(shape, value); misfit != "" {
			why = "it does not match the schema: " + misfit
		}
	}
	cut := response.FinishReason == "length" || response.Cut != nil
	switch {
	case why == "":
		return string(raw), "", nil
	case cut && most > 0:
		return "", "", fmt.Errorf("The model response was truncated at the %d-token limit before completing JSON. Request a smaller answer or "+
			"allow more tokens.", most)
	case cut:
		return "", "", errors.New("The model response was truncated before completing JSON. Request a smaller answer or allow more tokens.")
	}
	return "", why, nil
}

// shaped validates a structured-output response against request.Format, retrying once for repair if needed.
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
	// Track whether tools were already known unsupported so we can detect if the transport strips them mid-call.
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
	// Skip schema validation if the repair turn returned tool calls instead of the final answer.
	if calls := mended.Message.GetToolCalls(); len(calls) > 0 {
		out.Text, out.Calls, out.Finish, out.Model = text, calls, mended.FinishReason, cmp.Or(mended.Model, out.Model)
		return out, nil
	}
	raw, why, err = judged(mended, text, again.MaxTokens, format.Schema)
	switch {
	case err != nil:
		return Answer{}, err
	case why != "":
		return Answer{}, &Unshaped{Text: "The model response did not match the requested JSON schema after a repair attempt: " + why + "."}
	}
	out.Text, out.Finish, out.Model = raw, mended.FinishReason, cmp.Or(mended.Model, out.Model)
	return out, nil
}

// Picture holds raw image bytes and an optional MIME type (sniffed from data when empty).
type Picture struct {
	Mime string
	Data []byte
}

// Pictured validates and converts images into session media entries, enforcing count and byte-size limits.
func Pictured(pictures []Picture) ([]*sessionsv1.Media, error) {
	if len(pictures) > MostImages {
		return nil, fmt.Errorf("Too many images: %d provided, maximum is %d per call.", len(pictures), MostImages)
	}
	var out []*sessionsv1.Media
	total := 0
	for i, picture := range pictures {
		if len(picture.Data) == 0 {
			return nil, fmt.Errorf("Image %d is empty.", i+1)
		}
		if total += len(picture.Data); total > MostImageBytes {
			return nil, fmt.Errorf("Total image size exceeds the %d MB limit per call.", MostImageBytes>>20)
		}
		sniffed := http.DetectContentType(picture.Data)
		mime := strings.ToLower(strings.TrimSpace(picture.Mime))
		if mime == "" {
			mime = sniffed
		}
		switch {
		case !strings.HasPrefix(mime, "image/"):
			return nil, fmt.Errorf("Image %d has MIME type %s. Provide images as image/png, image/jpeg, or similar.", i+1, mime)
		case strings.HasPrefix(sniffed, "text/") && mime != "image/svg+xml":
			return nil, fmt.Errorf("Image %d is labeled %s but contains text instead of image data.", i+1, mime)
		}
		out = append(out, &sessionsv1.Media{MimeType: mime, Data: picture.Data})
	}
	return out, nil
}
