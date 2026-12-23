package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// HandshakeVersions lists supported initialize protocol revisions from oldest to newest.
var HandshakeVersions = []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"}

const (
	// LatestVersion is the newest revision used by stateless server/discover probes.
	LatestVersion = "2026-07-28"
	// HandshakeVersion is the default revision offered during initialize and sent in MCP-Protocol-Version.
	HandshakeVersion = "2025-11-25"
	// ProbeVersion is the revision used during remote server content-type preflight.
	ProbeVersion = "2025-03-26"
)

// ClientName identifies this client in clientInfo.
const ClientName = "icebath-agent"

// Implementation identifies a client or server endpoint.
type Implementation struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Title   string `json:"title,omitempty"`
}

type ClientCapabilities struct {
	Sampling     map[string]any `json:"sampling,omitzero"`
	Elicitation  map[string]any `json:"elicitation,omitzero"`
	Roots        map[string]any `json:"roots,omitempty"`
	Experimental map[string]any `json:"experimental,omitempty"`
}

type InitializeParams struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ClientCapabilities `json:"capabilities"`
	ClientInfo      Implementation     `json:"clientInfo"`
}

// ServerCapabilities lists advertised server capability families; nil indicates unsupported.
type ServerCapabilities struct {
	Tools        map[string]any `json:"tools,omitempty"`
	Resources    map[string]any `json:"resources,omitempty"`
	Prompts      map[string]any `json:"prompts,omitempty"`
	Logging      map[string]any `json:"logging,omitempty"`
	Completions  map[string]any `json:"completions,omitempty"`
	Experimental map[string]any `json:"experimental,omitempty"`
}

// Has reports whether the named capability family (tools, resources, prompts, logging, or completions) is supported.
func (c *ServerCapabilities) Has(family string) bool {
	if c == nil {
		return false
	}
	switch family {
	case "tools":
		return c.Tools != nil
	case "resources":
		return c.Resources != nil
	case "prompts":
		return c.Prompts != nil
	case "logging":
		return c.Logging != nil
	case "completions":
		return c.Completions != nil
	}
	return false
}

// InitializeResult contains the initialize or server/discover response.
type InitializeResult struct {
	ProtocolVersion string              `json:"protocolVersion"`
	Capabilities    *ServerCapabilities `json:"capabilities"`
	ServerInfo      Implementation      `json:"serverInfo"`
	Instructions    string              `json:"instructions,omitempty"`
}

// ToolAnnotations provides server hints about tool behavior.
type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// Tool describes an entry in tools/list.
type Tool struct {
	Name         string           `json:"name"`
	Title        string           `json:"title,omitempty"`
	Description  string           `json:"description,omitempty"`
	InputSchema  map[string]any   `json:"inputSchema"`
	OutputSchema map[string]any   `json:"outputSchema,omitempty"`
	Annotations  *ToolAnnotations `json:"annotations,omitempty"`
	Meta         map[string]any   `json:"_meta,omitempty"`
}

// ReadOnly reports whether the server explicitly marked the tool readOnlyHint=true.
func (t *Tool) ReadOnly() bool {
	return t != nil && t.Annotations != nil && t.Annotations.ReadOnlyHint != nil && *t.Annotations.ReadOnlyHint
}

// Label returns the display name: Title, then Annotations.Title, then Name.
func (t *Tool) Label() string {
	switch {
	case t.Title != "":
		return t.Title
	case t.Annotations != nil && t.Annotations.Title != "":
		return t.Annotations.Title
	}
	return t.Name
}

// listPage is the common envelope for paginated list responses.
type listPage struct {
	Tools      []*Tool     `json:"tools,omitempty"`
	Resources  []*Resource `json:"resources,omitempty"`
	Prompts    []*Prompt   `json:"prompts,omitempty"`
	NextCursor string      `json:"nextCursor,omitempty"`
	TTLMs      *float64    `json:"ttlMs,omitempty"`
	CacheScope string      `json:"cacheScope,omitempty"`
}

// ContentBlock represents one element in a tool result or prompt message.
type ContentBlock struct {
	Type        string            `json:"type"`
	Text        string            `json:"text,omitempty"`
	Data        string            `json:"data,omitempty"`
	MimeType    string            `json:"mimeType,omitempty"`
	URI         string            `json:"uri,omitempty"`
	Name        string            `json:"name,omitempty"`
	Description string            `json:"description,omitempty"`
	Size        *int64            `json:"size,omitempty"`
	Resource    *ResourceContents `json:"resource,omitempty"`
	Meta        map[string]any    `json:"_meta,omitempty"`
}

