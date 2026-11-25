package bridge

import "encoding/json"

// Methods the bridge answers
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

// Schema every scope icebath opens is marked with
const SchemaVersion = "icebath.relay.runtime.v1"

// Code a failure of icebath's own side of a managed call is answered with: the bridge raises it as the callback's, and a failure of the
// managed call it unwinds comes back marked as icebath's own
const CodeCallback = -32001

// Handshake icebath opens with
type Initialize struct {
	Protocol int    `json:"protocol"`
	Profile  string `json:"profile"`
	Schema   string `json:"schema"`
	Runtime  string `json:"runtime"`
}

// What the bridge answers the handshake with
type Hello struct {
	Protocol int      `json:"protocol"`
	Bridge   string   `json:"bridge"`
	Relay    string   `json:"relay"`
	Python   string   `json:"python"`
	Codecs   []string `json:"codecs"`
}

// Plugins file of the profile and the kinds of plugin it keeps off
type Plugins struct {
	File string   `json:"file,omitempty"`
	Off  []string `json:"off,omitempty"`
}

// What the plugins of a file resolve to, and whether any of them is on
type Validated struct {
	Report  Report `json:"report"`
	Managed bool   `json:"managed"`
	Plugins []Held `json:"plugins"`
}

// What came of activating the plugins: active with some on, disabled with none on, foreign when another host holds the configuration,
// failed with why, refused when the runtime holds a plugin kept off for the profile, which it was closed for
type Activated struct {
	State   string `json:"state"`
	Managed bool   `json:"managed"`
	Report  Report `json:"report"`
	Failure string `json:"failure"`
	Plugins []Held `json:"plugins"`
}

// States of an activation
const (
	Active   = "active"
	Disabled = "disabled"
	Foreign  = "foreign"
	Failed   = "failed"
	Refused  = "refused"
)

// One plugin as the runtime holds it after an activation, or as a reading of the file would have it: a component by its kind, a dynamic
// plugin by its id
type Held struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Dynamic bool   `json:"dynamic"`
	State   string `json:"state"`
	Failure string `json:"failure"`
}

// States of a plugin
const (
	// On and loaded
	HeldLoaded = "loaded"
	// Kept off for the profile and not loaded
	HeldKeptOff = "kept_off"
	// Kept off for the profile and loaded all the same, which the runtime is refused for
	HeldRefused = "refused"
	// Off in the file, a dynamic plugin not selected, or one that failed its checks
	HeldOff        = "off"
	HeldUnselected = "not_selected"
	HeldFailed     = "failed"
)

// Report of the plugin host as nemo_relay gives it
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

// One thing the plugin host found of the configuration
type Diagnostic struct {
	Level     string `json:"level"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	Component string `json:"component"`
	Field     string `json:"field"`
	Count     int    `json:"count"`
}

// One component of the resolved configuration: a plugin of a kind, on or off, and how it is set
type Component struct {
	Kind    string         `json:"kind"`
	Enabled bool           `json:"enabled"`
	Config  map[string]any `json:"config"`
}

// One dynamic plugin the configuration names, whether it was selected and how its checks stood
type Dynamic struct {
	ID       string            `json:"plugin_id"`
	Manifest string            `json:"manifest_ref"`
	Kind     string            `json:"kind"`
	Selected bool              `json:"selected"`
	Status   map[string]any    `json:"status"`
	Failure  map[string]string `json:"failure"`
}

// Scope of a session, opened under the turn of the session that started it for a subagent's
type SessionOpen struct {
	Session    string         `json:"session"`
	Parent     string         `json:"parent,omitempty"`
	ParentTurn string         `json:"parent_turn,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	Input      map[string]any `json:"input,omitempty"`
	At         float64        `json:"at,omitempty"`
}

// A new segment of a session's scope
type SessionRotate struct {
	Session string         `json:"session"`
	Reason  string         `json:"reason"`
	Input   map[string]any `json:"input,omitempty"`
	At      float64        `json:"at,omitempty"`
}

