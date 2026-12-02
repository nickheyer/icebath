// The record of the app server protocol of the Codex program and the client of it: the messages icebath sends and reads, as `codex
// app-server` speaks them on its standard streams. Their shapes are those of codex-rs/app-server-protocol in the Codex repository at
// rust-v0.125.0, the oldest release the runtime takes, and at the newest; a field a later release added says so
package appserver

import (
	"encoding/json"
	"strings"
)

// Requests icebath makes of the program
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

// Notification icebath sends once the program answered initialize
const NoticeInitialized = "initialized"

// Requests the program makes of icebath
const (
	AskCommand     = "item/commandExecution/requestApproval"
	AskFileChange  = "item/fileChange/requestApproval"
	AskPermissions = "item/permissions/requestApproval"
	AskUserInput   = "item/tool/requestUserInput"
	AskToolCall    = "item/tool/call"
	AskElicitation = "mcpServer/elicitation/request"
	AskTokens      = "account/chatgptAuthTokens/refresh"
	AskAttestation = "attestation/generate"
	// The approvals of the program's first protocol, which a thread started over the second never asks, answered all the same
	AskV1Command = "execCommandApproval"
	AskV1Patch   = "applyPatchApproval"
)

// What the program tells icebath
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
	NoticeAccountUpdated  = "account/updated"
	NoticeRequestResolved = "serverRequest/resolved"
)

// Older names of the reasoning deltas, which releases before the second protocol settled sent
var OlderReasoningDeltas = []string{"item/reasoning/delta", "item/reasoning/summaryDelta"}

// Error codes of the protocol
const (
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternal       = -32603
)

type ClientInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

// What icebath can take: the experimental part of the protocol, which dynamic tools and a sign-in by tokens belong to
type Capabilities struct {
	ExperimentalAPI bool     `json:"experimentalApi"`
	OptOut          []string `json:"optOutNotificationMethods,omitempty"`
}

type InitializeParams struct {
	ClientInfo   ClientInfo    `json:"clientInfo"`
	Capabilities *Capabilities `json:"capabilities,omitempty"`
}

// The program's answer to initialize; codexHome and the platform fields came after rust-v0.125.0
type InitializeResponse struct {
	UserAgent string `json:"userAgent"`
	CodexHome string `json:"codexHome,omitempty"`
}

// A tool of icebath's the thread is offered, in the flat form every release takes
type DynamicTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Parameters of thread/start, and of thread/resume with the id of the thread
type ThreadParams struct {
	ThreadID              string         `json:"threadId,omitempty"`
	Model                 string         `json:"model,omitempty"`
	ModelProvider         string         `json:"modelProvider,omitempty"`
	Cwd                   string         `json:"cwd,omitempty"`
	ApprovalPolicy        string         `json:"approvalPolicy,omitempty"`
	Sandbox               string         `json:"sandbox,omitempty"`
	Config                map[string]any `json:"config,omitempty"`
	DeveloperInstructions string         `json:"developerInstructions,omitempty"`
	// Offered at thread/start alone: a thread keeps the tools it started with
	DynamicTools []DynamicTool `json:"dynamicTools,omitempty"`
}

// Answer of thread/start and thread/resume: the thread, and the model and provider it runs on
type ThreadResponse struct {
	Thread        Thread `json:"thread"`
	Model         string `json:"model"`
	ModelProvider string `json:"modelProvider"`
	// Where early releases put the id
	SessionID string `json:"sessionId"`
	ThreadID  string `json:"threadId"`
}

type Thread struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
}

// Id of the thread an answer names, wherever the release put it
func (r ThreadResponse) ID() string {
	for _, id := range []string{r.Thread.ID, r.Thread.SessionID, r.SessionID, r.ThreadID} {
		if id = strings.TrimSpace(id); id != "" {
			return id
		}
	}
	return ""
}

// One part of what the person or icebath gives a turn
type Input struct {
	Type string `json:"type"`
	// Of text
	Text         string `json:"text,omitempty"`
	TextElements []any  `json:"text_elements,omitempty"`
	// Of an image by address, data addresses among them, and of a file of this computer
	URL  string `json:"url,omitempty"`
	Path string `json:"path,omitempty"`
}

// Kinds of input
const (
	InputText       = "text"
	InputImage      = "image"
	InputLocalImage = "localImage"
)

