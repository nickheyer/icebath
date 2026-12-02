package extensionsdk

import (
	"context"
	"errors"
	"strconv"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// A question to the person of a session, one of a set AskUser asks at once
type Question struct {
	// Key of its answer, stable within the set; its place in the set, from 1, when empty
	ID string
	// Short heading of the question, and the question itself
	Header, Text string
	// Choices to pick from as shown, the recommended one first; none for an open question, which takes typed text
	Choices []string
	// Any number of the choices may be picked
	Many bool
	// The answer is a secret, such as a password: masked as it is typed, never shown again, and never logged or kept by icebath
	Secret bool
}

// How the person answered a set of questions
type Answers struct {
	// The picked choices or the typed text by question id, none for a question skipped; no entry for a question never answered
	Values map[string][]string
	// Submitted, Cancelled or TimedOut, the answers locked before kept either way
	Outcome string
}

// How a set of questions ended
const (
	// The person answered or skipped every question
	Submitted = "submitted"
	// The person dismissed the questions
	Cancelled = "cancelled"
	// No answer came in time
	TimedOut = "timed_out"
)

// What the agent answered to a side question, and the tokens it took
type SideAnswer struct {
	Text string
	// It was answered over the session's own request rather than a transcript of it
	Forked                               bool
	Input, Output, CacheRead, CacheWrite int64
}

func (h *host) SideQuestion(ctx context.Context, sessionID, question string, maxTokens int, timeout time.Duration) (SideAnswer, error) {
	request := &protocolv1.SideQuestion{Session: sessionID, Question: question, MaxTokens: count(maxTokens)}
	if timeout > 0 {
		request.Timeout = durationpb.New(timeout)
	}
	var out protocolv1.SideAnswer
	if err := h.request(ctx, request, &out); err != nil {
		return SideAnswer{}, err
	}
	return SideAnswer{Text: out.GetText(), Forked: out.GetForked(), Input: out.GetInput(), Output: out.GetOutput(),
		CacheRead: out.GetCacheRead(), CacheWrite: out.GetCacheWrite()}, nil
}

// What a tool of an MCP server gave
type MCPResult struct {
	// Text of its result, or why the call failed
	Text   string
	Failed bool
	// Structured content the tool gave, nil when it gave none
	Structured any
	// The result as icebath hands it the model, an object of JSON
	Raw string
}

// A tool of an MCP server the extension may call
type MCPTool struct {
	// Server and the tool's own name, which CallMCP names it by, and what a person calls it and what it does
	Server, Name, Title, About string
	// The server marks it read-only, so it changes nothing
	ReadOnly bool
}

func (h *host) CallMCP(ctx context.Context, sessionID, server, tool string, args map[string]any, timeout time.Duration) (MCPResult, error) {
	held, err := structOf(args)
	if err != nil {
		return MCPResult{}, err
	}
	request := &protocolv1.McpCall{Session: sessionID, Server: server, Tool: tool, Arguments: held}
	if timeout > 0 {
		request.Timeout = durationpb.New(timeout)
	}
	var out protocolv1.McpResult
	if err := h.request(ctx, request, &out); err != nil {
		return MCPResult{}, err
	}
	result := MCPResult{Text: out.GetText(), Failed: out.GetFailed(), Raw: out.GetRaw()}
	if out.Structured != nil {
		result.Structured = out.GetStructured().AsInterface()
	}
	return result, nil
}

func (h *host) MCPTools(ctx context.Context) ([]MCPTool, error) {
	var out protocolv1.McpTools
	if err := h.request(ctx, &protocolv1.McpList{}, &out); err != nil {
		return nil, err
	}
	tools := make([]MCPTool, 0, len(out.GetTools()))
	for _, tool := range out.GetTools() {
		tools = append(tools, MCPTool{Server: tool.GetServer(), Name: tool.GetName(), Title: tool.GetTitle(), About: tool.GetAbout(),
			ReadOnly: tool.GetReadOnly()})
	}
	return tools, nil
}

func (h *host) AskUser(ctx context.Context, sessionID string, questions []Question, timeout time.Duration) (Answers, error) {
	if len(questions) == 0 {
		return Answers{}, errors.New("ask at least one question")
	}
	request := &protocolv1.AskUser{Session: sessionID}
	if timeout > 0 {
		request.Timeout = durationpb.New(timeout)
	}
	for i, q := range questions {
		id := q.ID
		if id == "" {
			id = strconv.Itoa(i + 1)
		}
		request.Questions = append(request.Questions, &protocolv1.UserQuestion{Id: id, Header: q.Header, Text: q.Text, Choices: q.Choices,
			Many: q.Many, Secret: q.Secret})
	}
	var out protocolv1.UserAnswers
	if err := h.request(ctx, request, &out); err != nil {
		return Answers{}, err
	}
	answers := Answers{Values: map[string][]string{}, Outcome: out.GetOutcome()}
	for id, answer := range out.GetAnswers() {
		answers.Values[id] = answer.GetValues()
	}
	return answers, nil
}
