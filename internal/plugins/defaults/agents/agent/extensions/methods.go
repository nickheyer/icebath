package extensions

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/extensions"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// What a user calls the right to see and switch where subagents run, and what an extension granted it may do
const (
	places   = "where your subagents run"
	switches = "Lists where your subagents may run and switches it for your new sessions, and for a session it names from its next message."
)

// Every method the subagents of the extension's profile may run with, the built-in one first and the rest by name, those that can't run
// here with why
func (a answers) methods(_ context.Context, asker extensions.Asker, _ proto.Message) (proto.Message, error) {
	infos := a.agent.DelegationMethods(asker.Config)
	out := &protocolv1.DelegationMethodList{Methods: make([]*protocolv1.DelegationMethod, 0, len(infos))}
	for _, info := range infos {
		out.Methods = append(out.Methods, &protocolv1.DelegationMethod{Name: info.Name, Title: info.Title, Summary: info.Summary,
			Available: info.Available, Reason: info.Reason, Keys: info.Keys})
	}
	return out, nil
}

// Sets where the subagents of the new sessions of the extension's profile run, and with now those of the session it names from the
// session's next message
func (a answers) setMethod(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.SetDelegationMethod)
	if session := asked.GetSession(); session != "" {
		if err := asker.Owned(ctx, session); err != nil {
			return nil, err
		}
	}
	_, err := a.agent.SetDelegationMethod(ctx, asker.Config, asked.GetSession(), asked.GetName(), asked.GetNow())
	return nil, err
}
