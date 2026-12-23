package extensionsdk

import (
	"context"
	"errors"
	"strconv"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Question defines a user prompt passed to Host.AskUser.
type Question struct {
	// ID keys the answer and defaults to the 1-based index when empty.
	ID           string
	Header, Text string
	// Choices lists selectable options (recommended first), or empty for free-form text input.
	Choices []string
	// Many allows selecting multiple choices.
	Many bool
	// Secret masks user input and prevents icebath from logging or persisting the answer.
	Secret bool
}

// Answers contains the responses to a batch of user questions.
type Answers struct {
	// Values maps question ID to selected choices or typed text (empty slice if skipped, absent if unanswered).
	Values  map[string][]string
	Outcome string
}

// Outcomes for Host.AskUser.
const (
	// Submitted means the user answered or skipped all questions.
	Submitted = "submitted"
	// Cancelled means the user dismissed the prompt.
	Cancelled = "cancelled"
	// TimedOut means the timeout elapsed before submission.
	TimedOut = "timed_out"
)

// SideAnswer contains the response and token usage for Host.SideQuestion.
type SideAnswer struct {
	Text string
	// Forked reports whether the answer used the session's live request context rather than a transcript.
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

// MCPResult contains the output of an MCP tool call.
type MCPResult struct {
	Text       string
	Failed     bool
	Structured any
	// Raw contains the JSON object passed to the model.
	Raw string
}

// MCPTool describes a tool exposed by an allowed MCP server.
type MCPTool struct {
	Server, Name, Title, About string
	ReadOnly                   bool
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
		return Answers{}, errors.New("at least one question is required")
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
