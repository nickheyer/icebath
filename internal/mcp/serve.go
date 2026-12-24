package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"sync"
)

// ServerTool is a tool a Server offers to the MCP clients it answers.
type ServerTool struct {
	Name        string
	Description string
	InputSchema map[string]any
	// Handler runs the tool. An error it returns reaches the client as a tool result marked as an error.
	Handler func(ctx context.Context, arguments map[string]any) (string, error)
}

// Server is icebath's side of one MCP session: it answers the handshake, ping, the tool list and tool calls, and says when the tool
// list changed. It takes one message at a time (Answer), so a transport carries the session: Exchange for a stream of messages, Serving
// for Streamable HTTP.
type Server struct {
	Name         string
	Version      string
	Instructions string
	// Tools returns the tools the server offers now. Every tools/list and tools/call asks for them again.
	Tools func(ctx context.Context) ([]ServerTool, error)
	// Follow calls changed whenever the tools Tools returns may have changed, until the returned function runs. Nil when they never
	// change, and the server then declares no tool list notifications.
	Follow func(changed func()) (stop func())
	mu     sync.Mutex
	// Protocol revision the session agreed on in initialize, empty before it.
	agreed string
	// Digest of the tool list tools/list last answered with, empty before the first.
	listed string
}

// Agreed returns the protocol revision the session agreed on in initialize, empty before it.
func (s *Server) Agreed() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agreed
}

// tools returns the tools the server offers now, none when it has no Tools.
func (s *Server) tools(ctx context.Context) ([]ServerTool, error) {
	if s.Tools == nil {
		return nil, nil
	}
	return s.Tools(ctx)
}