// Text input, with the empty list of elements the second protocol asks for
func TextInput(text string) Input {
	return Input{Type: InputText, Text: text, TextElements: []any{}}
}

type TurnStartParams struct {
	ThreadID string  `json:"threadId"`
	Input    []Input `json:"input"`
	Model    string  `json:"model,omitempty"`
	Effort   string  `json:"effort,omitempty"`
	Summary  string  `json:"summary,omitempty"`
	// Speed tier of this turn and those after it: null asks for the standard one, absent keeps the thread's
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

// How a turn ended
const (
	TurnCompleted   = "completed"
	TurnInterrupted = "interrupted"
	TurnFailed      = "failed"
)

// What went wrong in a turn, with what kind of failure the program made of it
type TurnError struct {
	Message string          `json:"message"`
	Info    json.RawMessage `json:"codexErrorInfo"`
	Details string          `json:"additionalDetails"`
}

// Kind of failure the program made of a turn's error, and the HTTP status it carries where it has one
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

// What a notification of a turn says of where it belongs
type Scope struct {
	ThreadID string          `json:"threadId"`
	TurnID   string          `json:"turnId"`
	Turn     *Turn           `json:"turn"`
	Item     json.RawMessage `json:"item"`
}

// Id of the turn a notification belongs to, from its own field or its turn
func (s Scope) Turned() string {
	if s.TurnID != "" {
		return s.TurnID
	}
	if s.Turn != nil {
		return s.Turn.ID
	}
	return ""
}

// One item of a thread, as item/started and item/completed carry it: what every kind has, and the fields of each kind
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
	// webSearch, and what the search did, such as a page it opened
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
	// What the item holds whole, for a kind this record does not name
	Raw json.RawMessage `json:"-"`
}

// Kinds of items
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

// Statuses an item ends with that are no success
var Unsuccessful = []string{"failed", "declined"}

// The item of a notification, its whole JSON kept beside its fields
func ReadItem(raw json.RawMessage) (Item, bool) {
	var item Item
	if len(raw) == 0 || json.Unmarshal(raw, &item) != nil || item.Type == "" {
		return Item{}, false
	}
	item.Raw = raw
	return item, true
}

// One file a fileChange item changes: its path, the kind of change, and the change as text, which is the whole file for a file added or
// removed and a unified diff for one changed
type Change struct {
	Path string     `json:"path"`
	Kind ChangeKind `json:"kind"`
	Diff string     `json:"diff"`
}

type ChangeKind struct {
	Type     string `json:"type"`
	MovePath string `json:"move_path"`
}

// Kinds of change of a file
const (
	ChangeAdd    = "add"
	ChangeDelete = "delete"
	ChangeUpdate = "update"
)

// Text of a delta notification
type Delta struct {
	ItemID string `json:"itemId"`
	Delta  string `json:"delta"`
	// Older releases put the text here
	Text string `json:"text"`
}

// The text the delta carries, wherever the release put it
func (d Delta) Said() string {
	if d.Delta != "" {
		return d.Delta
	}
	return d.Text
}

// The plan of a turn as the model last set it
type Plan struct {
	Explanation string     `json:"explanation"`
	Plan        []PlanStep `json:"plan"`
}

type PlanStep struct {
	Step   string `json:"step"`
	Status string `json:"status"`
}

// Tokens of the thread: of its last request and in all, and the model's window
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

// The error notification: a turn's failure, which the program may try again itself
type ErrorNotice struct {
	Error     TurnError `json:"error"`
	WillRetry bool      `json:"willRetry"`
	ThreadID  string    `json:"threadId"`
	TurnID    string    `json:"turnId"`
}

// A warning the program gives, of its settings or of a feature going away
type Warning struct {
	Message string `json:"message"`
	Summary string `json:"summary"`
	Details string `json:"details"`
}

// The model the program moved a turn to from the one asked for
type Rerouted struct {
	FromModel string `json:"fromModel"`
	ToModel   string `json:"toModel"`
	Reason    string `json:"reason"`
}

// Limits of the account as the program reads them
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

