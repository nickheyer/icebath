package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
)

// ErrRPCStreamCapped is returned by InvokeRPC when a server-streaming RPC reaches the per-call message cap without EOF.
var ErrRPCStreamCapped = errors.New("stream message cap reached")

const rpcStreamMessageCap = 50

// RPCMethod describes one RPC on a ConnectRPC service discovered from registered protobuf descriptors.
type RPCMethod struct {
	Name      string
	Procedure string
	Streaming bool
	ClientStr bool
	Desc      protoreflect.MethodDescriptor
}

// RPCService describes one icebath.* ConnectRPC service and its methods.
type RPCService struct {
	FullName string
	Short    string
	Category string
	Methods  []RPCMethod
}

// DiscoverServices enumerates every registered icebath.* ConnectRPC service from protoregistry.GlobalFiles.
func DiscoverServices() []RPCService {
	seen := make(map[string]bool)
	var out []RPCService
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		pkg := string(fd.Package())
		if !strings.HasPrefix(pkg, "icebath.") {
			return true
		}
		svcs := fd.Services()
		for i := range svcs.Len() {
			sd := svcs.Get(i)
			full := string(sd.FullName())
			if seen[full] {
				continue
			}
			seen[full] = true
			methods := make([]RPCMethod, 0, sd.Methods().Len())
			for j := range sd.Methods().Len() {
				md := sd.Methods().Get(j)
				methods = append(methods, RPCMethod{
					Name:      string(md.Name()),
					Procedure: "/" + full + "/" + string(md.Name()),
					Streaming: md.IsStreamingServer(),
					ClientStr: md.IsStreamingClient(),
					Desc:      md,
				})
			}
			out = append(out, RPCService{
				FullName: full,
				Short:    string(sd.Name()),
				Category: serviceCategory(pkg),
				Methods:  methods,
			})
		}
		return true
	})
	slices.SortFunc(out, func(a, b RPCService) int {
		if c := strings.Compare(a.Category, b.Category); c != 0 {
			return c
		}
		return strings.Compare(a.Short, b.Short)
	})
	return out
}

func serviceCategory(pkg string) string {
	parts := strings.Split(strings.TrimPrefix(pkg, "icebath."), ".")
	if len(parts) == 0 {
		return "System"
	}
	if parts[0] == "plugins" && len(parts) > 1 {
		switch parts[1] {
		case "agent", "checkpoints", "projects", "worktrees":
			return "Session"
		case "llamacpp", "codexappserver", "generate", "relay", "egress", "web":
			return "Models"
		case "cron", "batch", "kanban", "loops", "webhooks", "teamspipeline":
			return "Automation"
		case "rooms", "bots", "connector", "slack", "messaging":
			return "People"
		case "mcp", "skills", "hooks", "lsp", "curator", "design", "langfuse", "nemorelay", "securityguidance", "diskcleanup":
			return "Extensions"
		default:
			return "Tools"
		}
	}
	switch parts[0] {
	case "sessions", "approvals", "prompt", "references", "terminal":
		return "Session"
	case "provider", "proxy", "speech":
		return "Models"
	case "tools", "vault", "secrets":
		return "Tools"
	case "runner", "trajectories":
		return "Automation"
	case "gateway", "peers":
		return "People"
	case "extensions", "memory", "monitoring":
		return "Extensions"
	default:
		return "System"
	}
}