// digest sums what a client learns of tools from tools/list, so a change of any name, description or schema changes it.
func digest(tools []ServerTool) string {
	listed := make([]map[string]any, len(tools))
	for i, tool := range tools {
		listed[i] = map[string]any{"name": tool.Name, "description": tool.Description, "inputSchema": tool.InputSchema}
	}
	data, _ := json.Marshal(listed)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Answer answers one message of the session: the reply to a request, or nil for a notification or a response. ctx bounds the work the
// request starts, such as a tool call.
func (s *Server) Answer(ctx context.Context, msg *Message) *Message {
	if !msg.IsRequest() {
		return nil
	}
	switch msg.Method {
	case MethodInitialize:
		var params InitializeParams
		if len(msg.Params) > 0 && json.Unmarshal(msg.Params, &params) != nil {
			return NewErrorResponse(msg.ID, CodeInvalidParams, "The initialize parameters are not valid.")
		}
		version := HandshakeVersion
		if handshakeVersion(params.ProtocolVersion) {
			version = params.ProtocolVersion
		}
		s.mu.Lock()
		s.agreed = version
		s.mu.Unlock()
		return reply(msg.ID, InitializeResult{ProtocolVersion: version,
			Capabilities: &ServerCapabilities{Tools: map[string]any{"listChanged": s.Follow != nil}},
			ServerInfo:   Implementation{Name: s.Name, Version: s.Version}, Instructions: s.Instructions}, nil)
	case MethodPing:
		return reply(msg.ID, map[string]any{}, nil)
	case MethodToolsList:
		tools, err := s.tools(ctx)
		if err != nil {
			return NewErrorResponse(msg.ID, CodeInternalError, err.Error())
		}
		listed := make([]Tool, len(tools))
		for i, tool := range tools {
			schema := tool.InputSchema
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			listed[i] = Tool{Name: tool.Name, Description: tool.Description, InputSchema: schema}
		}
		s.mu.Lock()
		s.listed = digest(tools)
		s.mu.Unlock()
		return reply(msg.ID, map[string]any{"tools": listed}, nil)
	case MethodToolsCall:
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if json.Unmarshal(msg.Params, &params) != nil {
			return NewErrorResponse(msg.ID, CodeInvalidParams, "The tools/call parameters are not valid.")
		}
		tools, err := s.tools(ctx)
		if err != nil {
			return NewErrorResponse(msg.ID, CodeInternalError, err.Error())
		}
		at := slices.IndexFunc(tools, func(tool ServerTool) bool { return tool.Name == params.Name })
		if at < 0 || tools[at].Handler == nil {
			return NewErrorResponse(msg.ID, CodeInvalidParams, "Unknown tool: "+params.Name+". Ask tools/list for the tools this server offers.")
		}
		if params.Arguments == nil {
			params.Arguments = map[string]any{}
		}
		text, err := tools[at].Handler(ctx, params.Arguments)
		result := CallToolResult{Content: []*ContentBlock{{Type: "text", Text: text}}}
		if err != nil {
			result = CallToolResult{Content: []*ContentBlock{{Type: "text", Text: err.Error()}}, IsError: true}
		}
		return reply(msg.ID, result, nil)
	}
	return NewErrorResponse(msg.ID, CodeMethodNotFound, "Method not found: "+msg.Method+".")
}

// Changed returns notifications/tools/list_changed when the tools Tools returns differ from the list the client was last answered with,
// and nil when they do not or the client never listed them. It counts the change as told, so the same change is told once.
func (s *Server) Changed(ctx context.Context) *Message {
	tools, err := s.tools(ctx)
	if err != nil {
		return nil
	}
	now := digest(tools)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listed == "" || s.listed == now {
		return nil
	}
	s.listed = now
	note, _ := NewNotification(MethodToolsListChanged, nil)
	return note
}

// Cancelled returns the ID of the request a notifications/cancelled names, as IDKey gives it, and false for any other message.
func Cancelled(msg *Message) (string, bool) {
	if !msg.IsNotification() || msg.Method != MethodCancelled {
		return "", false
	}
	var params struct {
		ID json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(msg.Params, &params) != nil || len(params.ID) == 0 {
		return "", false
	}
	return IDKey(params.ID), true
}

// Exchange carries the session over a stream of frames, as the stdio transport of MCP and a relay of it do. read returns the next frame
// (one JSON-RPC message, or a batch) until it returns an error, and write sends one message. Each request runs in its own goroutine
// under ctx, a notifications/cancelled cancels the request it names, and a change of the tool list after the client listed it is told
// with notifications/tools/list_changed. A frame that is not JSON is answered with a parse error, and one that is JSON but no message or
// batch of messages, such as an empty batch or a batch with a null element, with an invalid request. Exchange returns nil when read
// reports io.EOF, once every request it started has ended.
func (s *Server) Exchange(ctx context.Context, read func() ([]byte, error), write func(*Message) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var writing sync.Mutex
	send := func(msg *Message) {
		writing.Lock()
		defer writing.Unlock()
		// A write that fails ends the session: nothing more reaches the client.
		if err := write(msg); err != nil {
			cancel()
		}
	}
	var calls sync.WaitGroup
	defer calls.Wait()
	if s.Follow != nil {
		following, unfollow := context.WithCancel(ctx)
		defer unfollow()
		nudged := make(chan struct{}, 1)
		stop := s.Follow(func() {
			select {
			case nudged <- struct{}{}:
			default:
			}
		})
		defer stop()
		calls.Go(func() {
			for {
				select {
				case <-following.Done():
					return
				case <-nudged:
					if note := s.Changed(following); note != nil {
						send(note)
					}
				}
			}
		})
	}
	var mu sync.Mutex
	inflight := map[string]context.CancelFunc{}
	for {
		frame, err := read()
		if len(bytes.TrimSpace(frame)) > 0 {
			msgs, derr := DecodeMessages(frame)
			if derr != nil || len(msgs) == 0 {
				code, message := malformed(frame, derr)
				send(NewErrorResponse(json.RawMessage("null"), code, message))
			}
			for _, msg := range msgs {
				if id, ok := Cancelled(msg); ok {
					mu.Lock()
					if stop := inflight[id]; stop != nil {
						stop()
					}
					mu.Unlock()
					continue
				}
				if !msg.IsRequest() {
					continue
				}
				key := IDKey(msg.ID)
				call, stop := context.WithCancel(ctx)
				mu.Lock()
				_, taken := inflight[key]
				if !taken {
					inflight[key] = stop
				}
				mu.Unlock()
				if taken {
					stop()
					send(NewErrorResponse(msg.ID, CodeInvalidRequest, "A request with this id is already under way in the session."))
					continue
				}
				calls.Go(func() {
					defer func() {
						mu.Lock()
						delete(inflight, key)
						mu.Unlock()
						stop()
					}()
					// A cancelled request is not answered.
					if answer := s.Answer(call, msg); answer != nil && call.Err() == nil {
						send(answer)
					}
				})
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}
