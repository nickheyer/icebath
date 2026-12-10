// Package appserver defines the JSON-RPC protocol types and methods for `codex app-server` (rust-v0.125.0+).
package appserver

import (
	"encoding/json"
	"strings"
)

// Client-to-server RPC method names.
const (
	MethodInitialize        = "initialize"
	MethodThreadStart       = "thread/start"
	MethodThreadResume      = "thread/resume"
	MethodThreadArchive     = "thread/archive"
	MethodThreadDelete      = "thread/delete"
	MethodThreadName        = "thread/name/set"
	MethodThreadCompact     = "thread/compact/start"
	MethodTurnStart         = "turn/start"
	MethodTurnSteer         = "turn/steer"
	MethodTurnInterrupt     = "turn/interrupt"
	MethodModelList         = "model/list"
	MethodAccountRead       = "account/read"
	MethodAccountLogin      = "account/login/start"
	MethodAccountLoginStop  = "account/login/cancel"
	MethodAccountLogout     = "account/logout"
	MethodAccountRateLimits = "account/rateLimits/read"
	MethodPluginList        = "plugin/list"
	MethodMCPServerStatus   = "mcpServerStatus/list"
)

// Notification sent after initialize completes.
const NoticeInitialized = "initialized"

// Server-to-client RPC request methods.
const (
	AskCommand     = "item/commandExecution/requestApproval"
	AskFileChange  = "item/fileChange/requestApproval"
	AskPermissions = "item/permissions/requestApproval"
	AskUserInput   = "item/tool/requestUserInput"
	AskToolCall    = "item/tool/call"
	AskElicitation = "mcpServer/elicitation/request"
	AskTokens      = "account/chatgptAuthTokens/refresh"
	AskAttestation = "attestation/generate"
	// Legacy v1 approval requests handled for backward compatibility.
	AskV1Command = "execCommandApproval"
	AskV1Patch   = "applyPatchApproval"
)

// Server-to-client notification methods.
const (
	NoticeError           = "error"
	NoticeWarning         = "warning"
	NoticeConfigWarning   = "configWarning"
	NoticeDeprecation     = "deprecationNotice"
	NoticeThreadStarted   = "thread/started"
	NoticeTurnStarted     = "turn/started"
	NoticeTurnCompleted   = "turn/completed"
	NoticeTurnDiff        = "turn/diff/updated"
	NoticeTurnPlan        = "turn/plan/updated"
	NoticeItemStarted     = "item/started"
	NoticeItemCompleted   = "item/completed"
	NoticeAgentDelta      = "item/agentMessage/delta"
	NoticePlanDelta       = "item/plan/delta"
	NoticeReasoningDelta  = "item/reasoning/textDelta"
	NoticeSummaryDelta    = "item/reasoning/summaryTextDelta"
	NoticeSummaryPart     = "item/reasoning/summaryPartAdded"
	NoticeCommandOutput   = "item/commandExecution/outputDelta"
	NoticeFileChangeDelta = "item/fileChange/outputDelta"
	NoticePatchUpdated    = "item/fileChange/patchUpdated"
	NoticeMCPProgress     = "item/mcpToolCall/progress"
	NoticeTokenUsage      = "thread/tokenUsage/updated"
	NoticeCompacted       = "thread/compacted"
	NoticeRateLimits      = "account/rateLimits/updated"
	NoticeRerouted        = "model/rerouted"
	NoticeLoginCompleted  = "account/login/completed"
	NoticeRequestResolved = "serverRequest/resolved"
)

// Legacy reasoning delta notification names emitted by pre-v2 Codex releases.
var OlderReasoningDeltas = []string{"item/reasoning/delta", "item/reasoning/summaryDelta"}

// JSON-RPC standard error codes.
const (
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
)

type ClientInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

// Capabilities advertises experimental protocol support for dynamic tools and token refresh.
type Capabilities struct {
	ExperimentalAPI bool     `json:"experimentalApi"`
	OptOut          []string `json:"optOutNotificationMethods,omitempty"`
}

