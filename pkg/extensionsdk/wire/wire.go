// Package wire implements the length-prefixed protobuf framing protocol between icebath and extensions.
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

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Version is the extension wire protocol version.
const Version int32 = 2

// MaxFrame is the maximum serialized frame size in bytes (128 MB).
const MaxFrame = 128 << 20

// ErrTooLarge indicates a serialized frame exceeds MaxFrame.
var ErrTooLarge = fmt.Errorf("frame exceeds %d MB limit", MaxFrame>>20)

// Error represents a structured error returned over the wire protocol.
type Error struct {
	Message string
	Code    protocolv1.Code
}

func (e *Error) Error() string { return e.Message }

// Denied constructs a permission-denied wire error.
func Denied(format string, args ...any) error {
	return &Error{Message: fmt.Sprintf(format, args...), Code: protocolv1.Code_CODE_DENIED}
}

// Unknown constructs a not-found or unsupported wire error.
func Unknown(format string, args ...any) error {
	return &Error{Message: fmt.Sprintf(format, args...), Code: protocolv1.Code_CODE_UNKNOWN}
}

// Limited constructs a rate-limit or quota wire error.
func Limited(format string, args ...any) error {
	return &Error{Message: fmt.Sprintf(format, args...), Code: protocolv1.Code_CODE_LIMITED}
}

// Unavailable constructs a temporary-unavailability wire error.
func Unavailable(format string, args ...any) error {
	return &Error{Message: fmt.Sprintf(format, args...), Code: protocolv1.Code_CODE_UNAVAILABLE}
}

func failure(err error) *protocolv1.Error {
	if known, ok := errors.AsType[*Error](err); ok {
		return &protocolv1.Error{Message: known.Message, Code: known.Code}
	}
	return &protocolv1.Error{Message: err.Error(), Code: protocolv1.Code_CODE_FAILED}
}

// Reply builds a response frame for the given request ID, encoding nil results as google.protobuf.Empty.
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

// Answer decodes a reply into result, or returns an *Error if the reply failed.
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

// Write serializes and writes a varint-length-delimited frame in a single write call.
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

// Read reads one length-delimited frame, returning io.EOF at a clean stream boundary.
func Read(r *bufio.Reader, frame *protocolv1.Frame) error {
	return protodelim.UnmarshalOptions{MaxSize: MaxFrame}.UnmarshalFrom(r, frame)
}
