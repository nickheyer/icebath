package extensionsdk

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Side job of the extension that runs on a helper model of the profile, its settings under Helper models as icebath's own jobs have them:
// provider, model, effort, time limit, fallbacks and the rest. The extension runs it with Host.RunTask and never holds a key of a provider;
// running it spends the tokens of the profile's providers, so the manifest grants the request models, which the person agrees to as the
// extension installs:
//
//	grants:
//	  requests: [models]
//
// The task's settings are listed while the extension runs and kept while it does not. A whole extension whose command sorts an issue:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			if _, err := host.Register(extensionsdk.AuxiliaryTask{Name: "triage", Title: "Issue triage",
//				About: "Sorts issues into bug, feature or question", Effort: "none", Timeout: 20 * time.Second}); err != nil {
//				return err
//			}
//			_, err := host.Register(extensionsdk.Command{Name: "triage", Usage: "<issue>", Help: "Sort an issue",
//				Handler: func(ctx context.Context, call extensionsdk.CommandCall) (string, error) {
//					reply, err := host.RunTask(ctx, "triage", extensionsdk.TaskCall{SessionID: call.SessionID,
//						Messages: []extensionsdk.TaskMessage{
//							{Role: extensionsdk.TaskSystem, Text: "Answer bug, feature or question, the word alone."},
//							{Text: call.Argument},
//						}, MaxTokens: 8})
//					if err != nil {
//						return "", err
//					}
//					return "This reads as a " + strings.TrimSpace(reply.Text) + ".", nil
//				}})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type AuxiliaryTask struct {
	// Name its settings are kept under, auxiliary.<name>: lower case letters, digits, dashes and underscores, and no name of icebath's own
	// jobs or of another extension's
	Name  string
	Title string
	About string
	// Place of its settings among the helper models, lowest first; after icebath's own when zero
	Order int
	// How long a call may go without output when its time limit is not set, 30 seconds when zero; and the least a call gets whatever the
	// limit says
	Timeout, MinTimeout time.Duration
	// Job whose settings it takes for those it leaves unset, one of icebath's or another of the extension's
	Inherit string
	// It needs a model that sees images; a call that used its whole time falls back at once rather than trying the same provider again
	Vision, Critical bool
	// What its settings hold until the person sets them: how hard the model thinks (none, low, medium or high), a provider of the profile by
	// name, one of its models, and request fields as they are sent
	Effort, Provider, Model string
	Extra                   map[string]any
}

// Words a helper task is named with
var taskWord = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func (t AuxiliaryTask) bind() (*binding, error) {
	name, err := named("helper task", "a name", strings.ToLower(t.Name))
	if err != nil {
		return nil, err
	}
	if !taskWord.MatchString(name) {
		return nil, fmt.Errorf("helper task %s is not named with lower case letters, digits, dashes and underscores", name)
	}
	extra, err := structOf(t.Extra)
	if err != nil {
		return nil, fmt.Errorf("the extra request fields of helper task %s are no JSON object: %w", name, err)
	}
	spec := &protocolv1.AuxiliaryTask{Name: name, Title: t.Title, About: t.About, Order: count(t.Order), Inherit: t.Inherit, Vision: t.Vision,
		Critical: t.Critical, Effort: t.Effort, Provider: t.Provider, Model: t.Model, Extra: extra}
	if t.Timeout > 0 {
		spec.Timeout = durationpb.New(t.Timeout)
	}
	if t.MinTimeout > 0 {
		spec.MinTimeout = durationpb.New(t.MinTimeout)
	}
	return &binding{noun: "helper task", key: name, spec: spec, serve: func(_ context.Context, request proto.Message) (proto.Message, error) {
		return nil, unserved("helper task", name, request)
	}}, nil
}

// Who says a message of a call of a helper task
const (
	TaskSystem    = "system"
	TaskUser      = "user"
	TaskAssistant = "assistant"
)

// One call of a helper task
type TaskCall struct {
	// Session of the profile the call is for, whose usage counts it; none for a call of the extension's own
	SessionID string
	Messages  []TaskMessage
	// Most tokens of the answer, the model's own cap when zero
	MaxTokens int
	// How varied the answer is, from 0, the model's own when nil
	Temperature *float64
	// JSON schema object the answer follows, a structured answer; text when nil
	Schema map[string]any
	// How hard the model thinks over the task's own effort, such as none for an answer at once; the task's own when nil
	Effort *string
	// Longest the call may take, 2 minutes when zero and 10 at most
	Timeout time.Duration
}

// One message of a call: who says it, TaskSystem, TaskUser (when empty) or TaskAssistant, what it says, and the pictures it is about
type TaskMessage struct {
	Role   string
	Text   string
	Images []TaskImage
}

// A picture of a message: its type, such as image/png, and its bytes
type TaskImage struct {
	Mime string
	Data []byte
}

// What a helper task answered: the text, why the model stopped, the provider and model that answered and what the call took
type TaskReply struct {
	Text, Finish, Provider, Model string
	Usage                         TaskUsage
	// Dollars the answer cost, nil where the price of its model is not known
	Cost *float64
	// Why the route tried first failed before another answered, empty when the first answered
	FellBack string
}

// Tokens a call took: those it was sent, those of them read from or written to the provider's cache, those it answered with, and those of
// the answer the model thought with
type TaskUsage struct {
	Input, CacheRead, CacheWrite, Output, Reasoning int64
}

func (h *host) RunTask(ctx context.Context, task string, call TaskCall) (TaskReply, error) {
	schema, err := structOf(call.Schema)
	if err != nil {
		return TaskReply{}, fmt.Errorf("the schema of the answer is no JSON object: %w", err)
	}
	request := &protocolv1.RunTask{Task: task, Session: call.SessionID, MaxTokens: count(call.MaxTokens), Temperature: call.Temperature,
		Schema: schema, Effort: call.Effort}
	if call.Timeout > 0 {
		request.Timeout = durationpb.New(call.Timeout)
	}
	for _, message := range call.Messages {
		sent := &protocolv1.TaskMessage{Role: message.Role, Text: message.Text}
		for _, image := range message.Images {
			sent.Images = append(sent.Images, &protocolv1.TaskImage{Mime: image.Mime, Data: image.Data})
		}
		request.Messages = append(request.Messages, sent)
	}
	var out protocolv1.TaskAnswer
	if err := h.request(ctx, request, &out); err != nil {
		return TaskReply{}, err
	}
	used := out.GetUsage()
	reply := TaskReply{Text: out.GetText(), Finish: out.GetFinish(), Provider: out.GetProvider(), Model: out.GetModel(),
		Usage: TaskUsage{Input: used.GetInput(), CacheRead: used.GetCacheRead(), CacheWrite: used.GetCacheWrite(), Output: used.GetOutput(),
			Reasoning: used.GetReasoning()}, FellBack: out.GetFellBack()}
	if out.Cost != nil {
		reply.Cost = new(out.GetCost())
	}
	return reply, nil
}
