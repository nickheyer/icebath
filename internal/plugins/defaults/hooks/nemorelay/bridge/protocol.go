package bridge

import "encoding/json"

// RPC methods exposed by the bridge.
const (
	MethodInitialize    = "initialize"
	MethodValidate      = "plugins/validate"
	MethodActivate      = "plugins/activate"
	MethodPluginsClose  = "plugins/close"
	MethodSessionOpen   = "session/open"
	MethodSessionRotate = "session/rotate"
	MethodSessionClose  = "session/close"
	MethodTurnBegin     = "turn/begin"
	MethodTurnEnd       = "turn/end"
	MethodCallBegin     = "call/begin"
	MethodCallEnd       = "call/end"
	MethodMark          = "mark"
	MethodToolExecute   = "tool/execute"
	MethodModelExecute  = "llm/execute"
	MethodModelStream   = "llm/stream"
	MethodModelRecord   = "llm/record"
	MethodStatus        = "status"
	MethodShutdown      = "shutdown"
	MethodToolRun       = "tool/run"
	MethodModelSend     = "llm/send"
	MethodModelOpen     = "llm/open"
	MethodModelNext     = "llm/next"
	MethodModelYield    = "llm/yield"
)

// MethodChanged is the notification the bridge sends when it heard plugin events after icebath last called MethodStatus. It sends it
// once until the next MethodStatus call, so a burst of events costs one notification.
const MethodChanged = "status/changed"

// SchemaVersion identifies the icebath runtime scope schema.
const SchemaVersion = "icebath.relay.runtime.v1"

// CodeCallback is the JSON-RPC error code used for host-side callback failures.
const CodeCallback = -32001

// Initialize is the handshake request payload.
type Initialize struct {
	Protocol int    `json:"protocol"`
	Profile  string `json:"profile"`
	Schema   string `json:"schema"`
	Runtime  string `json:"runtime"`
}

// Hello is the handshake response payload.
type Hello struct {
	Protocol int      `json:"protocol"`
	Bridge   string   `json:"bridge"`
	Relay    string   `json:"relay"`
	Python   string   `json:"python"`
	Codecs   []string `json:"codecs"`
}

// Plugins specifies the plugins configuration file and per-profile disabled plugin kinds.
type Plugins struct {
	File string   `json:"file,omitempty"`
	Off  []string `json:"off,omitempty"`
}

// Validated is the result of validating plugins.toml without activating plugins.
type Validated struct {
	Report  Report `json:"report"`
	Managed bool   `json:"managed"`
	Plugins []Held `json:"plugins"`
}

// Activated is the result of loading and activating plugins in the runtime.
type Activated struct {
	State   string `json:"state"`
	Managed bool   `json:"managed"`
	Report  Report `json:"report"`
	Failure string `json:"failure"`
	Plugins []Held `json:"plugins"`
}

// Activation states.
const (
	Active   = "active"
	Disabled = "disabled"
	Foreign  = "foreign"
	Failed   = "failed"
	Refused  = "refused"
)

// Held describes a resolved component or dynamic plugin status.
type Held struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Dynamic bool   `json:"dynamic"`
	State   string `json:"state"`
	Failure string `json:"failure"`
}

// Per-plugin states.
const (
	// Enabled and loaded.
	HeldLoaded = "loaded"
	// Disabled for this profile and not loaded.
	HeldKeptOff = "kept_off"
	// Disabled for this profile but loaded anyway, causing runtime rejection.
	HeldRefused = "refused"
	// Disabled in config, unselected dynamic plugin, or failed validation.
	HeldOff        = "off"
	HeldUnselected = "not_selected"
	HeldFailed     = "failed"
)

// Report mirrors the configuration report returned by nemo_relay.
type Report struct {
	Config struct {
		Diagnostics []Diagnostic `json:"diagnostics"`
		Runtime     []Diagnostic `json:"runtime_diagnostics"`
	} `json:"config"`
	Dynamic  []Dynamic `json:"dynamic_plugins"`
	Paths    []string  `json:"config_paths"`
	Resolved struct {
		Components []Component `json:"components"`
	} `json:"resolved_config"`
}

// Diagnostic represents one configuration validation issue.
type Diagnostic struct {
	Level     string `json:"level"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	Component string `json:"component"`
	Field     string `json:"field"`
	Count     int    `json:"count"`
}

// Component represents a resolved static plugin component.
type Component struct {
	Kind    string         `json:"kind"`
	Enabled bool           `json:"enabled"`
	Config  map[string]any `json:"config"`
}

// Dynamic represents a resolved dynamic plugin entry.
type Dynamic struct {
	ID       string            `json:"plugin_id"`
	Manifest string            `json:"manifest_ref"`
	Kind     string            `json:"kind"`
	Selected bool              `json:"selected"`
	Status   map[string]any    `json:"status"`
	Failure  map[string]string `json:"failure"`
}

// SessionOpen opens a relay session scope, nested under the parent turn for subagents.
type SessionOpen struct {
	Session    string         `json:"session"`
	Parent     string         `json:"parent,omitempty"`
	ParentTurn string         `json:"parent_turn,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	Input      map[string]any `json:"input,omitempty"`
	At         float64        `json:"at,omitempty"`
}

