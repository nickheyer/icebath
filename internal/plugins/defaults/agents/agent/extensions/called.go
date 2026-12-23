package extensions

import (
	"cmp"
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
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

// Methods waits for the profile's enabled extensions that are still starting, then lists the methods they registered by extension
// and by name. A registration with a key that is not a method name is left out, so every listed method can be called.
func (a answers) Methods(ctx context.Context, cfg *config.Config) []*agentv1.ExtensionMethod {
	return methodsOf(a.host.Settled(ctx, cfg))
}

// methodsOf collects and sorts valid extension methods registered by guests.
func methodsOf(guests []*extensions.Guest) []*agentv1.ExtensionMethod {
	var out []*agentv1.ExtensionMethod
	named := methodName()
	for _, guest := range guests {
		e := guest.Extension()
		for _, item := range extensions.Specs[agentv1.Method](guest) {
			if named.MatchString(item.Key) {
				out = append(out, &agentv1.ExtensionMethod{Extension: e.Name, Title: e.Title(), Name: item.Key, About: item.Spec.GetAbout()})
			}
		}
	}
	slices.SortFunc(out, func(x, y *agentv1.ExtensionMethod) int {
		return cmp.Or(cmp.Compare(x.GetExtension(), y.GetExtension()), cmp.Compare(x.GetName(), y.GetName()))
	})
	return out
}

// methodsDigest summarizes the registered methods for running guests in profile to detect method changes.
func (a answers) methodsDigest(profile string) string {
	listed := methodsOf(a.host.Running(profile))
	var out strings.Builder
	for _, m := range listed {
		out.WriteString(m.GetExtension())
		out.WriteByte(0)
		out.WriteString(m.GetTitle())
		out.WriteByte(0)
		out.WriteString(m.GetName())
		out.WriteByte(0)
		out.WriteString(m.GetAbout())
		out.WriteByte('\n')
	}
	return out.String()
}

// Watch calls fn with a profile name whenever that profile's extensions change the methods they registered, and with an empty name
// when any profile's extensions may have. It returns the function that stops the calls.
func (a answers) Watch(fn func(profile string)) (stop func()) {
	var mu sync.Mutex
	seen := map[string]string{}
	return a.host.Listen(func(profile string) {
		if profile == "" {
			fn("")
			return
		}
		digest := a.methodsDigest(profile)
		mu.Lock()
		prev, ok := seen[profile]
		changed := !ok || prev != digest
		seen[profile] = digest
		mu.Unlock()
		if changed {
			fn(profile)
		}
	})
}

// Call runs one method on an enabled extension (starting the extension if needed) and returns the JSON value it answered.
// Missing extensions or methods answer not found, and disabled or failed extensions answer unavailable.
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
		if _, found := a.host.Extension(cfg, extension); !found {
			return nil, connect.NewError(connect.CodeNotFound, "Extension "+extension+" is not installed in this profile.")
		}
		var err error
		guest, err = a.host.Up(cfg, extension)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err.Error())
		}
	}
	registered := false
	for _, item := range extensions.Specs[agentv1.Method](guest) {
		registered = registered || item.Key == method
	}
	if !registered {
		return nil, connect.NewError(connect.CodeNotFound, "Extension "+guest.Extension().Title()+" has no method named "+method+".")
	}
	ctx = extensions.ForSession(ctx, session)
	var result agentv1.MethodResult
	err := guest.Call(ctx, methodKind.Name(), method, &agentv1.MethodCall{SessionId: session, Params: params}, &result, methodLimit)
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
		case wired && answered.Code == protocolv1.Code_CODE_FAILED:
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return nil, connect.NewError(connect.CodeUnknown, err.Error())
	}
	if result.GetResult() == nil {
		return structpb.NewNullValue(), nil
	}
	return result.GetResult(), nil
}
