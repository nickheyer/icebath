package kernel

import (
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/lotekrelay/icebath/v2/internal/server"
	optionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/options/v1"
)

// sessionOpens are the RPCs a client sends again, unchanged, to the server that takes a settings folder over after the server it went
// to restarted: the list TestRestartableNamesSessionOpens in internal/client pins.
var sessionOpens = []protoreflect.FullName{
	"icebath.sessions.v1.SessionService.Branch",
	"icebath.sessions.v1.SessionService.Continue",
	"icebath.sessions.v1.SessionService.Create",
	"icebath.sessions.v1.SessionService.Expand",
	"icebath.sessions.v1.SessionService.Get",
	"icebath.sessions.v1.SessionService.Jump",
	"icebath.sessions.v1.SessionService.Lost",
	"icebath.sessions.v1.SessionService.Page",
	"icebath.sessions.v1.SessionService.Prompts",
	"icebath.sessions.v1.SessionService.Recap",
	"icebath.sessions.v1.SessionService.Resolve",
	"icebath.sessions.v1.SessionService.Stored",
	"icebath.sessions.v1.SessionService.Timeline",
}

// repeatFields are the names of the request fields a server answers a repeated request by, so that sending it twice equals sending it
// once.
var repeatFields = []protoreflect.Name{"request_id", "operation_id", "idempotency_key"}

// TestEveryRPCCarriesOptionsAClientCanTrust verifies the method options of every RPC the composed server mounts, which a client reads to
// decide whether it may send a call again after a lost connection, how long it waits for the answer, and whether it may send the call to
// the server that took a settings folder over: every mounted method is the registry's own, every icebath service in the registry is
// mounted, a request that carries a request ID is IDEMPOTENT, a stream carries no call class, a call class is only ever written as
// CALL_CLASS_LONG, a unary call whose guard can wait for the person's /confirm is CALL_CLASS_LONG, and only the pinned session opens
// are restartable, each of them unary and safe to send twice.
func TestEveryRPCCarriesOptionsAClientCanTrust(t *testing.T) {
	srv := composedServer(t)
	// A caller nothing proves the person started waits up to two minutes for /confirm on a procedure held to one of these.
	confirmed := map[string]bool{}
	for _, procedure := range srv.Guarding(server.CanLower, server.CanLock) {
		confirmed[procedure] = true
	}
	mounted := map[protoreflect.FullName]bool{}
	for _, spec := range slices.Collect(srv.Services().Specs()) {
		md, ok := spec.Schema.(protoreflect.MethodDescriptor)
		if !ok {
			t.Errorf("%s is mounted without a method descriptor, so no client can read its options.", spec.Procedure)
			continue
		}
		name := md.FullName()
		if mounted[name] {
			t.Errorf("%s is mounted twice.", name)
		}
		mounted[name] = true
		found, err := protoregistry.GlobalFiles.FindDescriptorByName(name)
		if err != nil {
			t.Errorf("%s is mounted, and its service %s is missing from the protobuf registry: %v", spec.Procedure, md.Parent().FullName(),
				err)
			continue
		}
		if registered, ok := found.(protoreflect.MethodDescriptor); !ok || registered.ParentFile().Path() != md.ParentFile().Path() {
			t.Errorf("%s is mounted with a descriptor from %s, and the registry holds another one for it.", spec.Procedure,
				md.ParentFile().Path())
		}
		if want := "/" + string(md.Parent().FullName()) + "/" + string(md.Name()); spec.Procedure != want {
			t.Errorf("%s is mounted at %s, and its descriptor names the route %s.", name, spec.Procedure, want)
		}
		trusted(t, spec, md)
		if confirmed[spec.Procedure] && !md.IsStreamingClient() && !md.IsStreamingServer() {
			if class, _ := proto.GetExtension(md.Options(), optionsv1.E_Call).(optionsv1.CallClass); class != optionsv1.CallClass_CALL_CLASS_LONG {
				t.Errorf("%s is held to a capability whose guard can wait two minutes for the person's /confirm, and it is not "+
					"CALL_CLASS_LONG, so a client gives up on it first.", name)
			}
		}
	}
	protoregistry.GlobalFiles.RangeFiles(func(file protoreflect.FileDescriptor) bool {
		if !strings.HasPrefix(string(file.Package()), "icebath.") {
			return true
		}
		services := file.Services()
		for i := range services.Len() {
			methods := services.Get(i).Methods()
			for j := range methods.Len() {
				if md := methods.Get(j); !mounted[md.FullName()] {
					t.Errorf("%s is declared in %s, and the composed server does not serve it.", md.FullName(), file.Path())
				}
			}
		}
		return true
	})
	for _, name := range sessionOpens {
		if !mounted[name] {
			t.Errorf("%s is pinned as a session open a client carries across a restart, and the composed server does not serve it.", name)
		}
	}
}

