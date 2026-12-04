package export

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A session of a JSONL backup as its line holds it, the fields of record read back. A null leaves its field empty
type kept struct {
	ID             string        `json:"id"`
	Profile        string        `json:"profile_name"`
	Source         string        `json:"source"`
	Surface        string        `json:"surface"`
	Relation       string        `json:"relation"`
	ConversationID string        `json:"conversation_id"`
	Account        string        `json:"account"`
	Effort         string        `json:"effort"`
	Speed          string        `json:"speed"`
	RouteFrom      string        `json:"route_from"`
	SubagentID     string        `json:"subagent_id"`
	TranscriptPath string        `json:"transcript_path"`
	UserID         string        `json:"user_id"`
	SessionKey     string        `json:"session_key"`
	ChatID         string        `json:"chat_id"`
	ChatType       string        `json:"chat_type"`
	ThreadID       string        `json:"thread_id"`
	DisplayName    string        `json:"display_name"`
	Origin         string        `json:"origin_json"`
	Model          string        `json:"model"`
	ModelConfig    string        `json:"model_config"`
	SystemPrompt   string        `json:"system_prompt"`
	Parent         string        `json:"parent_session_id"`
	Started        *float64      `json:"started_at"`
	Ended          *float64      `json:"ended_at"`
	EndReason      string        `json:"end_reason"`
	MessageCount   int64         `json:"message_count"`
	ToolCalls      int64         `json:"tool_call_count"`
	Input          int64         `json:"input_tokens"`
	Output         int64         `json:"output_tokens"`
	CacheRead      int64         `json:"cache_read_tokens"`
	CacheWrite     int64         `json:"cache_write_tokens"`
	Reasoning      int64         `json:"reasoning_tokens"`
	APICalls       int64         `json:"api_call_count"`
	Directory      string        `json:"cwd"`
	GitBranch      string        `json:"git_branch"`
	GitRoot        string        `json:"git_repo_root"`
	Provider       string        `json:"billing_provider"`
	BaseURL        string        `json:"billing_base_url"`
	Estimated      float64       `json:"estimated_cost_usd"`
	Actual         float64       `json:"actual_cost_usd"`
	CostStatus     string        `json:"cost_status"`
	CostSource     string        `json:"cost_source"`
	Pricing        string        `json:"pricing_version"`
	Title          string        `json:"title"`
	TitleSource    string        `json:"title_source"`
	Active         *float64      `json:"last_activity_at"`
	Activity       string        `json:"last_activity_description"`
	Rewinds        int64         `json:"rewind_count"`
	Archived       bool          `json:"archived"`
	AutoArchived   bool          `json:"auto_archived"`
	Pinned         bool          `json:"pinned"`
	Hidden         bool          `json:"hidden"`
	Yolo           bool          `json:"yolo"`
	Read           *float64      `json:"last_read_at"`
	Tools          []string      `json:"tool_names"`
	Messages       []keptMessage `json:"messages"`
}