// The program asks leave to run a command
type CommandAsk struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	ItemID   string `json:"itemId"`
	Reason   string `json:"reason"`
	Command  string `json:"command"`
	Cwd      string `json:"cwd"`
	// Kind of ask, command when absent: humanCommand and writeStdin came after rust-v0.125.0
	Kind    string          `json:"kind"`
	Network *NetworkContext `json:"networkApprovalContext"`
}

type NetworkContext struct {
	Host     string `json:"host"`
	Protocol string `json:"protocol"`
}

// The program asks leave to change files
type FileChangeAsk struct {
	ThreadID  string `json:"threadId"`
	TurnID    string `json:"turnId"`
	ItemID    string `json:"itemId"`
	Reason    string `json:"reason"`
	GrantRoot string `json:"grantRoot"`
}

// Answers to an ask of leave
const (
	Accept           = "accept"
	AcceptForSession = "acceptForSession"
	Decline          = "decline"
	Cancel           = "cancel"
)

type Decision struct {
	Decision string `json:"decision"`
}

// The program asks for more than its sandbox allows: the network, or folders to read and write
type PermissionsAsk struct {
	ThreadID    string          `json:"threadId"`
	TurnID      string          `json:"turnId"`
	ItemID      string          `json:"itemId"`
	Cwd         string          `json:"cwd"`
	Reason      string          `json:"reason"`
	Permissions json.RawMessage `json:"permissions"`
}

// What a permissions ask names: the network, and folders by what may be done in them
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

// The program asks the person questions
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

// The thread calls one of icebath's tools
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

// One part of what a tool of icebath's gave back
type ContentItem struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"imageUrl,omitempty"`
}

// Kinds of the parts of a tool's answer
const (
	ContentText  = "inputText"
	ContentImage = "inputImage"
)

// A server of the thread's MCP servers asks the person something: a form to fill in, an address to open, or a check of who they are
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

// Kinds of elicitation
const (
	ElicitForm        = "form"
	ElicitURL         = "url"
	ElicitOpenAIForm  = "openai/form"
	ElicitOpenAIForm2 = "openaiForm"
	ElicitVerify      = "openai/userVerification"
)

// Answers to an elicitation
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

// The program asks icebath for a fresh ChatGPT token it handed in
type TokensAsk struct {
	Reason   string `json:"reason"`
	Previous string `json:"previousAccountId"`
}

type TokensAnswer struct {
	AccessToken string  `json:"accessToken"`
	AccountID   string  `json:"chatgptAccountId"`
	PlanType    *string `json:"chatgptPlanType"`
}

// The approvals of the first protocol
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

// Sign-ins of account/login/start
const (
	LoginAPIKey      = "apiKey"
	LoginChatGPT     = "chatgpt"
	LoginDeviceCode  = "chatgptDeviceCode"
	LoginTokens      = "chatgptAuthTokens"
	AccountChatGPT   = "chatgpt"
	AccountAPIKey    = "apiKey"
	AccountBedrock   = "amazonBedrock"
	AccountGoogleGCP = "gcp"
)

// Parameters of account/login/start for each way of signing in
type LoginParams struct {
	Type        string  `json:"type"`
	APIKey      string  `json:"apiKey,omitempty"`
	AccessToken string  `json:"accessToken,omitempty"`
	AccountID   string  `json:"chatgptAccountId,omitempty"`
	PlanType    *string `json:"chatgptPlanType,omitempty"`
}

// Answer of account/login/start: where the person signs in, or the code they type there
type LoginResponse struct {
	Type            string `json:"type"`
	LoginID         string `json:"loginId"`
	AuthURL         string `json:"authUrl"`
	VerificationURL string `json:"verificationUrl"`
	UserCode        string `json:"userCode"`
}

// The account the program is signed in with
type AccountResponse struct {
	Account *struct {
		Type     string `json:"type"`
		Email    string `json:"email"`
		PlanType string `json:"planType"`
	} `json:"account"`
	RequiresOpenAIAuth bool `json:"requiresOpenaiAuth"`
}

// How a sign-in the program ran ended
type LoginCompleted struct {
	LoginID string `json:"loginId"`
	Success bool   `json:"success"`
	Error   string `json:"error"`
}

// A model the program offers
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

// Codex's own plugins, as plugin/list lists them by marketplace; availability came after rust-v0.125.0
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

// Codex's own MCP servers and how each stands; runtimeStatus and toolsError came after rust-v0.125.0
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
