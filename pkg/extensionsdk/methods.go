package extensionsdk

import (
	"context"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// DelegationMethod describes a delegation backend listed by /delegation.
type DelegationMethod struct {
	Name, Title, Summary string
	Available            bool
	Reason               string
	Keys                 []string
}

func (h *host) DelegationMethods(ctx context.Context) ([]DelegationMethod, error) {
	var out protocolv1.DelegationMethodList
	if err := h.request(ctx, &protocolv1.DelegationMethods{}, &out); err != nil {
		return nil, err
	}
	methods := make([]DelegationMethod, 0, len(out.GetMethods()))
	for _, m := range out.GetMethods() {
		methods = append(methods, DelegationMethod{Name: m.GetName(), Title: m.GetTitle(), Summary: m.GetSummary(), Available: m.GetAvailable(),
			Reason: m.GetReason(), Keys: m.GetKeys()})
	}
	return methods, nil
}

func (h *host) SetDelegationMethod(ctx context.Context, name, session string, now bool) error {
	return h.request(ctx, &protocolv1.SetDelegationMethod{Name: name, Session: session, Now: now}, nil)
}