// ResourceContents contains the payload of an embedded resource or resources/read entry.
type ResourceContents struct {
	URI      string         `json:"uri"`
	MimeType string         `json:"mimeType,omitempty"`
	Text     *string        `json:"text,omitempty"`
	Blob     *string        `json:"blob,omitempty"`
	Meta     map[string]any `json:"_meta,omitempty"`
}

// CallToolResult represents a tools/call response.
type CallToolResult struct {
	Content           []*ContentBlock `json:"content"`
	StructuredContent any             `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
	Meta              map[string]any  `json:"_meta,omitempty"`
}

// UnmarshalJSON decodes structuredContent and _meta while preserving exact JSON numbers.
func (r *CallToolResult) UnmarshalJSON(data []byte) error {
	var wire struct {
		Content           []*ContentBlock `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
		Meta              json.RawMessage `json:"_meta"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*r = CallToolResult{Content: wire.Content, IsError: wire.IsError}
	if len(wire.StructuredContent) > 0 && string(wire.StructuredContent) != "null" {
		value, err := DecodeExact(wire.StructuredContent)
		if err != nil {
			return err
		}
		r.StructuredContent = value
	}
	if len(wire.Meta) > 0 && string(wire.Meta) != "null" {
		value, err := DecodeExact(wire.Meta)
		if err != nil {
			return err
		}
		meta, ok := value.(map[string]any)
		if !ok {
			return &json.UnmarshalTypeError{Value: "non-object", Field: "_meta"}
		}
		r.Meta = meta
	}
	return nil
}

// Shown returns a sanitized copy for session history: full text, image thumbnails, resource URIs and text without raw blobs, structuredContent, and no _meta.
func (r *CallToolResult) Shown() *CallToolResult {
	shown := &CallToolResult{IsError: r.IsError}
	for _, block := range r.Content {
		if block == nil {
			continue
		}
		copied := *block
		copied.Meta = nil
		copied.Data, copied.Size = picture(block.Data, block.MimeType, block.Size)
		if res := block.Resource; res != nil {
			kept := ResourceContents{URI: res.URI, MimeType: res.MimeType}
			if res.Text != nil {
				kept.Text = new(*res.Text)
			}
			if res.Blob != nil {
				var thumbnail string
				if thumbnail, copied.Size = picture(*res.Blob, res.MimeType, copied.Size); thumbnail != "" {
					kept.Blob = &thumbnail
				}
			}
			copied.Resource = &kept
		}
		shown.Content = append(shown.Content, &copied)
	}
	shown.StructuredContent = r.StructuredContent
	return shown
}

// picture returns a base64-encoded thumbnail for image data and computes the decoded byte size if size is nil.
func picture(data, mime string, size *int64) (string, *int64) {
	if data == "" {
		return "", size
	}
	raw, err := base64.StdEncoding.DecodeString(strings.Map(func(r rune) rune {
		if strings.ContainsRune("\r\n\t ", r) {
			return -1
		}
		return r
	}, data))
	if err != nil {
		return "", size
	}
	if size == nil {
		size = new(int64(len(raw)))
	}
	if !strings.HasPrefix(BaseMime(mime), "image/") {
		return "", size
	}
	small, _ := tools.Thumbnail(raw)
	if small == nil {
		return "", size
	}
	return base64.StdEncoding.EncodeToString(small), size
}

// Text returns the first non-empty text block in the result, or an empty string.
func (r *CallToolResult) Text() string {
	for _, block := range r.Content {
		if block != nil && block.Text != "" {
			return block.Text
		}
	}
	return ""
}

// DecodeExact decodes raw JSON while preserving large integers as json.Number.
func DecodeExact(raw []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

// Resource describes an entry in resources/list.
type Resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
	Size        *int64 `json:"size,omitempty"`
}

// ReadResourceResult represents a resources/read response.
type ReadResourceResult struct {
	Contents []*ResourceContents `json:"contents"`
	Meta     map[string]any      `json:"_meta,omitempty"`
}

type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    *bool  `json:"required,omitempty"`
}

// Prompt describes an entry in prompts/list.
type Prompt struct {
	Name        string            `json:"name"`
	Title       string            `json:"title,omitempty"`
	Description string            `json:"description,omitempty"`
	Arguments   []*PromptArgument `json:"arguments,omitempty"`
}

type PromptMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// GetPromptResult represents a prompts/get response.
type GetPromptResult struct {
	Description string           `json:"description,omitempty"`
	Messages    []*PromptMessage `json:"messages"`
	Meta        map[string]any   `json:"_meta,omitempty"`
}

// notifications/progress
type ProgressParams struct {
	ProgressToken json.RawMessage `json:"progressToken"`
	Progress      float64         `json:"progress"`
	Total         *float64        `json:"total,omitempty"`
	Message       string          `json:"message,omitempty"`
}

type ModelHint struct {
	Name string `json:"name,omitempty"`
}

// ModelPreferences specifies model selection hints for a sampling request.
type ModelPreferences struct {
	Hints                []ModelHint `json:"hints,omitempty"`
	CostPriority         *float64    `json:"costPriority,omitempty"`
	SpeedPriority        *float64    `json:"speedPriority,omitempty"`
	IntelligencePriority *float64    `json:"intelligencePriority,omitempty"`
}

type SamplingMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// SamplingTool describes a tool offered to the model during a sampling request.
type SamplingTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema"`
}

