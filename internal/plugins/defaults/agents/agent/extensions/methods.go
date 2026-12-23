package extensions

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/extensions"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Grant label and trust description for delegation method access.
const (
	places   = "where your subagents run"
	switches = "Lists available subagent backends and switches the backend for new sessions or a session's next message."
)

// methods lists available delegation methods for the extension's profile.
func (a answers) methods(_ context.Context, asker extensions.Asker, _ proto.Message) (proto.Message, error) {
	infos := a.agent.DelegationMethods(asker.Config)
	out := &protocolv1.DelegationMethodList{Methods: make([]*protocolv1.DelegationMethod, 0, len(infos))}
	for _, info := range infos {
		out.Methods = append(out.Methods, &protocolv1.DelegationMethod{Name: info.Name, Title: info.Title, Summary: info.Summary,
			Available: info.Available, Reason: info.Reason, Keys: info.Keys})
	}
	return out, nil
}

// setMethod updates the delegation method for new sessions or, when now is true, for a session's next message.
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
