package server

import (
	"context"
	"regexp"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Headers a window names the profile it works on in and itself with, on every request of its connection
const (
	ProfileHeader = "Icebath-Profile"
	WindowHeader  = "Icebath-Window"
)

type (
	windowKey   struct{}
	windowIDKey struct{}
)

// Id a window names itself with: hex digits, so it can name a file
var windowID = regexp.MustCompile(`^[0-9a-f]{16,64}$`)

// Answers each window on the profile it works on: a request whose profile field is empty takes the one its window names, so windows that
// reach one server never move each other, and the handlers read the window's profile through Window and the window itself through WindowID
func windowed(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		info, ok := connect.CallInfoForServerContext(ctx)
		if !ok {
			return next(ctx, spec, stream)
		}
		if id := strings.TrimSpace(info.RequestHeader().Get(WindowHeader)); windowID.MatchString(id) {
			ctx = context.WithValue(ctx, windowIDKey{}, id)
		}
		profile := strings.TrimSpace(info.RequestHeader().Get(ProfileHeader))
		if profile == "" {
			return next(ctx, spec, stream)
		}
		return next(context.WithValue(ctx, windowKey{}, profile), spec, &profiled{ServerStream: stream, profile: profile})
	}
}

// Id of the window a request came from, empty for a caller that names none
func WindowID(ctx context.Context) string {
	id, _ := ctx.Value(windowIDKey{}).(string)
	return id
}

// Stream of a request of a window, whose messages that name no profile take the window's
type profiled struct {
	connect.ServerStream
	profile string
}

func (p *profiled) Receive(msg any) error {
	if err := p.ServerStream.Receive(msg); err != nil {
		return err
	}
	if message, ok := msg.(proto.Message); ok {
		fill(message.ProtoReflect(), p.profile)
	}
	return nil
}

// Sets the message's own field named profile, when it is one text and empty, to the profile
func fill(message protoreflect.Message, profile string) {
	field := message.Descriptor().Fields().ByName("profile")
	if field == nil || field.Kind() != protoreflect.StringKind || field.IsList() || field.IsMap() {
		return
	}
	if message.Get(field).String() == "" {
		message.Set(field, protoreflect.ValueOfString(profile))
	}
}

// Profile the window a request came from works on, empty for a caller that names none, such as the command line
func Window(ctx context.Context) string {
	profile, _ := ctx.Value(windowKey{}).(string)
	return profile
}

// Whether the request came over the network from another process, rather than from a window of this one
func Remote(ctx context.Context) bool {
	info, ok := connect.CallInfoForServerContext(ctx)
	return ok && info.PeerAddr != ""
}
