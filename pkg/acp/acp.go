// Package acp implements the Agent Client Protocol over newline-delimited JSON-RPC 2.0 streams for both clients and agents.
package acp

import (
	"errors"
	"fmt"
)

// ProtocolVersion is the ACP version implemented by this package.
const ProtocolVersion = 1

// Agent JSON-RPC method names.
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

// Client JSON-RPC method names.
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

// MethodCancelRequest cancels an in-flight request.
const MethodCancelRequest = "$/cancel_request"

// Prompt stop reasons.
const (
	StopEndTurn         = "end_turn"
	StopMaxTokens       = "max_tokens"
	StopMaxTurnRequests = "max_turn_requests"
	StopRefusal         = "refusal"
	StopCancelled       = "cancelled"
)

// Tool call lifecycle states.
const (
	ToolPending    = "pending"
	ToolInProgress = "in_progress"
	ToolCompleted  = "completed"
	ToolFailed     = "failed"
)

// Tool call categories for editor display.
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

// Permission decision outcomes.
const (
	AllowOnce    = "allow_once"
	AllowAlways  = "allow_always"
	RejectOnce   = "reject_once"
	RejectAlways = "reject_always"
)

// Plan entry statuses and priority levels.
const (
	PlanPending    = "pending"
	PlanInProgress = "in_progress"
	PlanCompleted  = "completed"
	PriorityHigh   = "high"
	PriorityMedium = "medium"
	PriorityLow    = "low"
)

// JSON-RPC and ACP error codes.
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

// Error represents a JSON-RPC 2.0 error response.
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

// MethodNotFound returns an error indicating method is unsupported.
func MethodNotFound(method string) *Error {
	return &Error{Code: CodeMethodNotFound, Message: "Method not found", Data: map[string]any{"method": method}}
}

// InvalidParams returns an invalid-parameters error with details.
func InvalidParams(why string) *Error {
	return &Error{Code: CodeInvalidParams, Message: "Invalid params", Data: map[string]any{"details": why}}
}

// InternalError returns an internal error with details.
func InternalError(why string) *Error {
	return &Error{Code: CodeInternalError, Message: "Internal error", Data: map[string]any{"details": why}}
}

// AuthRequired returns an authentication-required error with details.
func AuthRequired(why string) *Error {
	return &Error{Code: CodeAuthRequired, Message: "Authentication required", Data: map[string]any{"details": why}}
}

// NotFound returns a resource-not-found error for URI.
func NotFound(what string) *Error {
	return &Error{Code: CodeResourceNotFound, Message: "Resource not found", Data: map[string]any{"uri": what}}
}

// failure converts err into an *Error, wrapping non-protocol errors as internal errors.
func failure(err error) *Error {
	if told, ok := errors.AsType[*Error](err); ok {
		return told
	}
	return InternalError(err.Error())
}

// ErrClosed indicates the underlying connection was closed.
var ErrClosed = errors.New("connection closed")

// Panic is the error Serve returns, and the calls still waiting on the connection fail with, when reading a message panicked. The panic
// and its stack go to the error log and the connection closes, so the process keeps running.
type Panic struct {
	// Value is the recovered panic value.
	Value any
}

func (e *Panic) Error() string {
	return fmt.Sprintf("the connection closed because reading a message panicked: %v", e.Value)
}

// Unwrap reports the connection as closed, so a caller checking for ErrClosed treats it like any other ended connection.
func (e *Panic) Unwrap() error { return ErrClosed }

// TooLong indicates an incoming message exceeded the maximum line length.
type TooLong struct {
	Limit int
}

func (e *TooLong) Error() string {
	return fmt.Sprintf("message exceeds %d byte limit", e.Limit)
}
