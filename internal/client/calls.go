package client

import (
	"strings"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	optionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/options/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Class is how long a client waits for the answer to a call.
type Class int

const (
	// Prompt calls expect an answer at once and time out after the configured wait.
	Prompt Class = iota
	// Long calls (installs, downloads, model calls, backups) run with no deadline of the client's own.
	Long
	// Stream calls stay open while active and probe the server once they have been quiet for the wait.
	Stream
)

// Least is the shortest wait a call is given.
const Least = 5 * time.Second

// Offered is how long a program offers to send a timed-out call again before it fails the call.
const Offered = 30 * time.Second

// method returns the protobuf method spec describes, or nil for a spec whose schema is not a protobuf method.
func method(spec connect.Spec) protoreflect.MethodDescriptor {
	md, _ := spec.Schema.(protoreflect.MethodDescriptor)
	return md
}

// Of returns the class of the call spec describes: Stream for every streaming call, Long for a unary call whose method option
// (icebath.options.v1.call) is CALL_CLASS_LONG, and Prompt for every other unary call, a spec with no protobuf schema included.
func Of(spec connect.Spec) Class {
	if spec.StreamType != connect.StreamTypeUnary {
		return Stream
	}
	md := method(spec)
	if md == nil {
		return Prompt
	}
	if class, _ := proto.GetExtension(md.Options(), optionsv1.E_Call).(optionsv1.CallClass); class == optionsv1.CallClass_CALL_CLASS_LONG {
		return Long
	}
	return Prompt
}

// Waited clamps wait to at least Least, or returns 0 when wait is not positive.
func Waited(wait time.Duration) time.Duration {
	if wait <= 0 {
		return 0
	}
	return max(wait, Least)
}

// Deadline returns the deadline of a call of class under wait, or 0 for a class that is not Prompt.
func Deadline(class Class, wait time.Duration) time.Duration {
	if class != Prompt {
		return 0
	}
	return Waited(wait)
}

// Quiet returns how long a stream of class stays quiet under wait before the server is probed, or 0 for a class that is not Stream.
func Quiet(class Class, wait time.Duration) time.Duration {
	if class != Stream {
		return 0
	}
	return Waited(wait)
}

// Title turns an RPC procedure path into words a person reads, such as "Session list".
func Title(procedure string) string {
	service, name, ok := strings.Cut(strings.TrimPrefix(procedure, "/"), "/")
	if !ok {
		return strs.Filled(procedure, "A call")
	}
	if dot := strings.LastIndexByte(service, '.'); dot >= 0 {
		service = service[dot+1:]
	}
	named := words(strings.TrimSuffix(service, "Service"))
	if named == "" {
		return strs.Lower(words(name))
	}
	return named + " " + strs.Lower(words(name))
}

// words splits a PascalCase identifier into words separated by spaces.
func words(name string) string {
	var out strings.Builder
	runes := []rune(name)
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) && (unicode.IsLower(runes[i-1]) || i+1 < len(runes) && unicode.IsLower(runes[i+1])) {
			out.WriteByte(' ')
			r = unicode.ToLower(r)
		}
		out.WriteRune(r)
	}
	return out.String()
}

// Restartable reports whether the call spec describes opens or reads a session and may be sent again, once the server it went to
// restarted before answering, to the server that takes the settings folder over: its method option (icebath.options.v1.restartable)
// is set. A request that changes something is sent again only when it carries a request id.
func Restartable(spec connect.Spec) bool {
	md := method(spec)
	if md == nil {
		return false
	}
	restartable, _ := proto.GetExtension(md.Options(), optionsv1.E_Restartable).(bool)
	return restartable
}

// Repeatable reports whether sending the call spec describes a second time changes nothing the first did not: its method has no side
// effects, or is idempotent.
func Repeatable(spec connect.Spec) bool {
	return spec.IdempotencyLevel == connect.IdempotencyNoSideEffects || spec.IdempotencyLevel == connect.IdempotencyIdempotent
}

// TimedOut is a call that got no answer within its wait.
type TimedOut struct {
	Procedure string
	Wait      time.Duration
	// Changes is set when sending the call again could repeat a change the first one made
	Changes bool
}

func (t *TimedOut) Error() string {
	return t.Said() + " If this persists, check the server logs."
}

// Said returns the sentence that says the call timed out, with a warning to check the change first when Changes is set.
func (t *TimedOut) Said() string {
	said := Title(t.Procedure) + " timed out after " + strs.Span(t.Wait)
	if t.Changes {
		return said + ". Check whether the change took effect before retrying."
	}
	return said + "."
}

// Silent is a stream that stayed quiet for its wait and whose server did not answer the probe that followed.
type Silent struct {
	Procedure string
	Wait      time.Duration
}

func (s *Silent) Error() string {
	return Title(s.Procedure) + " was idle for " + strs.Span(s.Wait) + ". The server did not respond. Reconnecting."
}