type InitializeParams struct {
	ClientInfo   ClientInfo    `json:"clientInfo"`
	Capabilities *Capabilities `json:"capabilities,omitempty"`
}

// InitializeResponse contains the app server user agent and Codex home directory (added after rust-v0.125.0).
type InitializeResponse struct {
	UserAgent string `json:"userAgent"`
	CodexHome string `json:"codexHome,omitempty"`
}

// DynamicTool defines an icebath tool exposed to a Codex thread.
type DynamicTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// ThreadParams configures thread/start and thread/resume requests.
type ThreadParams struct {
	ThreadID              string         `json:"threadId,omitempty"`
	Model                 string         `json:"model,omitempty"`
	ModelProvider         string         `json:"modelProvider,omitempty"`
	Cwd                   string         `json:"cwd,omitempty"`
	ApprovalPolicy        string         `json:"approvalPolicy,omitempty"`
	Sandbox               string         `json:"sandbox,omitempty"`
	Config                map[string]any `json:"config,omitempty"`
	DeveloperInstructions string         `json:"developerInstructions,omitempty"`
	// Sent only on thread/start; threads retain their initial toolset.
	DynamicTools []DynamicTool `json:"dynamicTools,omitempty"`
}

// ThreadResponse represents the thread/start and thread/resume response payload.
type ThreadResponse struct {
	Thread        Thread `json:"thread"`
	Model         string `json:"model"`
	ModelProvider string `json:"modelProvider"`
	// Legacy ID fields populated by older releases.
	SessionID string `json:"sessionId"`
	ThreadID  string `json:"threadId"`
}

type Thread struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
}

// ID returns the first non-empty thread identifier across current and legacy response fields.
func (r ThreadResponse) ID() string {
	for _, id := range []string{r.Thread.ID, r.Thread.SessionID, r.SessionID, r.ThreadID} {
		if id = strings.TrimSpace(id); id != "" {
			return id
		}
	}
	return ""
}

// Input represents one text or image item sent to a turn.
type Input struct {
	Type string `json:"type"`
	// Text input fields.
	Text         string `json:"text,omitempty"`
	TextElements []any  `json:"text_elements,omitempty"`
	// Image URL or data URI.
	URL string `json:"url,omitempty"`
}

// Input item types.
const (
	InputText  = "text"
	InputImage = "image"
)

// TextInput builds a text Input with an empty text_elements list required by the v2 protocol.
func TextInput(text string) Input {
	return Input{Type: InputText, Text: text, TextElements: []any{}}
}

type TurnStartParams struct {
	ThreadID string  `json:"threadId"`
	Input    []Input `json:"input"`
	Model    string  `json:"model,omitempty"`
	Effort   string  `json:"effort,omitempty"`
	Summary  string  `json:"summary,omitempty"`
	// Service tier for this and subsequent turns; null resets to standard, nil preserves the thread setting.
	ServiceTier *json.RawMessage `json:"serviceTier,omitempty"`
}

type TurnResponse struct {
	Turn Turn `json:"turn"`
}

type Turn struct {
	ID     string     `json:"id"`
	Status string     `json:"status"`
	Error  *TurnError `json:"error"`
}

// Turn completion statuses.
const (
	TurnCompleted   = "completed"
	TurnInterrupted = "interrupted"
	TurnFailed      = "failed"
)

// TurnError describes a failed turn along with structured codexErrorInfo metadata.
type TurnError struct {
	Message string          `json:"message"`
	Info    json.RawMessage `json:"codexErrorInfo"`
	Details string          `json:"additionalDetails"`
}

// Kind extracts the error classification string and optional HTTP status code from Info.
func (e *TurnError) Kind() (string, int) {
	if e == nil || len(e.Info) == 0 || string(e.Info) == "null" {
		return "", 0
	}
	var word string
	if json.Unmarshal(e.Info, &word) == nil {
		return word, 0
	}
	var tagged map[string]json.RawMessage
	if json.Unmarshal(e.Info, &tagged) != nil {
		return "", 0
	}
	for kind, body := range tagged {
		var carried struct {
			Status int `json:"httpStatusCode"`
		}
		json.Unmarshal(body, &carried)
		return kind, carried.Status
	}
	return "", 0
}