// sampling/createMessage
type CreateMessageParams struct {
	Messages         []SamplingMessage `json:"messages"`
	ModelPreferences *ModelPreferences `json:"modelPreferences,omitempty"`
	SystemPrompt     string            `json:"systemPrompt,omitempty"`
	IncludeContext   string            `json:"includeContext,omitempty"`
	Temperature      *float64          `json:"temperature,omitempty"`
	MaxTokens        int               `json:"maxTokens"`
	StopSequences    []string          `json:"stopSequences,omitempty"`
	Metadata         map[string]any    `json:"metadata,omitempty"`
	Tools            []SamplingTool    `json:"tools,omitempty"`
	ToolChoice       map[string]any    `json:"toolChoice,omitempty"`
}

// elicitation/create
type ElicitParams struct {
	Message         string         `json:"message"`
	RequestedSchema map[string]any `json:"requestedSchema,omitempty"`
	Mode            string         `json:"mode,omitempty"`
	URL             string         `json:"url,omitempty"`
	ElicitationID   string         `json:"elicitationId,omitempty"`
	// Property names from requestedSchema in their original wire order.
	Order []string `json:"-"`
}

// UnmarshalJSON decodes params while capturing requestedSchema property order.
func (p *ElicitParams) UnmarshalJSON(data []byte) error {
	type plain ElicitParams
	var wire struct {
		plain
		RequestedSchema json.RawMessage `json:"requestedSchema"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*p = ElicitParams(wire.plain)
	if len(wire.RequestedSchema) == 0 || string(wire.RequestedSchema) == "null" {
		return nil
	}
	if err := json.Unmarshal(wire.RequestedSchema, &p.RequestedSchema); err != nil {
		return err
	}
	var schema struct {
		Properties json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(wire.RequestedSchema, &schema) == nil {
		p.Order = Keys(schema.Properties)
	}
	return nil
}

// Keys returns the keys of a JSON object in their original wire order.
func Keys(raw json.RawMessage) []string {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	var keys []string
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return keys
		}
		key, _ := token.(string)
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
		var skip json.RawMessage
		if decoder.Decode(&skip) != nil {
			return keys
		}
	}
	return keys
}

// ElicitResult represents an elicitation/create response: accept, decline, or cancel.
type ElicitResult struct {
	Action  string         `json:"action"`
	Content map[string]any `json:"content,omitzero"`
}

// MCP JSON-RPC method names.
const (
	MethodInitialize           = "initialize"
	MethodDiscover             = "server/discover"
	MethodInitialized          = "notifications/initialized"
	MethodPing                 = "ping"
	MethodToolsList            = "tools/list"
	MethodToolsCall            = "tools/call"
	MethodResourcesList        = "resources/list"
	MethodResourcesRead        = "resources/read"
	MethodPromptsList          = "prompts/list"
	MethodPromptsGet           = "prompts/get"
	MethodToolsListChanged     = "notifications/tools/list_changed"
	MethodPromptsListChanged   = "notifications/prompts/list_changed"
	MethodResourcesListChanged = "notifications/resources/list_changed"
	MethodLoggingMessage       = "notifications/message"
	MethodProgress             = "notifications/progress"
	MethodCancelled            = "notifications/cancelled"
	MethodCreateMessage        = "sampling/createMessage"
	MethodElicit               = "elicitation/create"
	MethodElicitationComplete  = "notifications/elicitation/complete"
)

// handshakeVersion reports whether v is a supported initialize revision.
func handshakeVersion(v string) bool {
	return slices.Contains(HandshakeVersions, v)
}

// VersionAtLeast reports whether version is known and at least minimum.
func VersionAtLeast(version, minimum string) bool {
	known := append(slices.Clone(HandshakeVersions), LatestVersion)
	v, m := slices.Index(known, version), slices.Index(known, minimum)
	return v >= 0 && m >= 0 && v >= m
}

// BaseMime returns the lowercase MIME type without parameters.
func BaseMime(mime string) string {
	base, _, _ := strings.Cut(mime, ";")
	return strings.ToLower(strings.TrimSpace(base))
}
