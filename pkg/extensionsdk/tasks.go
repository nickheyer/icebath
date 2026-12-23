package extensionsdk

import (
	"context"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// AuxiliaryTask registers a configurable helper model task under auxiliary.<name>.
// Requires the models request grant:
//
//	grants:
//	  requests: [models]
//
// Example auxiliary task:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			if _, err := host.Register(extensionsdk.AuxiliaryTask{Name: "triage", Title: "Issue triage",
//				About: "Classifies issues as bug, feature, or question", Effort: "none", Timeout: 20 * time.Second}); err != nil {
//				return err
//			}
//			_, err := host.Register(extensionsdk.Command{Name: "triage", Usage: "<issue>", Help: "Classify an issue",
//				Handler: func(ctx context.Context, call extensionsdk.CommandCall) (string, error) {
//					reply, err := host.RunTask(ctx, "triage", extensionsdk.TaskCall{SessionID: call.SessionID,
//						Messages: []extensionsdk.TaskMessage{
//							{Role: extensionsdk.TaskSystem, Text: "Reply with one word: bug, feature, or question."},
//							{Text: call.Argument},
//						}, MaxTokens: 8})
//					if err != nil {
//						return "", err
//					}
//					return "Classification: " + strings.TrimSpace(reply.Text) + ".", nil
//				}})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type AuxiliaryTask struct {
	Name       string
	Title      string
	About      string
	Order      int
	Timeout    time.Duration
	MinTimeout time.Duration
	Inherit    string
	Vision     bool
	// Critical triggers immediate fallback to the next route on timeout rather than retrying.
	Critical bool
	Effort   string
	Provider string
	Model    string
	Extra    map[string]any
}

// taskWord matches an auxiliary task name, compiled on first use.
var taskWord = lazyRegexp(`^[a-z0-9][a-z0-9_-]*$`)

func (t AuxiliaryTask) bind() (*binding, error) {
	name, err := named("helper task", "a name", strings.ToLower(t.Name))
	if err != nil {
		return nil, err
	}
	if !taskWord().MatchString(name) {
		return nil, fmt.Errorf("helper task %s must use lowercase letters, digits, dashes, or underscores", name)
	}
	extra, err := structOf(t.Extra)
	if err != nil {
		return nil, fmt.Errorf("extra request fields for helper task %s must be a JSON object: %w", name, err)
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

// Message roles for TaskMessage.
const (
	TaskSystem    = "system"
	TaskUser      = "user"
	TaskAssistant = "assistant"
)

// TaskCall configures a single Host.RunTask invocation.
type TaskCall struct {
	SessionID   string
	Messages    []TaskMessage
	MaxTokens   int
	Temperature *float64
	Schema      map[string]any
	Effort      *string
	// Timeout limits call duration (default 2m, max 10m).
	Timeout time.Duration
}

// TaskMessage represents a single message in a helper task conversation.
type TaskMessage struct {
	Role   string
	Text   string
	Images []TaskImage
}

// TaskImage attaches raw image bytes with a MIME type to a TaskMessage.
type TaskImage struct {
	Mime string
	Data []byte
}

// TaskReply contains the output, routing details, usage, and cost from Host.RunTask.
type TaskReply struct {
	Text, Finish, Provider, Model string
	Usage                         TaskUsage
	Cost                          *float64
	FellBack                      string
}

// TaskUsage tracks token counts for a model invocation.
type TaskUsage struct {
	Input, CacheRead, CacheWrite, Output, Reasoning int64
}

func (h *host) RunTask(ctx context.Context, task string, call TaskCall) (TaskReply, error) {
	schema, err := structOf(call.Schema)
	if err != nil {
		return TaskReply{}, fmt.Errorf("answer schema must be a JSON object: %w", err)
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
