package extensionsdk

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// One question to a helper model of the profile: its system prompt and prompt, the most tokens of its answer, the model's own cap when
// zero, and the longest it may take, the helper task's own limit when zero and 10 minutes at most
type CompleteCall struct {
	System    string
	Prompt    string
	MaxTokens int
	Timeout   time.Duration
	// JSON schema the answer follows, nil for text, and the name the model is told it by
	Schema     map[string]any
	SchemaName string
	// Pictures the question is about, at most 16 and 20 MB in all
	Images []CompleteImage
	// Session of the profile the call is for, whose usage counts it; none for a call of the extension's own
	SessionID string
}

// A picture of a question: its bytes and their type, such as image/png, told from the bytes when empty; or the path of a file the grants
// of the manifest let the extension read, its own data folder among them, in place of the bytes
type CompleteImage struct {
	Mime string
	Data []byte
	Path string
}

// What a helper model answered: its text, for a question with a schema the JSON alone and that JSON read into JSON as encoding/json reads
// it; why it stopped, the provider and model that answered, what it took, and the dollars it cost where the price of its model is known
type CompleteReply struct {
	Text                    string
	JSON                    any
	Finish, Provider, Model string
	Usage                   TaskUsage
	Cost                    *float64
}

func (h *host) Completion(ctx context.Context, call CompleteCall) (CompleteReply, error) {
	schema, err := structOf(call.Schema)
	if err != nil {
		return CompleteReply{}, fmt.Errorf("the schema of the answer is no JSON object: %w", err)
	}
	request := &protocolv1.Complete{System: call.System, Prompt: call.Prompt, MaxTokens: count(call.MaxTokens), Schema: schema,
		SchemaName: call.SchemaName, Session: call.SessionID}
	if call.Timeout > 0 {
		request.Timeout = durationpb.New(call.Timeout)
	}
	for _, image := range call.Images {
		request.Images = append(request.Images, &protocolv1.CompleteImage{Mime: image.Mime, Data: image.Data, Path: image.Path})
	}
	var out protocolv1.CompleteAnswer
	if err := h.request(ctx, request, &out); err != nil {
		return CompleteReply{}, err
	}
	reply := CompleteReply{Text: out.GetText(), Finish: out.GetFinish(), Provider: out.GetProvider(), Model: out.GetModel(),
		Usage: TaskUsage{Input: out.GetInput(), CacheRead: out.GetCacheRead(), CacheWrite: out.GetCacheWrite(), Output: out.GetOutput(),
			Reasoning: out.GetReasoning()}, Cost: out.Cost}
	if out.GetJson() != nil {
		reply.JSON = out.GetJson().AsInterface()
	}
	return reply, nil
}

func (h *host) Complete(ctx context.Context, system, prompt string, maxTokens int) (string, error) {
	reply, err := h.Completion(ctx, CompleteCall{System: system, Prompt: prompt, MaxTokens: maxTokens})
	return reply.Text, err
}