// SampleRequestJSON builds a minimal, editable JSON skeleton showing the top-level fields of md's input message.
func SampleRequestJSON(md protoreflect.MethodDescriptor) string {
	if md == nil {
		return "{}"
	}
	in := md.Input()
	fields := in.Fields()
	if fields.Len() == 0 {
		return "{}"
	}
	m := make(map[string]any, min(fields.Len(), 10))
	seenOneof := make(map[protoreflect.FullName]bool)
	for i := 0; i < fields.Len() && len(m) < 10; i++ {
		f := fields.Get(i)
		var ooName protoreflect.FullName
		if oo := f.ContainingOneof(); oo != nil && !oo.IsSynthetic() {
			ooName = oo.FullName()
			if seenOneof[ooName] {
				continue
			}
		}
		val, ok := sampleFieldValue(f)
		if !ok {
			continue
		}
		if ooName != "" {
			seenOneof[ooName] = true
		}
		m[f.JSONName()] = val
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func sampleFieldValue(f protoreflect.FieldDescriptor) (any, bool) {
	switch {
	case f.IsList():
		return []any{}, true
	case f.IsMap():
		return map[string]any{}, true
	case f.Kind() == protoreflect.BoolKind:
		return false, true
	case f.Kind() == protoreflect.StringKind, f.Kind() == protoreflect.BytesKind:
		return "", true
	case f.Kind() == protoreflect.MessageKind:
		switch f.Message().FullName() {
		case "google.protobuf.Timestamp":
			return nil, false
		case "google.protobuf.Duration":
			return "0s", true
		case "google.protobuf.FieldMask",
			"google.protobuf.StringValue",
			"google.protobuf.BytesValue":
			return "", true
		case "google.protobuf.BoolValue":
			return false, true
		case "google.protobuf.ListValue":
			return []any{}, true
		case "google.protobuf.Int32Value",
			"google.protobuf.UInt32Value",
			"google.protobuf.Int64Value",
			"google.protobuf.UInt64Value",
			"google.protobuf.FloatValue",
			"google.protobuf.DoubleValue":
			return 0, true
		default:
			return map[string]any{}, true
		}
	case f.Kind() == protoreflect.GroupKind:
		return map[string]any{}, true
	default:
		return 0, true
	}
}

// InvokeRPC invokes any unary or server-streaming icebath RPC dynamically using client.Conn().
func (a *App) InvokeRPC(ctx context.Context, method RPCMethod, reqJSON string, onMsg func(formatted string)) (time.Duration, error) {
	c := a.Client()
	if c == nil {
		return 0, errors.New("not connected to an icebath server")
	}
	if method.Desc == nil {
		return 0, errors.New("missing method descriptor")
	}
	if method.ClientStr {
		return 0, errors.New("client-streaming and bidi RPCs require a dedicated UI flow")
	}
	reqMsg := dynamicpb.NewMessage(method.Desc.Input())
	trimmed := strings.TrimSpace(reqJSON)
	if trimmed != "" && trimmed != "{}" {
		unm := protojson.UnmarshalOptions{DiscardUnknown: false}
		if err := unm.Unmarshal([]byte(trimmed), reqMsg); err != nil {
			return 0, fmt.Errorf("invalid request JSON: %w", err)
		}
	}
	marsh := protojson.MarshalOptions{Multiline: true, Indent: "  ", EmitDefaultValues: true}
	start := time.Now()

	if !method.Streaming {
		resMsg := dynamicpb.NewMessage(method.Desc.Output())
		spec := connect.Spec{
			StreamType: connect.StreamTypeUnary,
			Schema:     method.Desc,
			Procedure:  method.Procedure,
		}
		if err := c.Conn().CallUnary(ctx, spec, reqMsg, resMsg); err != nil {
			return time.Since(start), err
		}
		b, err := marsh.Marshal(resMsg)
		if err != nil {
			return time.Since(start), err
		}
		if onMsg != nil {
			onMsg(string(b))
		}
		return time.Since(start), nil
	}

	spec := connect.Spec{
		StreamType: connect.StreamTypeServer,
		Schema:     method.Desc,
		Procedure:  method.Procedure,
	}
	stream, err := c.Conn().CallServerStream(ctx, spec, reqMsg)
	if err != nil {
		return time.Since(start), err
	}
	defer stream.Close()
	for count := 0; count < rpcStreamMessageCap; count++ {
		resMsg := dynamicpb.NewMessage(method.Desc.Output())
		if rerr := stream.Receive(resMsg); rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return time.Since(start), nil
			}
			return time.Since(start), rerr
		}
		b, merr := marsh.Marshal(resMsg)
		if merr != nil {
			return time.Since(start), merr
		}
		if onMsg != nil {
			onMsg(string(b))
		}
	}
	return time.Since(start), ErrRPCStreamCapped
}