// A message of a session of a JSONL backup, the fields of message read back
type keptMessage struct {
	Role       string `json:"role"`
	Content    string `json:"content"`
	ToolCallID string `json:"tool_call_id"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
	ToolName     string            `json:"tool_name"`
	Timestamp    *float64          `json:"timestamp"`
	Tokens       int64             `json:"token_count"`
	FinishReason string            `json:"finish_reason"`
	Reasoning    string            `json:"reasoning"`
	PlatformID   string            `json:"platform_message_id"`
	Active       bool              `json:"active"`
	Compacted    bool              `json:"compacted"`
	Sent         string            `json:"api_content"`
	Display      string            `json:"display_kind"`
	UID          string            `json:"message_uid"`
	Absorbed     []string          `json:"absorbed_message_uids"`
	Failed       bool              `json:"failed"`
	ModelOnly    bool              `json:"model_only"`
	Summary      bool              `json:"_compressed_summary"`
	Carriers     map[string][]byte `json:"carriers"`
	Media        []struct {
		MimeType string `json:"mime_type"`
		Data     []byte `json:"data"`
	} `json:"media"`
	Attachments []struct {
		Reference string `json:"reference"`
		Tokens    int64  `json:"tokens"`
		Failure   string `json:"failure"`
	} `json:"attachments"`
	Shown string `json:"shown"`
	Spent *struct {
		Input      int64   `json:"input_tokens"`
		Output     int64   `json:"output_tokens"`
		CacheRead  int64   `json:"cache_read_tokens"`
		CacheWrite int64   `json:"cache_write_tokens"`
		Reasoning  int64   `json:"reasoning_tokens"`
		APICalls   int64   `json:"api_call_count"`
		Estimated  float64 `json:"estimated_cost_usd"`
		Actual     float64 `json:"actual_cost_usd"`
		CostStatus string  `json:"cost_status"`
		CostSource string  `json:"cost_source"`
		Pricing    string  `json:"pricing_version"`
		Tier       string  `json:"tier"`
	} `json:"spent"`
	Injections []struct {
		From    string   `json:"from"`
		Threats []string `json:"threats"`
		Did     string   `json:"did"`
	} `json:"injections"`
}

// Roles of messages by the name exports give them
var roleOf = map[string]sessionsv1.Role{"user": sessionsv1.Role_ROLE_USER, "assistant": sessionsv1.Role_ROLE_ASSISTANT, "tool": sessionsv1.Role_ROLE_TOOL,
	"system": sessionsv1.Role_ROLE_SYSTEM}

// Sessions of a JSONL backup JSONL writes, each whole with its messages and system prompt, the sessions each continues before it. An error
// names the first line that is no session of a backup
func Restore(data []byte) ([]*sessionsv1.Transcript, error) {
	var out []*sessionsv1.Transcript
	scanner := bufio.NewScanner(bytes.NewReader(bytes.TrimPrefix(data, []byte("\ufeff"))))
	scanner.Buffer(make([]byte, 1<<20), math.MaxInt32)
	for line := 1; scanner.Scan(); line++ {
		text := bytes.TrimSpace(scanner.Bytes())
		if len(text) == 0 {
			continue
		}
		var k kept
		if err := json.Unmarshal(text, &k); err != nil || k.ID == "" {
			return nil, fmt.Errorf("Line %d is not a session from an icebath backup.", line)
		}
		out = append(out, k.transcript())
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return sessions.ParentsFirst(out), nil
}

// Time of a count of seconds, nil for none
func fromSeconds(seconds *float64) *timestamppb.Timestamp {
	if seconds == nil {
		return nil
	}
	return timestamppb.New(time.Unix(0, int64(*seconds*1e9)))
}

func (k kept) transcript() *sessionsv1.Transcript {
	session := &sessionsv1.Session{Id: k.ID, Profile: k.Profile, Source: k.Source, Surface: k.Surface, Relation: k.Relation,
		ConversationId: k.ConversationID, Account: k.Account, Effort: k.Effort, Speed: k.Speed, RouteFrom: k.RouteFrom, SubagentId: k.SubagentID,
		TranscriptPath: k.TranscriptPath, Model: k.Model, ModelConfig: k.ModelConfig, ParentId: k.Parent, Created: fromSeconds(k.Started), Ended: fromSeconds(k.Ended), EndReason: k.EndReason,
		Messages: k.MessageCount, ToolCalls: k.ToolCalls, Directory: k.Directory, GitBranch: k.GitBranch, GitRoot: k.GitRoot, Provider: k.Provider,
		BaseUrl: k.BaseURL, Title: k.Title, TitleSource: k.TitleSource, Updated: fromSeconds(k.Active), Activity: k.Activity, Rewinds: k.Rewinds,
		Archived: k.Archived, AutoArchived: k.AutoArchived, Pinned: k.Pinned, Hidden: k.Hidden, Yolo: k.Yolo, Read: fromSeconds(k.Read),
		Peer: &sessionsv1.Peer{UserId: k.UserID, SessionKey: k.SessionKey, ChatId: k.ChatID, ChatType: k.ChatType, ThreadId: k.ThreadID,
			DisplayName: k.DisplayName, Origin: k.Origin},
		Usage: &sessionsv1.Usage{Input: k.Input, Output: k.Output, CacheRead: k.CacheRead, CacheWrite: k.CacheWrite, Reasoning: k.Reasoning,
			ApiCalls: k.APICalls, EstimatedCost: k.Estimated, ActualCost: k.Actual, CostStatus: k.CostStatus, CostSource: k.CostSource,
			PricingVersion: k.Pricing}}
	t := &sessionsv1.Transcript{Session: session, SystemPrompt: k.SystemPrompt, Tools: k.Tools}
	for _, m := range k.Messages {
		message := &sessionsv1.Message{Role: roleOf[m.Role], Text: m.Content, ToolCallId: m.ToolCallID, ToolName: m.ToolName, Time: fromSeconds(m.Timestamp),
			Tokens: m.Tokens, FinishReason: m.FinishReason, Reasoning: m.Reasoning, PlatformId: m.PlatformID, Compacted: m.Compacted,
			Removed: !m.Active && !m.Compacted, Sent: m.Sent, Display: m.Display, Uid: m.UID, Absorbed: m.Absorbed, Failed: m.Failed,
			ModelOnly: m.ModelOnly, Summary: m.Summary, Carriers: m.Carriers, Shown: m.Shown}
		if spent := m.Spent; spent != nil {
			message.Spent = &sessionsv1.Usage{Input: spent.Input, Output: spent.Output, CacheRead: spent.CacheRead, CacheWrite: spent.CacheWrite,
				Reasoning: spent.Reasoning, ApiCalls: spent.APICalls, EstimatedCost: spent.Estimated, ActualCost: spent.Actual,
				CostStatus: spent.CostStatus, CostSource: spent.CostSource, PricingVersion: spent.Pricing, Tier: spent.Tier}
		}
		for _, injection := range m.Injections {
			message.Injections = append(message.Injections, &sessionsv1.Injection{From: injection.From, Threats: injection.Threats,
				Did: injection.Did})
		}
		for _, call := range m.ToolCalls {
			message.ToolCalls = append(message.ToolCalls, &sessionsv1.ToolCall{Id: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments})
		}
		for _, item := range m.Media {
			message.Media = append(message.Media, &sessionsv1.Media{MimeType: item.MimeType, Data: item.Data})
		}
		for _, item := range m.Attachments {
			message.Attachments = append(message.Attachments, &sessionsv1.Attachment{Reference: item.Reference, Tokens: item.Tokens,
				Failure: item.Failure})
		}
		t.Messages = append(t.Messages, message)
	}
	return t
}