// trusted checks the options of md, mounted as spec, against the rules a client relies on.
func trusted(t *testing.T, spec connect.Spec, md protoreflect.MethodDescriptor) {
	t.Helper()
	name := md.FullName()
	options, _ := md.Options().(*descriptorpb.MethodOptions)
	level := options.GetIdempotencyLevel()
	mountedAs := connect.IdempotencyUnknown
	switch level {
	case descriptorpb.MethodOptions_NO_SIDE_EFFECTS:
		mountedAs = connect.IdempotencyNoSideEffects
	case descriptorpb.MethodOptions_IDEMPOTENT:
		mountedAs = connect.IdempotencyIdempotent
	}
	if spec.IdempotencyLevel != mountedAs {
		t.Errorf("%s is mounted as %s, and its method option says %s, so a generated client and the server disagree.", name,
			spec.IdempotencyLevel, level)
	}
	repeatable := level == descriptorpb.MethodOptions_NO_SIDE_EFFECTS || level == descriptorpb.MethodOptions_IDEMPOTENT
	streams := md.IsStreamingClient() || md.IsStreamingServer()
	if proto.HasExtension(md.Options(), optionsv1.E_Call) {
		class, _ := proto.GetExtension(md.Options(), optionsv1.E_Call).(optionsv1.CallClass)
		switch {
		case streams:
			t.Errorf("%s streams, so a client never gives it a deadline, and it carries the call class %s.", name, class)
		case class != optionsv1.CallClass_CALL_CLASS_LONG:
			t.Errorf("%s writes the call class %s, which a client takes when no class is written. Only CALL_CLASS_LONG is written.",
				name, class)
		}
	}
	pinned := slices.Contains(sessionOpens, name)
	if proto.HasExtension(md.Options(), optionsv1.E_Restartable) {
		restartable, _ := proto.GetExtension(md.Options(), optionsv1.E_Restartable).(bool)
		switch {
		case !restartable:
			t.Errorf("%s writes restartable = false, which a client takes when nothing is written.", name)
		case !pinned:
			t.Errorf("%s is restartable, and it is not one of the session opens a client carries across a restart: %v", name,
				sessionOpens)
		case streams:
			t.Errorf("%s is restartable, and it streams, which a client never carries across a restart.", name)
		case !repeatable:
			t.Errorf("%s is restartable, so a client sends it again to the next server, and it is neither NO_SIDE_EFFECTS nor IDEMPOTENT.",
				name)
		}
	} else if pinned {
		t.Errorf("%s is pinned as a session open a client carries across a restart, and it is not restartable.", name)
	}
	fields := md.Input().Fields()
	for _, key := range repeatFields {
		field := fields.ByName(key)
		if field == nil {
			continue
		}
		if field.Kind() != protoreflect.StringKind || field.Cardinality() == protoreflect.Repeated {
			t.Errorf("%s answers a repeated request by %s, which is not a single string.", name, field.FullName())
		}
		if level != descriptorpb.MethodOptions_IDEMPOTENT {
			t.Errorf("%s answers a repeated request by %s, so sending it twice equals sending it once, and it is %s, not IDEMPOTENT.",
				name, key, level)
		}
	}
}
