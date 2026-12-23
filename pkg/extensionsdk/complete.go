package extensionsdk

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// CompleteCall configures a helper model completion request.
type CompleteCall struct {
	System     string
	Prompt     string
	MaxTokens  int
	Timeout    time.Duration
	Schema     map[string]any
	SchemaName string
	// Images attaches up to 16 images (20 MB total).
	Images []CompleteImage
	// SessionID attributes token usage to a session, or empty for extension-level usage.
	SessionID string
}

// CompleteImage attaches an image to a helper model request via raw bytes or an allowed file path.
type CompleteImage struct {
	Mime string
	Data []byte
	Path string
}

// CompleteReply contains the helper model response, parsed JSON (when Schema is set), usage, and cost.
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
		return CompleteReply{}, fmt.Errorf("answer schema must be a JSON object: %w", err)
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