type TurnSteerParams struct {
	ThreadID string  `json:"threadId"`
	Input    []Input `json:"input"`
	Expected string  `json:"expectedTurnId"`
}

type TurnSteerResponse struct {
	TurnID string `json:"turnId"`
}

type TurnInterruptParams struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

type ThreadNamed struct {
	ThreadID string `json:"threadId"`
}

type ThreadNameParams struct {
	ThreadID string `json:"threadId"`
	Name     string `json:"name"`
}

// Scope identifies the thread, turn, and item associated with a notification.
type Scope struct {
	ThreadID string          `json:"threadId"`
	TurnID   string          `json:"turnId"`
	Turn     *Turn           `json:"turn"`
	Item     json.RawMessage `json:"item"`
}

// Turned returns the turn ID from TurnID or the nested Turn object.
func (s Scope) Turned() string {
	if s.TurnID != "" {
		return s.TurnID
	}
	if s.Turn != nil {
		return s.Turn.ID
	}
	return ""
}

// Item represents an event item from item/started or item/completed notifications.
type Item struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	// agentMessage, plan
	Text  string `json:"text"`
	Phase string `json:"phase"`
	// reasoning
	Summary []string `json:"summary"`
	Content []string `json:"content"`
	// commandExecution
	Command          string `json:"command"`
	Cwd              string `json:"cwd"`
	Status           string `json:"status"`
	AggregatedOutput string `json:"aggregatedOutput"`
	ExitCode         *int   `json:"exitCode"`
	DurationMS       *int64 `json:"durationMs"`
	// fileChange
	Changes []Change `json:"changes"`
	// mcpToolCall, dynamicToolCall
	Server       string          `json:"server"`
	Tool         string          `json:"tool"`
	Arguments    json.RawMessage `json:"arguments"`
	Result       json.RawMessage `json:"result"`
	Error        json.RawMessage `json:"error"`
	ContentItems json.RawMessage `json:"contentItems"`
	Success      *bool           `json:"success"`
	// webSearch query and action payload (such as an opened URL).
	Query  string          `json:"query"`
	Action json.RawMessage `json:"action"`
	// imageView, imageGeneration
	Path          string `json:"path"`
	SavedPath     string `json:"savedPath"`
	RevisedPrompt string `json:"revisedPrompt"`
	// collabAgentToolCall
	Prompt         string                     `json:"prompt"`
	Model          string                     `json:"model"`
	ReceiverThread []string                   `json:"receiverThreadIds"`
	AgentsStates   map[string]json.RawMessage `json:"agentsStates"`
	// enteredReviewMode, exitedReviewMode
	Review string `json:"review"`
	// Full raw item JSON for unhandled item types.
	Raw json.RawMessage `json:"-"`
}

// Item type constants.
const (
	ItemUserMessage   = "userMessage"
	ItemAgentMessage  = "agentMessage"
	ItemPlan          = "plan"
	ItemReasoning     = "reasoning"
	ItemCommand       = "commandExecution"
	ItemFileChange    = "fileChange"
	ItemMCPToolCall   = "mcpToolCall"
	ItemDynamicTool   = "dynamicToolCall"
	ItemCollabAgent   = "collabAgentToolCall"
	ItemWebSearch     = "webSearch"
	ItemImageView     = "imageView"
	ItemImageMade     = "imageGeneration"
	ItemEnteredReview = "enteredReviewMode"
	ItemExitedReview  = "exitedReviewMode"
	ItemCompaction    = "contextCompaction"
)

// Unsuccessful lists terminal item statuses indicating failure or refusal.
var Unsuccessful = []string{"failed", "declined"}

