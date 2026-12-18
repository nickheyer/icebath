package extensions

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// methodLimit is the longest a client's call of an extension method may run.
const methodLimit = 2 * time.Minute

// methodName matches a method name: lowercase words joined by dots, dashes or underscores. It is compiled on first use.
var methodName = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z][a-z0-9]*(?:[._-][a-z0-9]+)*$`) })

// methodKind is the registration kind of a method an extension offers the clients connected to icebath. The registration key is the
// method name.
var methodKind = extensions.Kind{Noun: "method", Spec: &agentv1.Method{}, Grant: "methods",
	Trust:  "Adds methods that apps connected to icebath can call, and receives whatever arguments they send.",
	Faults: methodFaults}

// methodFaults says what is wrong with a method registration beyond its encoding.
func methodFaults(spec proto.Message) []string {
	if about := strings.TrimSpace(spec.(*agentv1.Method).GetAbout()); about == "" {
		return []string{"A method needs a sentence that says what it does."}
	}
	return nil
}

// Kinds lets an extension register methods for clients to call.
func (answers) Kinds() []extensions.Kind { return []extensions.Kind{methodKind} }

// Methods lists the methods the profile's running extensions registered, by extension and then by name. A registration whose key
// is not a method name is left out, so every listed method can be called.
func (a answers) Methods(cfg *config.Config) []*agentv1.ExtensionMethod {
	var out []*agentv1.ExtensionMethod
	named := methodName()
	for _, guest := range a.host.Running(cfg.Profile()) {
		e := guest.Extension()
		for _, item := range extensions.Specs[agentv1.Method](guest) {
			if named.MatchString(item.Key) {
				out = append(out, &agentv1.ExtensionMethod{Extension: e.Name, Title: e.Title(), Name: item.Key, About: item.Spec.GetAbout()})
			}
		}
	}
	return out
}

// Call runs one method of a running extension and returns the JSON value it answered. An extension that is not running and a
// method it never registered answer not found, so a client can tell a missing method from one that failed.
func (a answers) Call(ctx context.Context, cfg *config.Config, extension, method, session string, params *structpb.Struct) (*structpb.Value, error) {
	extension, method = strings.TrimSpace(extension), strings.TrimSpace(method)
	switch {
	case extension == "" || method == "":
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the extension and the method to call.")
	case !methodName().MatchString(method):
		return nil, connect.NewError(connect.CodeInvalidArgument, "A method name is lowercase words joined by dots, dashes, or underscores.")
	}
	guest, ok := a.host.Runs(cfg.Profile(), extension)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "Extension "+extension+" is not running in this profile, so it has no methods to call.")
	}
	registered := false
	for _, item := range extensions.Specs[agentv1.Method](guest) {
		registered = registered || item.Key == method
	}
	if !registered {
		return nil, connect.NewError(connect.CodeNotFound, "Extension "+guest.Extension().Title()+" has no method named "+method+".")
	}
	var result agentv1.MethodResult
	err := guest.Ask(ctx, methodKind.Name(), method, &agentv1.MethodCall{SessionId: session, Params: params}, &result, methodLimit)
	if err != nil {
		answered, wired := errors.AsType[*wire.Error](err)
		switch {
		case wired && answered.Code == protocolv1.Code_CODE_UNKNOWN:
			return nil, connect.NewError(connect.CodeNotFound, err.Error())
		case wired && answered.Code == protocolv1.Code_CODE_DENIED:
			return nil, connect.NewError(connect.CodePermissionDenied, err.Error())
		case wired && answered.Code == protocolv1.Code_CODE_UNAVAILABLE:
			return nil, connect.NewError(connect.CodeUnavailable, err.Error())
		case wired && answered.Code == protocolv1.Code_CODE_LIMITED:
			return nil, connect.NewError(connect.CodeResourceExhausted, err.Error())
		}
		return nil, connect.NewError(connect.CodeUnknown, err.Error())
	}
	if result.GetResult() == nil {
		return structpb.NewNullValue(), nil
	}
	return result.GetResult(), nil
}
