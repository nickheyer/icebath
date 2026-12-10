package acp

// Meta stores extension fields allowed on ACP payloads.
type Meta = map[string]any

// Implementation identifies a client or agent.
type Implementation struct {
	Meta    Meta   `json:"_meta,omitempty"`
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

// InitializeRequest negotiates protocol version and client capabilities.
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

// ClientCapabilities declares filesystem, terminal, and elicitation features supported by the client.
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

// ElicitationCapability declares supported user-prompt mechanisms.
type ElicitationCapability struct {
	Form map[string]any `json:"form,omitempty"`
	URL  map[string]any `json:"url,omitempty"`
}

// AgentCapabilities declares session loading, prompt modalities, MCP transports, and session actions.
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

// SessionCapabilities declares optional session lifecycle methods.
type SessionCapabilities struct {
	Meta   Meta      `json:"_meta,omitempty"`
	List   *struct{} `json:"list,omitempty"`
	Fork   *struct{} `json:"fork,omitempty"`
	Resume *struct{} `json:"resume,omitempty"`
	Close  *struct{} `json:"close,omitempty"`
}

// AuthEnvVar describes an environment variable requested for authentication.
type AuthEnvVar struct {
	Meta     Meta   `json:"_meta,omitempty"`
	Name     string `json:"name"`
	Label    string `json:"label,omitempty"`
	Optional bool   `json:"optional,omitempty"`
	Secret   bool   `json:"secret,omitempty"`
}

// AuthMethod describes an authentication mechanism (agent-managed, env_var, or terminal).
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

// Named represents a name-value pair for environment variables or HTTP headers.
type Named struct {
	Meta  Meta   `json:"_meta,omitempty"`
	Name  string `json:"name"`
	Value string `json:"value"`
}

// MCPServer configures an MCP server passed to a session (stdio when Type is empty, or HTTP/SSE).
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

// SessionMode describes a selectable operating mode for a session.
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

// SessionState returns the session ID and available modes, models, and config options.
type SessionState struct {
	Meta          Meta                  `json:"_meta,omitempty"`
	SessionID     string                `json:"sessionId,omitempty"`
	Modes         *SessionModeState     `json:"modes,omitempty"`
	Models        *SessionModelState    `json:"models,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
}

// SessionRequest creates, loads, resumes, or forks a session.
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

// SessionNamed identifies a session for close or cancel requests.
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

// SetSessionConfigOptionRequest updates a session choice or boolean option.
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

// Usage reports token counts for a prompt response.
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

// SessionNotification delivers a session update to the client.
type SessionNotification struct {
	Meta      Meta          `json:"_meta,omitempty"`
	SessionID string        `json:"sessionId"`
	Update    SessionUpdate `json:"update"`
}

// Annotations specifies target audience and priority metadata for content.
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

// MediaContent stores base64-encoded image or audio data.
type MediaContent struct {
	Meta        Meta         `json:"_meta,omitempty"`
	Annotations *Annotations `json:"annotations,omitempty"`
	Data        string       `json:"data"`
	MimeType    string       `json:"mimeType"`
	URI         string       `json:"uri,omitempty"`
}

// ResourceLink references an external resource URI for the agent to read.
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

// ResourceContents stores inline text or base64 blob data for a resource.
type ResourceContents struct {
	Meta     Meta    `json:"_meta,omitempty"`
	URI      string  `json:"uri"`
	MimeType string  `json:"mimeType,omitempty"`
	Text     *string `json:"text,omitempty"`
	Blob     *string `json:"blob,omitempty"`
}

// EmbeddedResource embeds a complete resource inline.
type EmbeddedResource struct {
	Meta        Meta             `json:"_meta,omitempty"`
	Annotations *Annotations     `json:"annotations,omitempty"`
	Resource    ResourceContents `json:"resource"`
}

// MessageChunk represents a streamed message or thought fragment.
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

// CommandInput describes expected arguments for an available command.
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

// UsageUpdate reports current context-window usage and cumulative session cost.
type UsageUpdate struct {
	Meta Meta  `json:"_meta,omitempty"`
	Size int   `json:"size"`
	Used int   `json:"used"`
	Cost *Cost `json:"cost,omitempty"`
}

// Diff represents a file edit; OldText is nil for newly created files.
type Diff struct {
	Meta    Meta    `json:"_meta,omitempty"`
	Path    string  `json:"path"`
	OldText *string `json:"oldText,omitempty"`
	NewText string  `json:"newText"`
}

// TerminalRef identifies a client-managed terminal.
type TerminalRef struct {
	Meta       Meta   `json:"_meta,omitempty"`
	TerminalID string `json:"terminalId"`
}

// ToolCallLocation identifies a file path and optional line number touched by a tool call.
type ToolCallLocation struct {
	Meta Meta   `json:"_meta,omitempty"`
	Path string `json:"path"`
	Line *int   `json:"line,omitempty"`
}

// ToolCall represents the initial state of a tool invocation.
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

// ToolCallUpdate patches non-empty fields of an active tool call.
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

// PermissionOption describes a user-selectable permission choice.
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

// ElicitationRequest prompts the user with a schema-described form.
type ElicitationRequest struct {
	Meta            Meta           `json:"_meta,omitempty"`
	SessionID       string         `json:"sessionId"`
	Mode            string         `json:"mode"`
	Message         string         `json:"message"`
	RequestedSchema map[string]any `json:"requestedSchema,omitempty"`
}

// ElicitationResponse returns the user's form action (accept, decline, or cancel) and values.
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

// TerminalRequest targets a client-managed terminal for output, wait, kill, or release.
type TerminalRequest struct {
	Meta       Meta   `json:"_meta,omitempty"`
	SessionID  string `json:"sessionId"`
	TerminalID string `json:"terminalId"`
}

// TerminalExitStatus reports how a terminal command terminated.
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