// ReadItem decodes an item notification payload and retains the raw JSON.
func ReadItem(raw json.RawMessage) (Item, bool) {
	var item Item
	if len(raw) == 0 || json.Unmarshal(raw, &item) != nil || item.Type == "" {
		return Item{}, false
	}
	item.Raw = raw
	return item, true
}

// Change describes one file modification (full file content for add/delete, unified diff for update).
type Change struct {
	Path string     `json:"path"`
	Kind ChangeKind `json:"kind"`
	Diff string     `json:"diff"`
}

type ChangeKind struct {
	Type     string `json:"type"`
	MovePath string `json:"move_path"`
}

// File change operation types.
const (
	ChangeAdd    = "add"
	ChangeDelete = "delete"
	ChangeUpdate = "update"
)

// Delta represents incremental text from streaming notifications.
type Delta struct {
	ItemID string `json:"itemId"`
	Delta  string `json:"delta"`
	// Legacy delta text field populated by older releases.
	Text string `json:"text"`
}

// Said returns the delta text from Delta or the legacy Text field.
func (d Delta) Said() string {
	if d.Delta != "" {
		return d.Delta
	}
	return d.Text
}

// Plan represents the model's latest turn plan.
type Plan struct {
	Explanation string     `json:"explanation"`
	Plan        []PlanStep `json:"plan"`
}

type PlanStep struct {
	Step   string `json:"step"`
	Status string `json:"status"`
}

// TokenUsage reports cumulative and per-request token counts plus the model context window.
type TokenUsage struct {
	TokenUsage struct {
		Total  Tokens `json:"total"`
		Last   Tokens `json:"last"`
		Window int64  `json:"modelContextWindow"`
	} `json:"tokenUsage"`
}

type Tokens struct {
	Total      int64 `json:"totalTokens"`
	Input      int64 `json:"inputTokens"`
	Cached     int64 `json:"cachedInputTokens"`
	CacheWrite int64 `json:"cacheWriteInputTokens"`
	Output     int64 `json:"outputTokens"`
	Reasoning  int64 `json:"reasoningOutputTokens"`
}

// ErrorNotice reports a turn error and whether Codex will retry automatically.
type ErrorNotice struct {
	Error     TurnError `json:"error"`
	WillRetry bool      `json:"willRetry"`
	ThreadID  string    `json:"threadId"`
	TurnID    string    `json:"turnId"`
}

// Warning represents a configuration or deprecation warning from the app server.
type Warning struct {
	Message string `json:"message"`
	Summary string `json:"summary"`
	Details string `json:"details"`
}

// Rerouted reports a server-side model substitution during a turn.
type Rerouted struct {
	FromModel string `json:"fromModel"`
	ToModel   string `json:"toModel"`
	Reason    string `json:"reason"`
}

// RateLimits reports account rate limit windows.
type RateLimits struct {
	RateLimits RateLimitSnapshot `json:"rateLimits"`
}

type RateLimitSnapshot struct {
	LimitName string           `json:"limitName"`
	Primary   *RateLimitWindow `json:"primary"`
	Secondary *RateLimitWindow `json:"secondary"`
	PlanType  string           `json:"planType"`
	Reached   string           `json:"rateLimitReachedType"`
}

type RateLimitWindow struct {
	UsedPercent int    `json:"usedPercent"`
	Minutes     *int64 `json:"windowDurationMins"`
	ResetsAt    *int64 `json:"resetsAt"`
}

// CommandAsk requests approval to run a shell command.
type CommandAsk struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	ItemID   string `json:"itemId"`
	Reason   string `json:"reason"`
	Command  string `json:"command"`
	Cwd      string `json:"cwd"`
	// Approval kind ("humanCommand" and "writeStdin" added after rust-v0.125.0).
	Kind    string          `json:"kind"`
	Network *NetworkContext `json:"networkApprovalContext"`
}

type NetworkContext struct {
	Host     string `json:"host"`
	Protocol string `json:"protocol"`
}

// FileChangeAsk requests approval to modify files.
type FileChangeAsk struct {
	ThreadID  string `json:"threadId"`
	TurnID    string `json:"turnId"`
	ItemID    string `json:"itemId"`
	Reason    string `json:"reason"`
	GrantRoot string `json:"grantRoot"`
}

