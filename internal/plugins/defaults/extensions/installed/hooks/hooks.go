// Callbacks the code of the extensions of a profile sets on the hook points
package hooks

import (
	"context"
	"encoding/json"
	"fmt"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Kind of the hooks of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.Hook{})

type callbacks struct {
	host *extensions.Extensions
}

func Register(registry *hooks.Registry, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "hook", Spec: &protocolv1.Hook{}, Project: true}}})
	registry.Register(callbacks{host: kinds.Host()})
}

// Callbacks of the extensions of the profile, each started first, and those of the extensions of projects that run; a callback acts only in
// a turn of a session it serves, so one of a project only where a session works in that project
func (c callbacks) Hooks(cfg *config.Config) []hooks.Hook {
	var out []hooks.Hook
	for _, guest := range append(c.host.Guests(cfg), c.host.Placed(cfg.Profile())...) {
		name := guest.Extension().Name
		named := name
		if place := guest.Extension().Place; place != "" {
			named = name + " of " + place
		}
		for _, item := range extensions.Specs[protocolv1.Hook](guest) {
			out = append(out, hooks.Hook{Point: item.Spec.GetPoint(), Name: fmt.Sprintf("extension[%s:%s]", named, item.Key), Owner: name,
				Hold: item.Spec.GetHold(), Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
					if !guest.Serves(cfg, hooks.TurnOf(ctx).Cwd) {
						return nil, nil
					}
					fields := hooks.Payload(event)
					payload, err := encode(hooks.Sanitize(cfg, fields))
					if err != nil {
						return nil, err
					}
					session, _ := fields["session_id"].(string)
					var result protocolv1.HookResult
					if err := guest.Call(ctx, kind, item.Key, &protocolv1.HookRun{Point: event.Point(), Session: session, Event: payload}, &result,
						0); err != nil {
						return nil, err
					}
					return decode(&result), nil
				}})
		}
	}
	return out
}

// Event as the extension reads it, read from its JSON so any value travels: nothing for no payload, and one that is no object under preview
func encode(payload any) (*structpb.Struct, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	event := &structpb.Struct{}
	if string(data) == "null" {
		return event, nil
	}
	if protojson.Unmarshal(data, event) == nil {
		return event, nil
	}
	value := &structpb.Value{}
	if err := protojson.Unmarshal(data, value); err != nil {
		return nil, err
	}
	return &structpb.Struct{Fields: map[string]*structpb.Value{"preview": value}}, nil
}

// What the hook answered, nil when it set no directive
func decode(answer *protocolv1.HookResult) *hooks.Result {
	if answer.GetAction() == "" && answer.GetMessage() == "" && answer.GetContext() == "" && answer.Replace == nil && len(answer.GetSet()) == 0 &&
		len(answer.GetArgs().GetFields()) == 0 {
		return nil
	}
	result := &hooks.Result{Action: answer.GetAction(), Message: answer.GetMessage(), Rule: answer.GetRule(), Context: answer.GetContext(),
		Set: answer.GetSet()}
	if len(answer.GetArgs().GetFields()) > 0 {
		result.Args = answer.GetArgs().AsMap()
	}
	if answer.Replace != nil {
		replace := answer.GetReplace()
		result.Replace = &replace
	}
	return result
}
