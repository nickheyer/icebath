package acp

// What either end may add to a message beside what the protocol says it holds
type Meta = map[string]any

// A program that speaks the protocol, as it names itself
type Implementation struct {
	Meta    Meta   `json:"_meta,omitempty"`
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

// The first request of a client: the version of the protocol it speaks and what it can do for the agent
type InitializeRequest struct {
	Meta               Meta                `json:"_meta,omitempty"`
	ProtocolVersion    int                 `json:"protocolVersion"`
	ClientCapabilities *ClientCapabilities `json:"clientCapabilities,omitempty"`
	ClientInfo         *Implementation     `json:"clientInfo,omitempty"`
}

type InitializeResponse struct {
	Meta              Meta               `json:"_meta,omitempty"`
	ProtocolVersion   int                `json:"protocolVersion"`
	AgentCapabilities *AgentCapabilities `json:"agentCapabilities,omitempty"`
	AgentInfo         *Implementation    `json:"agentInfo,omitempty"`
	AuthMethods       []AuthMethod       `json:"authMethods"`
}

// What a client does for the agent: reading and writing files as the editor holds them, running commands in its terminals, and asking
// its person questions in a form
type ClientCapabilities struct {
	Meta        Meta                    `json:"_meta,omitempty"`
	FS          *FileSystemCapabilities `json:"fs,omitempty"`
	Terminal    bool                    `json:"terminal,omitempty"`
	Elicitation *ElicitationCapability  `json:"elicitation,omitempty"`
}

type FileSystemCapabilities struct {
	Meta          Meta `json:"_meta,omitempty"`
	ReadTextFile  bool `json:"readTextFile,omitempty"`
	WriteTextFile bool `json:"writeTextFile,omitempty"`
}

// The ways a client asks its person something for the agent, each present when the client has it
type ElicitationCapability struct {
	Form map[string]any `json:"form,omitempty"`
	URL  map[string]any `json:"url,omitempty"`
}

// What an agent can do: load a session it kept, what a prompt may carry, the kinds of MCP server it connects to, and what it does with
// sessions beside answering them
type AgentCapabilities struct {
	Meta                Meta                 `json:"_meta,omitempty"`
	LoadSession         bool                 `json:"loadSession,omitempty"`
	PromptCapabilities  *PromptCapabilities  `json:"promptCapabilities,omitempty"`
	MCPCapabilities     *MCPCapabilities     `json:"mcpCapabilities,omitempty"`
	SessionCapabilities *SessionCapabilities `json:"sessionCapabilities,omitempty"`
}

type PromptCapabilities struct {
	Meta            Meta `json:"_meta,omitempty"`
	Image           bool `json:"image,omitempty"`
	Audio           bool `json:"audio,omitempty"`
	EmbeddedContext bool `json:"embeddedContext,omitempty"`
}

type MCPCapabilities struct {
	Meta Meta `json:"_meta,omitempty"`
	HTTP bool `json:"http,omitempty"`
	SSE  bool `json:"sse,omitempty"`
}

// What an agent does with sessions beside answering them, each present when the agent does it
type SessionCapabilities struct {
	Meta   Meta      `json:"_meta,omitempty"`
	List   *struct{} `json:"list,omitempty"`
	Fork   *struct{} `json:"fork,omitempty"`
	Resume *struct{} `json:"resume,omitempty"`
	Close  *struct{} `json:"close,omitempty"`
}

// A variable a way of signing in asks the person for
type AuthEnvVar struct {
	Meta     Meta   `json:"_meta,omitempty"`
	Name     string `json:"name"`
	Label    string `json:"label,omitempty"`
	Optional bool   `json:"optional,omitempty"`
	Secret   bool   `json:"secret,omitempty"`
}

// A way of signing in an agent offers. One with no type is the agent's own to run; env_var asks the client to set variables, and
// terminal has the client run the agent in a terminal with the arguments and variables given
type AuthMethod struct {
	Meta        Meta              `json:"_meta,omitempty"`
	Type        string            `json:"type,omitempty"`
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Link        string            `json:"link,omitempty"`
	Vars        []AuthEnvVar      `json:"vars,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
}

type AuthenticateRequest struct {
	Meta     Meta   `json:"_meta,omitempty"`
	MethodID string `json:"methodId"`
}

// A variable or a header by its name
type Named struct {
	Meta  Meta   `json:"_meta,omitempty"`
	Name  string `json:"name"`
	Value string `json:"value"`
}

// An MCP server a client hands a session: one started as a program when it has no type, or one reached over HTTP or SSE
type MCPServer struct {
	Meta    Meta     `json:"_meta,omitempty"`
	Type    string   `json:"type,omitempty"`
	Name    string   `json:"name"`
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	Env     []Named  `json:"env,omitempty"`
	URL     string   `json:"url,omitempty"`
	Headers []Named  `json:"headers,omitempty"`
}

// A way a session works that the person picks, such as asking before each edit
type SessionMode struct {
	Meta        Meta   `json:"_meta,omitempty"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type SessionModeState struct {
	Meta           Meta          `json:"_meta,omitempty"`
	CurrentModeID  string        `json:"currentModeId"`
	AvailableModes []SessionMode `json:"availableModes"`
}

type ModelInfo struct {
	Meta        Meta   `json:"_meta,omitempty"`
	ModelID     string `json:"modelId"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type SessionModelState struct {
	Meta            Meta        `json:"_meta,omitempty"`
	CurrentModelID  string      `json:"currentModelId"`
	AvailableModels []ModelInfo `json:"availableModels"`
}

// What an agent says of a session it made, loaded, resumed or forked: the id of one it made, and what the person can set on it
type SessionState struct {
	Meta          Meta                  `json:"_meta,omitempty"`
	SessionID     string                `json:"sessionId,omitempty"`
	Modes         *SessionModeState     `json:"modes,omitempty"`
	Models        *SessionModelState    `json:"models,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
}

// A request about a session in a folder: a new one, or the one named loaded, resumed or forked there
type SessionRequest struct {
	Meta       Meta        `json:"_meta,omitempty"`
	SessionID  string      `json:"sessionId,omitempty"`
	Cwd        string      `json:"cwd"`
	MCPServers []MCPServer `json:"mcpServers"`
}

type ListSessionsRequest struct {
	Meta   Meta   `json:"_meta,omitempty"`
	Cwd    string `json:"cwd,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

type SessionInfo struct {
	Meta      Meta   `json:"_meta,omitempty"`
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Title     string `json:"title,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

type ListSessionsResponse struct {
	Meta       Meta          `json:"_meta,omitempty"`
	Sessions   []SessionInfo `json:"sessions"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

// A request that names a session and nothing else, such as closing it or stopping its reply
type SessionNamed struct {
	Meta      Meta   `json:"_meta,omitempty"`
	SessionID string `json:"sessionId"`
}

type SetSessionModeRequest struct {
	Meta      Meta   `json:"_meta,omitempty"`
	SessionID string `json:"sessionId"`
	ModeID    string `json:"modeId"`
}

type SetSessionModelRequest struct {
	Meta      Meta   `json:"_meta,omitempty"`
	SessionID string `json:"sessionId"`
	ModelID   string `json:"modelId"`
}

// Sets one option of a session: a choice by its value, or a switch on or off
type SetSessionConfigOptionRequest struct {
	Meta      Meta   `json:"_meta,omitempty"`
	Type      string `json:"type,omitempty"`
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     any    `json:"value"`
}

type SetSessionConfigOptionResponse struct {
	Meta          Meta                  `json:"_meta,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions"`
}

type PromptRequest struct {
	Meta      Meta           `json:"_meta,omitempty"`
	SessionID string         `json:"sessionId"`
	MessageID string         `json:"messageId,omitempty"`
	Prompt    []ContentBlock `json:"prompt"`
}

// How many tokens a reply took
type Usage struct {
	InputTokens       int  `json:"inputTokens"`
	OutputTokens      int  `json:"outputTokens"`
	TotalTokens       int  `json:"totalTokens"`
	CachedReadTokens  *int `json:"cachedReadTokens,omitempty"`
	CachedWriteTokens *int `json:"cachedWriteTokens,omitempty"`
	ThoughtTokens     *int `json:"thoughtTokens,omitempty"`
}

type PromptResponse struct {
	Meta          Meta   `json:"_meta,omitempty"`
	StopReason    string `json:"stopReason"`
	Usage         *Usage `json:"usage,omitempty"`
	UserMessageID string `json:"userMessageId,omitempty"`
}

// Tells a client what a session did
type SessionNotification struct {
	Meta      Meta          `json:"_meta,omitempty"`
	SessionID string        `json:"sessionId"`
	Update    SessionUpdate `json:"update"`
}

// Who a block of content is for, and how much it matters
type Annotations struct {
	Meta         Meta     `json:"_meta,omitempty"`
	Audience     []string `json:"audience,omitempty"`
	LastModified string   `json:"lastModified,omitempty"`
	Priority     *float64 `json:"priority,omitempty"`
}

type TextContent struct {
	Meta        Meta         `json:"_meta,omitempty"`
	Annotations *Annotations `json:"annotations,omitempty"`
	Text        string       `json:"text"`
}

// A picture or a sound, its bytes in base64
type MediaContent struct {
	Meta        Meta         `json:"_meta,omitempty"`
	Annotations *Annotations `json:"annotations,omitempty"`
	Data        string       `json:"data"`
	MimeType    string       `json:"mimeType"`
	URI         string       `json:"uri,omitempty"`
}

// A resource by where it is, which the agent reads itself when it can
type ResourceLink struct {
	Meta        Meta         `json:"_meta,omitempty"`
	Annotations *Annotations `json:"annotations,omitempty"`
	URI         string       `json:"uri"`
	Name        string       `json:"name"`
	Title       string       `json:"title,omitempty"`
	Description string       `json:"description,omitempty"`
	MimeType    string       `json:"mimeType,omitempty"`
	Size        *int         `json:"size,omitempty"`
}

// What a resource holds: text, or bytes in base64
type ResourceContents struct {
	Meta     Meta    `json:"_meta,omitempty"`
	URI      string  `json:"uri"`
	MimeType string  `json:"mimeType,omitempty"`
	Text     *string `json:"text,omitempty"`
	Blob     *string `json:"blob,omitempty"`
}

// A resource handed over whole
type EmbeddedResource struct {
	Meta        Meta             `json:"_meta,omitempty"`
	Annotations *Annotations     `json:"annotations,omitempty"`
	Resource    ResourceContents `json:"resource"`
}

// A part of a message of the person, of the agent, or of what it thought
type MessageChunk struct {
	Meta      Meta         `json:"_meta,omitempty"`
	Content   ContentBlock `json:"content"`
	MessageID string       `json:"messageId,omitempty"`
}

type PlanEntry struct {
	Meta     Meta   `json:"_meta,omitempty"`
	Content  string `json:"content"`
	Priority string `json:"priority"`
	Status   string `json:"status"`
}

type Plan struct {
	Meta    Meta        `json:"_meta,omitempty"`
	Entries []PlanEntry `json:"entries"`
}

// What a command takes after its name, as a hint shown where it is typed
type CommandInput struct {
	Meta Meta   `json:"_meta,omitempty"`
	Hint string `json:"hint"`
}

type AvailableCommand struct {
	Meta        Meta          `json:"_meta,omitempty"`
	Name        string        `json:"name"`
	Description string        `json:"description"`
	Input       *CommandInput `json:"input,omitempty"`
}

type AvailableCommands struct {
	Meta              Meta               `json:"_meta,omitempty"`
	AvailableCommands []AvailableCommand `json:"availableCommands"`
}

type CurrentMode struct {
	Meta          Meta   `json:"_meta,omitempty"`
	CurrentModeID string `json:"currentModeId"`
}

type ConfigOptions struct {
	Meta          Meta                  `json:"_meta,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions"`
}

type SessionInfoUpdate struct {
	Meta      Meta    `json:"_meta,omitempty"`
	Title     *string `json:"title,omitempty"`
	UpdatedAt string  `json:"updatedAt,omitempty"`
}

type Cost struct {
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
}

// How full the window of the session's model is, and what the session cost so far
type UsageUpdate struct {
	Meta Meta  `json:"_meta,omitempty"`
	Size int   `json:"size"`
	Used int   `json:"used"`
	Cost *Cost `json:"cost,omitempty"`
}

// A change to a file as a call of a tool makes it: the text it had, none for a new file, and the text it gets
type Diff struct {
	Meta    Meta    `json:"_meta,omitempty"`
	Path    string  `json:"path"`
	OldText *string `json:"oldText,omitempty"`
	NewText string  `json:"newText"`
}

// A terminal of the client a call of a tool runs in
type TerminalRef struct {
	Meta       Meta   `json:"_meta,omitempty"`
	TerminalID string `json:"terminalId"`
}

// A file a call of a tool is about, with the line where it is at one
type ToolCallLocation struct {
	Meta Meta   `json:"_meta,omitempty"`
	Path string `json:"path"`
	Line *int   `json:"line,omitempty"`
}

// A call of a tool as it starts
type ToolCall struct {
	Meta       Meta               `json:"_meta,omitempty"`
	ToolCallID string             `json:"toolCallId"`
	Title      string             `json:"title"`
	Kind       string             `json:"kind,omitempty"`
	Status     string             `json:"status,omitempty"`
	Content    []ToolCallContent  `json:"content,omitempty"`
	Locations  []ToolCallLocation `json:"locations,omitempty"`
	RawInput   any                `json:"rawInput,omitempty"`
	RawOutput  any                `json:"rawOutput,omitempty"`
}

// What changed of a call of a tool since it started: only what is set here changes
type ToolCallUpdate struct {
	Meta       Meta               `json:"_meta,omitempty"`
	ToolCallID string             `json:"toolCallId"`
	Title      *string            `json:"title,omitempty"`
	Kind       string             `json:"kind,omitempty"`
	Status     string             `json:"status,omitempty"`
	Content    []ToolCallContent  `json:"content,omitempty"`
	Locations  []ToolCallLocation `json:"locations,omitempty"`
	RawInput   any                `json:"rawInput,omitempty"`
	RawOutput  any                `json:"rawOutput,omitempty"`
}

// One answer a person may give a request for permission
type PermissionOption struct {
	Meta     Meta   `json:"_meta,omitempty"`
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

type RequestPermissionRequest struct {
	Meta      Meta               `json:"_meta,omitempty"`
	SessionID string             `json:"sessionId"`
	ToolCall  ToolCallUpdate     `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
}

type RequestPermissionResponse struct {
	Meta    Meta              `json:"_meta,omitempty"`
	Outcome PermissionOutcome `json:"outcome"`
}

// Asks the person of a client something in a form whose fields a schema describes
type ElicitationRequest struct {
	Meta            Meta           `json:"_meta,omitempty"`
	SessionID       string         `json:"sessionId"`
	Mode            string         `json:"mode"`
	Message         string         `json:"message"`
	RequestedSchema map[string]any `json:"requestedSchema,omitempty"`
}

// What the person did with a form: accept with what they filled in, decline, or cancel
type ElicitationResponse struct {
	Meta    Meta           `json:"_meta,omitempty"`
	Action  string         `json:"action"`
	Content map[string]any `json:"content,omitempty"`
}

type ReadTextFileRequest struct {
	Meta      Meta   `json:"_meta,omitempty"`
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Line      *int   `json:"line,omitempty"`
	Limit     *int   `json:"limit,omitempty"`
}

type ReadTextFileResponse struct {
	Meta    Meta   `json:"_meta,omitempty"`
	Content string `json:"content"`
}

type WriteTextFileRequest struct {
	Meta      Meta   `json:"_meta,omitempty"`
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Content   string `json:"content"`
}

type CreateTerminalRequest struct {
	Meta            Meta     `json:"_meta,omitempty"`
	SessionID       string   `json:"sessionId"`
	Command         string   `json:"command"`
	Args            []string `json:"args,omitempty"`
	Cwd             string   `json:"cwd,omitempty"`
	Env             []Named  `json:"env,omitempty"`
	OutputByteLimit *int     `json:"outputByteLimit,omitempty"`
}

type CreateTerminalResponse struct {
	Meta       Meta   `json:"_meta,omitempty"`
	TerminalID string `json:"terminalId"`
}

// A request about a terminal of the client a session started: its output, its end, killing its command or letting it go
type TerminalRequest struct {
	Meta       Meta   `json:"_meta,omitempty"`
	SessionID  string `json:"sessionId"`
	TerminalID string `json:"terminalId"`
}

// How the command of a terminal ended
type TerminalExitStatus struct {
	Meta     Meta    `json:"_meta,omitempty"`
	ExitCode *int    `json:"exitCode,omitempty"`
	Signal   *string `json:"signal,omitempty"`
}

type TerminalOutputResponse struct {
	Meta       Meta                `json:"_meta,omitempty"`
	Output     string              `json:"output"`
	Truncated  bool                `json:"truncated"`
	ExitStatus *TerminalExitStatus `json:"exitStatus,omitempty"`
}
