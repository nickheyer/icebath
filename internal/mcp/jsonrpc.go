package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync/atomic"
)

// JSON-RPC 2.0 and MCP error codes.
const (
	CodeParseError                 = -32700
	CodeInvalidRequest             = -32600
	CodeMethodNotFound             = -32601
	CodeInvalidParams              = -32602
	CodeInternalError              = -32603
	CodeUnsupportedProtocolVersion = -32022
	// Transport closed while a request was pending.
	CodeConnectionClosed = -32000
	// The Mcp-Session-Id a request names is unknown or ended, so the client starts a new session.
	CodeSessionNotFound = -32001
	// Request blocked until the user completes a URL-mode elicitation in a browser.
	CodeURLElicitationRequired = -32042
)

// RPCError represents the error object in a JSON-RPC response.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Error formats the code, redacted message, and excerpted data while preserving raw server text in Message and Data.
func (e *RPCError) Error() string {
	if len(e.Data) > 0 && string(e.Data) != "null" {
		return fmt.Sprintf("MCP error %d: %s (%s)", e.Code, Redact(e.Message), excerpt(string(e.Data)))
	}
	return fmt.Sprintf("MCP error %d: %s", e.Code, Redact(e.Message))
}

// Message represents a JSON-RPC 2.0 request, notification, or response.
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
	// Transport failure that ended an awaited request, returned in place of Error
	cause error
}

func (m *Message) hasID() bool { return len(m.ID) > 0 && string(m.ID) != "null" }

func (m *Message) IsRequest() bool { return m.Method != "" && m.hasID() }

func (m *Message) IsNotification() bool { return m.Method != "" && !m.hasID() }

func (m *Message) IsResponse() bool {
	return m.Method == "" && m.hasID() && (m.Result != nil || m.Error != nil)
}

// IDKey returns a canonical map key for a raw JSON-RPC ID so string and numeric IDs with the same value match.
func IDKey(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return "s:" + text
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil {
		return "n:" + number.String()
	}
	return "r:" + string(raw)
}

var counter atomic.Int64

func nextID() json.RawMessage {
	return json.RawMessage(strconv.FormatInt(counter.Add(1), 10))
}

func NewRequest(method string, params any) (*Message, error) {
	raw, err := encodeParams(params)
	if err != nil {
		return nil, err
	}
	return &Message{JSONRPC: "2.0", ID: nextID(), Method: method, Params: raw}, nil
}

func NewNotification(method string, params any) (*Message, error) {
	raw, err := encodeParams(params)
	if err != nil {
		return nil, err
	}
	return &Message{JSONRPC: "2.0", Method: method, Params: raw}, nil
}

func NewResponse(id json.RawMessage, result any) (*Message, error) {
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	if string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	return &Message{JSONRPC: "2.0", ID: id, Result: raw}, nil
}

func NewErrorResponse(id json.RawMessage, code int, message string) *Message {
	return &Message{JSONRPC: "2.0", ID: id, Error: &RPCError{Code: code, Message: message}}
}

// encodeParams marshals params as JSON, converting nil to an empty JSON object.
func encodeParams(params any) (json.RawMessage, error) {
	if params == nil {
		return json.RawMessage("{}"), nil
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal JSON-RPC params: %w", err)
	}
	return raw, nil
}

// DecodeMessages parses a single JSON-RPC message or a batch array. A batch with a null element is refused whole, since every caller
// takes each batch element for a message.
func DecodeMessages(data []byte) ([]*Message, error) {
	trimmed := trimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("server sent an empty message")
	}
	if trimmed[0] == '[' {
		var batch []*Message
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			return nil, fmt.Errorf("invalid JSON-RPC batch from server: %w", err)
		}
		if at := slices.Index(batch, nil); at >= 0 {
			return nil, fmt.Errorf("invalid JSON-RPC batch from server: element %d is null", at)
		}
		return batch, nil
	}
	var one Message
	if err := json.Unmarshal(trimmed, &one); err != nil {
		return nil, fmt.Errorf("invalid JSON-RPC message from server: %w", err)
	}
	return []*Message{&one}, nil
}

// malformed returns the JSON-RPC error code and message for a client's frame that DecodeMessages refused with err, or that is an empty
// batch when err is nil, following JSON-RPC 2.0: a parse error for text that is not JSON, and an invalid request for JSON that is not a
// message or a batch of messages.
func malformed(frame []byte, err error) (int, string) {
	switch {
	case err == nil:
		return CodeInvalidRequest, "The batch is empty. Send at least one message in it."
	case !json.Valid(frame):
		return CodeParseError, "The message is not valid JSON. Send one JSON-RPC message, or a batch of them."
	}
	return CodeInvalidRequest, "The message is not a JSON-RPC message or a batch of them. Send each message as a JSON object."
}

func trimSpace(b []byte) []byte {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return b[i:]
}

// RPCCode returns the JSON-RPC error code in err, or 0 if err is not an *RPCError.
func RPCCode(err error) int {
	if rpc, ok := errors.AsType[*RPCError](err); ok {
		return rpc.Code
	}
	return 0
}
