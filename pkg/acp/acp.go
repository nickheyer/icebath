// Package acp speaks the Agent Client Protocol, which editors and agents talk to each other in: JSON-RPC 2.0 messages, one to a line,
// over a stream both ends read and write. It holds the connection, the messages of the protocol and the names of its methods, for an
// agent that serves an editor and for a client that drives an agent alike
package acp

import (
	"errors"
	"fmt"
)

// Version of the protocol the package speaks
const ProtocolVersion = 1

// Methods an agent answers
const (
	MethodInitialize             = "initialize"
	MethodAuthenticate           = "authenticate"
	MethodSessionNew             = "session/new"
	MethodSessionLoad            = "session/load"
	MethodSessionList            = "session/list"
	MethodSessionClose           = "session/close"
	MethodSessionFork            = "session/fork"
	MethodSessionResume          = "session/resume"
	MethodSessionPrompt          = "session/prompt"
	MethodSessionCancel          = "session/cancel"
	MethodSessionSetMode         = "session/set_mode"
	MethodSessionSetModel        = "session/set_model"
	MethodSessionSetConfigOption = "session/set_config_option"
)

// Methods a client answers
const (
	MethodSessionUpdate            = "session/update"
	MethodSessionRequestPermission = "session/request_permission"
	MethodElicitationCreate        = "elicitation/create"
	MethodFSReadTextFile           = "fs/read_text_file"
	MethodFSWriteTextFile          = "fs/write_text_file"
	MethodTerminalCreate           = "terminal/create"
	MethodTerminalOutput           = "terminal/output"
	MethodTerminalRelease          = "terminal/release"
	MethodTerminalWaitForExit      = "terminal/wait_for_exit"
	MethodTerminalKill             = "terminal/kill"
)

// Notification either end sends to say it no longer waits for the answer to a request it made
const MethodCancelRequest = "$/cancel_request"

// Why a prompt stopped being answered
const (
	StopEndTurn         = "end_turn"
	StopMaxTokens       = "max_tokens"
	StopMaxTurnRequests = "max_turn_requests"
	StopRefusal         = "refusal"
	StopCancelled       = "cancelled"
)

// How a call of a tool stands
const (
	ToolPending    = "pending"
	ToolInProgress = "in_progress"
	ToolCompleted  = "completed"
	ToolFailed     = "failed"
)

// What kind of work a call of a tool is, which decides how an editor shows it
const (
	KindRead       = "read"
	KindEdit       = "edit"
	KindDelete     = "delete"
	KindMove       = "move"
	KindSearch     = "search"
	KindExecute    = "execute"
	KindThink      = "think"
	KindFetch      = "fetch"
	KindSwitchMode = "switch_mode"
	KindOther      = "other"
)

// What an answer to a request for permission does
const (
	AllowOnce    = "allow_once"
	AllowAlways  = "allow_always"
	RejectOnce   = "reject_once"
	RejectAlways = "reject_always"
)

// How a step of a plan stands, and how much it matters
const (
	PlanPending    = "pending"
	PlanInProgress = "in_progress"
	PlanCompleted  = "completed"
	PriorityHigh   = "high"
	PriorityMedium = "medium"
	PriorityLow    = "low"
)

// Codes of the failures a request is answered with: those of JSON-RPC, and the protocol's own
const (
	CodeParseError       = -32700
	CodeInvalidRequest   = -32600
	CodeMethodNotFound   = -32601
	CodeInvalidParams    = -32602
	CodeInternalError    = -32603
	CodeAuthRequired     = -32000
	CodeResourceNotFound = -32002
	CodeRequestCancelled = -32800
)

// A failure a request is answered with
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *Error) Error() string {
	if details, ok := e.Data.(map[string]any); ok {
		if said, ok := details["details"].(string); ok && said != "" {
			return e.Message + ": " + said
		}
	}
	return e.Message
}

// The other end has no such method
func MethodNotFound(method string) *Error {
	return &Error{Code: CodeMethodNotFound, Message: "Method not found", Data: map[string]any{"method": method}}
}

// What a request was sent with can't be what the method takes, for the reason given
func InvalidParams(why string) *Error {
	return &Error{Code: CodeInvalidParams, Message: "Invalid params", Data: map[string]any{"details": why}}
}

// The request failed on this end, for the reason given
func InternalError(why string) *Error {
	return &Error{Code: CodeInternalError, Message: "Internal error", Data: map[string]any{"details": why}}
}

// The agent takes no requests of sessions until the client authenticated
func AuthRequired(why string) *Error {
	return &Error{Code: CodeAuthRequired, Message: "Authentication required", Data: map[string]any{"details": why}}
}

// There is no such session, file or other thing the request names
func NotFound(what string) *Error {
	return &Error{Code: CodeResourceNotFound, Message: "Resource not found", Data: map[string]any{"uri": what}}
}

// The failure as the other end is told it: one of the protocol as it is, anything else as a failure of this end
func failure(err error) *Error {
	if told, ok := errors.AsType[*Error](err); ok {
		return told
	}
	return InternalError(err.Error())
}

// The stream ended or was closed while an answer was waited for
var ErrClosed = errors.New("The connection to the other end closed.")

// A message is longer than a line may be
type TooLong struct {
	Limit int
}

func (e *TooLong) Error() string {
	return fmt.Sprintf("A message of the other end is longer than the %d bytes one may be.", e.Limit)
}