// End of a session's scope
type SessionClose struct {
	Session string         `json:"session"`
	Output  map[string]any `json:"output,omitempty"`
	At      float64        `json:"at,omitempty"`
}

// Scope of a turn
type TurnBegin struct {
	Session  string         `json:"session"`
	Turn     string         `json:"turn"`
	Metadata map[string]any `json:"metadata,omitempty"`
	Input    map[string]any `json:"input,omitempty"`
	At       float64        `json:"at,omitempty"`
}

// End of a turn's scope, with how the turn ended
type TurnEnd struct {
	Session string  `json:"session"`
	Turn    string  `json:"turn"`
	Outcome string  `json:"outcome"`
	At      float64 `json:"at,omitempty"`
}

// Scope of one model request, under its turn or its session
type CallBegin struct {
	Session string  `json:"session"`
	Turn    string  `json:"turn,omitempty"`
	Request string  `json:"request"`
	Role    string  `json:"role"`
	At      float64 `json:"at,omitempty"`
}

// End of a model request's scope, with what came of it
type CallEnd struct {
	Session string         `json:"session"`
	Request string         `json:"request"`
	Output  map[string]any `json:"output"`
	At      float64        `json:"at,omitempty"`
}

// A mark in a session, such as a compaction
type Mark struct {
	Session string         `json:"session"`
	Name    string         `json:"name"`
	Data    map[string]any `json:"data,omitempty"`
	At      float64        `json:"at,omitempty"`
}

// One tool call run through the tool pipeline of Relay
type ToolExecute struct {
	Exec     string         `json:"exec"`
	Session  string         `json:"session"`
	Turn     string         `json:"turn,omitempty"`
	Tool     string         `json:"tool"`
	Call     string         `json:"call,omitempty"`
	Args     map[string]any `json:"args"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// What came of a tool call through Relay: the tool's own result (Same) or one in its place, the arguments the tool ran with, a refusal before
// it ran, and a failure of the plugins after it ran
type ToolExecuted struct {
	Same    bool           `json:"same"`
	Result  string         `json:"result"`
	Args    map[string]any `json:"args"`
	Refused bool           `json:"refused"`
	Message string         `json:"message"`
	Post    string         `json:"post"`
}

// One model request run through the model pipeline of Relay, its body as the wire sends it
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

// What came of a model request through Relay: the provider's own answer (Same) or one in its place, a refusal before it went out, and a
// failure of the plugins after it was answered
type ModelExecuted struct {
	Same      bool            `json:"same"`
	Response  json.RawMessage `json:"response"`
	Refused   bool            `json:"refused"`
	Message   string          `json:"message"`
	Post      string          `json:"post"`
	Delivered bool            `json:"delivered"`
}

// A model request of a wire Relay can't manage, recorded as it went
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

// How the runtime stands: its plugins, its sessions, the events its plugins saw by kind and the latest of them
type Standing struct {
	State    string         `json:"state"`
	Managed  bool           `json:"managed"`
	Sessions int            `json:"sessions"`
	Counts   map[string]int `json:"counts"`
	Events   []Event        `json:"events"`
}

// One event of the runtime as its plugins saw it
type Event struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Category string `json:"category"`
	At       string `json:"at"`
}

// What the bridge asks of icebath's side of a managed call
type (
	// Runs the tool on the arguments Relay leaves
	ToolRun struct {
		Exec string         `json:"exec"`
		Args map[string]any `json:"args"`
	}
	// Sends the model request: the body with what plugins changed, nil for the request as it was, and the headers they set
	ModelSend struct {
		Exec    string            `json:"exec"`
		Content json.RawMessage   `json:"content"`
		Headers map[string]string `json:"headers"`
	}
	// Asks for the next chunk of the stream the request opened
	ModelNext struct {
		Exec string `json:"exec"`
	}
	// Hands over a chunk of the stream as Relay's plugins leave it
	ModelYield struct {
		Exec  string          `json:"exec"`
		Chunk json.RawMessage `json:"chunk"`
	}
)