// SessionRotate starts a new segment within an active session scope.
type SessionRotate struct {
	Session string         `json:"session"`
	Reason  string         `json:"reason"`
	Input   map[string]any `json:"input,omitempty"`
	At      float64        `json:"at,omitempty"`
}

// SessionClose closes a session scope.
type SessionClose struct {
	Session string         `json:"session"`
	Output  map[string]any `json:"output,omitempty"`
	At      float64        `json:"at,omitempty"`
}

// TurnBegin opens a turn scope.
type TurnBegin struct {
	Session  string         `json:"session"`
	Turn     string         `json:"turn"`
	Metadata map[string]any `json:"metadata,omitempty"`
	Input    map[string]any `json:"input,omitempty"`
	At       float64        `json:"at,omitempty"`
}

// TurnEnd closes a turn scope with its outcome.
type TurnEnd struct {
	Session string  `json:"session"`
	Turn    string  `json:"turn"`
	Outcome string  `json:"outcome"`
	At      float64 `json:"at,omitempty"`
}

// CallBegin opens a model request scope.
type CallBegin struct {
	Session string  `json:"session"`
	Turn    string  `json:"turn,omitempty"`
	Request string  `json:"request"`
	Role    string  `json:"role"`
	At      float64 `json:"at,omitempty"`
}

// CallEnd closes a model request scope.
type CallEnd struct {
	Session string         `json:"session"`
	Request string         `json:"request"`
	Output  map[string]any `json:"output"`
	At      float64        `json:"at,omitempty"`
}

// Mark records a lifecycle marker event in a session.
type Mark struct {
	Session string         `json:"session"`
	Name    string         `json:"name"`
	Data    map[string]any `json:"data,omitempty"`
	At      float64        `json:"at,omitempty"`
}

// ToolExecute runs a tool call through the relay tool pipeline.
type ToolExecute struct {
	Exec     string         `json:"exec"`
	Session  string         `json:"session"`
	Turn     string         `json:"turn,omitempty"`
	Tool     string         `json:"tool"`
	Call     string         `json:"call,omitempty"`
	Args     map[string]any `json:"args"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// ToolExecuted returns the outcome of a relay-managed tool call.
type ToolExecuted struct {
	Same    bool           `json:"same"`
	Result  string         `json:"result"`
	Args    map[string]any `json:"args"`
	Refused bool           `json:"refused"`
	Message string         `json:"message"`
	Post    string         `json:"post"`
}

// ModelExecute runs an HTTP model request through the relay model pipeline.
type ModelExecute struct {
	Exec      string            `json:"exec"`
	Session   string            `json:"session"`
	Turn      string            `json:"turn,omitempty"`
	Request   string            `json:"request,omitempty"`
	Operation string            `json:"operation"`
	Wire      string            `json:"wire"`
	Model     string            `json:"model,omitempty"`
	Headers   map[string]string `json:"headers"`
	Content   json.RawMessage   `json:"content"`
	Metadata  map[string]any    `json:"metadata,omitempty"`
}

// ModelExecuted returns the outcome of a relay-managed model request.
type ModelExecuted struct {
	Same      bool            `json:"same"`
	Response  json.RawMessage `json:"response"`
	Refused   bool            `json:"refused"`
	Message   string          `json:"message"`
	Post      string          `json:"post"`
	Delivered bool            `json:"delivered"`
}

// ModelRecord records an unmanaged model request for observation.
type ModelRecord struct {
	Session   string         `json:"session"`
	Turn      string         `json:"turn,omitempty"`
	Request   string         `json:"request,omitempty"`
	Operation string         `json:"operation"`
	Model     string         `json:"model,omitempty"`
	Content   any            `json:"content"`
	Response  any            `json:"response,omitempty"`
	Error     string         `json:"error,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
	Started   float64        `json:"started"`
	Ended     float64        `json:"ended"`
}

// Standing summarizes runtime state, active sessions, and plugin event counters.
type Standing struct {
	State    string         `json:"state"`
	Managed  bool           `json:"managed"`
	Sessions int            `json:"sessions"`
	Counts   map[string]int `json:"counts"`
	Events   []Event        `json:"events"`
}

// Event represents one recorded plugin event.
type Event struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Category string `json:"category"`
	At       string `json:"at"`
}

// Host-side RPC payloads invoked by the bridge during managed calls.
type (
	// ToolRun executes the underlying tool with relay-modified arguments.
	ToolRun struct {
		Exec string         `json:"exec"`
		Args map[string]any `json:"args"`
	}
	// ModelSend dispatches the upstream model HTTP request.
	ModelSend struct {
		Exec    string            `json:"exec"`
		Content json.RawMessage   `json:"content"`
		Headers map[string]string `json:"headers"`
	}
	// ModelNext pulls the next SSE chunk from a streaming model response.
	ModelNext struct {
		Exec string `json:"exec"`
	}
	// ModelYield delivers a plugin-transformed SSE chunk.
	ModelYield struct {
		Exec  string          `json:"exec"`
		Chunk json.RawMessage `json:"chunk"`
	}
)