// Approval decision values; Cancel aborts pending requests when a turn stops.
const (
	Accept  = "accept"
	Decline = "decline"
	Cancel  = "cancel"
)

type Decision struct {
	Decision string `json:"decision"`
}

// PermissionsAsk requests expanded network or filesystem permissions beyond the sandbox.
type PermissionsAsk struct {
	ThreadID    string          `json:"threadId"`
	TurnID      string          `json:"turnId"`
	ItemID      string          `json:"itemId"`
	Cwd         string          `json:"cwd"`
	Reason      string          `json:"reason"`
	Permissions json.RawMessage `json:"permissions"`
}

// Permissions describes requested network and filesystem access.
type Permissions struct {
	Network *struct {
		Enabled *bool `json:"enabled"`
	} `json:"network"`
	FileSystem *struct {
		Read  []string `json:"read"`
		Write []string `json:"write"`
	} `json:"fileSystem"`
}

type PermissionsAnswer struct {
	Permissions json.RawMessage `json:"permissions"`
	Scope       string          `json:"scope"`
}

// UserInputAsk requests interactive answers to user prompts.
type UserInputAsk struct {
	ThreadID  string          `json:"threadId"`
	TurnID    string          `json:"turnId"`
	ItemID    string          `json:"itemId"`
	Questions []InputQuestion `json:"questions"`
}

type InputQuestion struct {
	ID       string        `json:"id"`
	Header   string        `json:"header"`
	Question string        `json:"question"`
	IsOther  bool          `json:"isOther"`
	IsSecret bool          `json:"isSecret"`
	Options  []InputOption `json:"options"`
}

type InputOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

type UserInputAnswer struct {
	Answers map[string]AnswerList `json:"answers"`
}

type AnswerList struct {
	Answers []string `json:"answers"`
}

// ToolCallAsk invokes a dynamic icebath tool registered on the thread.
type ToolCallAsk struct {
	ThreadID  string          `json:"threadId"`
	TurnID    string          `json:"turnId"`
	CallID    string          `json:"callId"`
	Namespace string          `json:"namespace"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
}

type ToolCallAnswer struct {
	ContentItems []ContentItem `json:"contentItems"`
	Success      bool          `json:"success"`
}

// ContentItem represents one text or image item returned by a dynamic tool call.
type ContentItem struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"imageUrl,omitempty"`
}

// Content item types for dynamic tool responses.
const (
	ContentText  = "inputText"
	ContentImage = "inputImage"
)

// ElicitationAsk represents an MCP server elicitation request (form, URL, or user verification).
type ElicitationAsk struct {
	ThreadID   string          `json:"threadId"`
	TurnID     string          `json:"turnId"`
	ServerName string          `json:"serverName"`
	Mode       string          `json:"mode"`
	Message    string          `json:"message"`
	Schema     json.RawMessage `json:"requestedSchema"`
	URL        string          `json:"url"`
	Title      string          `json:"title"`
	Text       string          `json:"description"`
}

// Elicitation mode values.
const (
	ElicitForm        = "form"
	ElicitURL         = "url"
	ElicitOpenAIForm  = "openai/form"
	ElicitOpenAIForm2 = "openaiForm"
	ElicitVerify      = "openai/userVerification"
)

// Elicitation response actions.
const (
	ElicitAccept  = "accept"
	ElicitDecline = "decline"
	ElicitCancel  = "cancel"
)

type ElicitationAnswer struct {
	Action  string         `json:"action"`
	Content map[string]any `json:"content"`
	Meta    map[string]any `json:"_meta"`
}

// TokensAsk requests a refreshed ChatGPT access token from icebath.
type TokensAsk struct {
	Reason   string `json:"reason"`
	Previous string `json:"previousAccountId"`
}

type TokensAnswer struct {
	AccessToken string  `json:"accessToken"`
	AccountID   string  `json:"chatgptAccountId"`
	PlanType    *string `json:"chatgptPlanType"`
}

