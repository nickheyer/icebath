// Package wire is the link between icebath and the code of an extension: frames of the protocol, each the size of its message as a varint
// and the message in binary on a program's standard input and output, both sides asking and answering the other at once
package wire

import (
	"bufio"
	"errors"
	"fmt"
	"io"

	"google.golang.org/protobuf/encoding/protodelim"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Version of the protocol this package speaks, which icebath and the extension tell each other on load
const Version int32 = 2

// Largest frame either side sends or reads, room for a body of 64 MB and what goes with it
const MaxFrame = 128 << 20

// Failure of a frame larger than MaxFrame, which is never sent
var ErrTooLarge = fmt.Errorf("a frame may be at most %d MB", MaxFrame>>20)

// Failure of a request, as the side that served it said it
type Error struct {
	Message string
	Code    protocolv1.Code
}

func (e *Error) Error() string { return e.Message }

// Refusal of what the grants of the manifest do not allow
func Denied(format string, args ...any) error {
	return &Error{Message: fmt.Sprintf(format, args...), Code: protocolv1.Code_CODE_DENIED}
}

// Failure of a request for a registration or a kind of request the side does not have
func Unknown(format string, args ...any) error {
	return &Error{Message: fmt.Sprintf(format, args...), Code: protocolv1.Code_CODE_UNKNOWN}
}

// Refusal of a request asked more often than the side answers it
func Limited(format string, args ...any) error {
	return &Error{Message: fmt.Sprintf(format, args...), Code: protocolv1.Code_CODE_LIMITED}
}

// Refusal of a request nothing can answer now, such as a question in a session nobody watches
func Unavailable(format string, args ...any) error {
	return &Error{Message: fmt.Sprintf(format, args...), Code: protocolv1.Code_CODE_UNAVAILABLE}
}

// Wire form of a failure, its code kept when it has one and failed otherwise
func failure(err error) *protocolv1.Error {
	if known, ok := errors.AsType[*Error](err); ok {
		return &protocolv1.Error{Message: known.Message, Code: known.Code}
	}
	return &protocolv1.Error{Message: err.Error(), Code: protocolv1.Code_CODE_FAILED}
}

// Reply of the request with the id: its error, or its result, nothing answering with google.protobuf.Empty
func Reply(id int64, result proto.Message, err error) *protocolv1.Frame {
	reply := &protocolv1.Reply{}
	if err == nil {
		if result == nil || !result.ProtoReflect().IsValid() {
			result = &emptypb.Empty{}
		}
		reply.Result, err = anypb.New(result)
	}
	if err != nil {
		reply.Result, reply.Error = nil, failure(err)
	}
	return &protocolv1.Frame{Id: id, Body: &protocolv1.Frame_Reply{Reply: reply}}
}

// Reads the result of a reply into result unless it is nil, an answer of nothing leaving it as it is, and a failure as an *Error
func Answer(reply *protocolv1.Reply, result proto.Message) error {
	if failed := reply.GetError(); failed != nil {
		return &Error{Message: failed.GetMessage(), Code: failed.GetCode()}
	}
	got := reply.GetResult()
	if result == nil || got == nil || got.MessageIs(&emptypb.Empty{}) {
		return nil
	}
	return got.UnmarshalTo(result)
}

// Writes one frame, its size first, in a single write
func Write(w io.Writer, frame *protocolv1.Frame) error {
	size := proto.Size(frame)
	if size > MaxFrame {
		return ErrTooLarge
	}
	data := protowire.AppendVarint(make([]byte, 0, protowire.SizeVarint(uint64(size))+size), uint64(size))
	data, err := proto.MarshalOptions{UseCachedSize: true}.MarshalAppend(data, frame)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

// Reads one frame, io.EOF when the stream ended before it began
func Read(r *bufio.Reader, frame *protocolv1.Frame) error {
	return protodelim.UnmarshalOptions{MaxSize: MaxFrame}.UnmarshalFrom(r, frame)
}