// Legacy v1 approval request types.
type V1CommandAsk struct {
	CallID  string   `json:"callId"`
	Command []string `json:"command"`
	Cwd     string   `json:"cwd"`
	Reason  string   `json:"reason"`
}

type V1PatchAsk struct {
	CallID      string                     `json:"callId"`
	FileChanges map[string]json.RawMessage `json:"fileChanges"`
	Reason      string                     `json:"reason"`
	GrantRoot   string                     `json:"grantRoot"`
}

// Account login types and account classification strings.
const (
	LoginChatGPT     = "chatgpt"
	LoginDeviceCode  = "chatgptDeviceCode"
	LoginTokens      = "chatgptAuthTokens"
	AccountChatGPT   = "chatgpt"
	AccountAPIKey    = "apiKey"
	AccountBedrock   = "amazonBedrock"
	AccountGoogleGCP = "gcp"
)

// LoginParams configures account/login/start requests.
type LoginParams struct {
	Type        string  `json:"type"`
	APIKey      string  `json:"apiKey,omitempty"`
	AccessToken string  `json:"accessToken,omitempty"`
	AccountID   string  `json:"chatgptAccountId,omitempty"`
	PlanType    *string `json:"chatgptPlanType,omitempty"`
}

// LoginResponse contains the browser URL or device code returned by account/login/start.
type LoginResponse struct {
	Type            string `json:"type"`
	LoginID         string `json:"loginId"`
	AuthURL         string `json:"authUrl"`
	VerificationURL string `json:"verificationUrl"`
	UserCode        string `json:"userCode"`
}

// LoginStopParams identifies a pending login flow to cancel.
type LoginStopParams struct {
	LoginID string `json:"loginId"`
}

// AccountResponse reports the current signed-in Codex account.
type AccountResponse struct {
	Account *struct {
		Type     string `json:"type"`
		Email    string `json:"email"`
		PlanType string `json:"planType"`
	} `json:"account"`
	RequiresOpenAIAuth bool `json:"requiresOpenaiAuth"`
}

// LoginCompleted reports the completion status of an interactive login flow.
type LoginCompleted struct {
	LoginID string `json:"loginId"`
	Success bool   `json:"success"`
	Error   string `json:"error"`
}

// Model describes a model returned by model/list.
type Model struct {
	ID          string `json:"id"`
	Model       string `json:"model"`
	DisplayName string `json:"displayName"`
	Hidden      bool   `json:"hidden"`
	IsDefault   bool   `json:"isDefault"`
	Efforts     []struct {
		Effort string `json:"reasoningEffort"`
	} `json:"supportedReasoningEfforts"`
}

type ModelList struct {
	Data       []Model `json:"data"`
	NextCursor *string `json:"nextCursor"`
}

type ModelListParams struct {
	Cursor        string `json:"cursor,omitempty"`
	ModelProvider string `json:"modelProvider,omitempty"`
	IncludeHidden bool   `json:"includeHidden,omitempty"`
}

// PluginList represents Codex plugins grouped by marketplace (availability added after rust-v0.125.0).
type PluginList struct {
	Marketplaces []struct {
		Name    string `json:"name"`
		Plugins []struct {
			Name         string `json:"name"`
			Installed    bool   `json:"installed"`
			Enabled      *bool  `json:"enabled"`
			Availability string `json:"availability"`
		} `json:"plugins"`
	} `json:"marketplaces"`
}

// MCPServerList represents Codex MCP servers and status (runtimeStatus and toolsError added after rust-v0.125.0).
type MCPServerList struct {
	Data []struct {
		Name    string                     `json:"name"`
		Tools   map[string]json.RawMessage `json:"tools"`
		Auth    string                     `json:"authStatus"`
		Runtime string                     `json:"runtimeStatus"`
		Failure string                     `json:"toolsError"`
	} `json:"data"`
	NextCursor *string `json:"nextCursor"`
}

type ListParams struct {
	Cursor string `json:"cursor,omitempty"`
}
