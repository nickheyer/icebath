package migrate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Kind identifies the category of an importable item and its corresponding Lander.
type Kind string

// Value is implemented by all typed payloads carried in a Thing.
type Value interface {
	Kind() Kind
}

// Provider represents a model provider configuration and its credential source.
type Provider struct {
	// Provider identifier referenced by models.
	Name  string
	Title string
	// API base URL used to match a built-in provider or configure a custom endpoint.
	Address string
	// Wire protocol for custom endpoints: "openai", "responses", or "anthropic".
	API string
	// Environment variable name or literal API key.
	Variable, Key string
	// Auth header style ("bearer", "x-api-key", "api-key", or "x-goog-api-key"); empty uses the provider default.
	KeyHeader string
	// External program providing local OAuth/sign-in credentials instead of an API key.
	SignIn string
	// Model IDs listed for this provider.
	Models []string
}

// Variable represents a profile environment variable, such as a bot token or API key.
type Variable struct {
	Name, Value string
	// True if the value is a secret stored in .env.
	Secret bool
}

// Model represents the primary or auxiliary model selection and reasoning settings.
type Model struct {
	// Provider name or kind; empty keeps the current provider.
	Provider string
	Name     string
	// Reasoning effort (e.g. "low", "medium", "high", "xhigh"); empty leaves unset.
	Effort string
	// Maximum agent turns per reply; 0 leaves unset.
	Turns int
	// Maximum reply duration in seconds; 0 leaves unset.
	Seconds int
	// Auxiliary task name (such as "compression") for helper model routing.
	Task string
}

// Setting represents an icebath configuration key and value.
type Setting struct {
	Key   string
	Value any
	// When true, append list items to the existing setting instead of replacing it.
	Add bool
}

// Identity represents the agent's SOUL.md profile.
type Identity struct {
	// Heading title identifying the source persona.
	Name string
	Text string
}

// Instructions represents a project instruction file such as AGENTS.md.
type Instructions struct {
	Folder, Name, Text string
}

// Memory represents imported agent notes or user facts.
type Memory struct {
	// True for user facts rather than general agent notes.
	User    bool
	Entries []string
}

// Skill represents an Agent Skill directory or inline file map.
type Skill struct {
	Name        string
	Description string
	// Source directory path; empty when Files is populated.
	Folder string
	// Relative file paths to contents, including SKILL.md.
	Files map[string]string
	// Target skill category subdirectory, e.g. "claude-code".
	Category string
}

// Server represents an MCP server configuration.
type Server struct {
	Name string
	// Local executable and arguments, or HTTP endpoint URL.
	Command string
	Args    []string
	URL     string
	// Non-secret environment variables and HTTP headers.
	Env, Headers map[string]string
	// Secret environment variables and HTTP headers stored in the profile's .env.
	Secrets, SecretHeaders map[string]string
	// Environment variable names passed through from the profile environment.
	Passed []string
	Cwd    string
	Off    bool
	// Call and connect timeouts in seconds; 0 uses icebath defaults.
	Timeout, Connect float64
	// Tool allowlist or denylist.
	Include, Exclude []string
}

// Bare returns a copy of s with secret values cleared while preserving key names.
func (s Server) Bare() Server {
	bare := s
	bare.Secrets, bare.SecretHeaders = map[string]string{}, map[string]string{}
	for name := range s.Secrets {
		bare.Secrets[name] = ""
	}
	for name := range s.SecretHeaders {
		bare.SecretHeaders[name] = ""
	}
	return bare
}

// Rule represents a shell command allow or deny rule.
type Rule struct {
	Pattern string
	Deny    bool
}

// Hook represents a lifecycle hook command.
type Hook struct {
	// Lifecycle hook event, e.g. "pre_tool_call".
	Event string
	// Tool name pattern, or empty for all tools.
	Matcher string
	Command string
	// Timeout in seconds; 0 uses the default.
	Timeout int
}

// Job represents a scheduled prompt.
type Job struct {
	Name, Prompt string
	// Cron expression, interval (e.g. "30m"), or time.
	Schedule string
	// IANA time zone; empty uses the profile default.
	Zone string
	// Import paused so the source app does not duplicate runs.
	Paused bool
	// Skill names loaded when the job runs.
	Skills  []string
	Workdir string
}

// Person represents an allowed chat contact.
type Person struct {
	// Messaging platform ID, e.g. "telegram".
	App, ID, Name string
}

// Sessions identifies conversation files for a session importer.
type Sessions struct {
	// Session importer identifier.
	Importer string
	Paths    []string
}

// File represents an arbitrary file saved verbatim in the import directory.
type File struct {
	// Slash-separated relative path inside the import directory.
	Name string
	Data []byte
}

func (Provider) Kind() Kind     { return "provider" }
func (Variable) Kind() Kind     { return "variable" }
func (Model) Kind() Kind        { return "model" }
func (Setting) Kind() Kind      { return "setting" }
func (Identity) Kind() Kind     { return "identity" }
func (Instructions) Kind() Kind { return "instructions" }
func (Memory) Kind() Kind       { return "memory" }
func (Skill) Kind() Kind        { return "skill" }
func (Server) Kind() Kind       { return "server" }
func (Rule) Kind() Kind         { return "rule" }
func (Hook) Kind() Kind         { return "hook" }
func (Job) Kind() Kind          { return "job" }
func (Person) Kind() Kind       { return "person" }
func (Sessions) Kind() Kind     { return "sessions" }
func (File) Kind() Kind         { return "file" }

// Located returns the folder or file of the computer that runs icebath that importing value reads or writes outside the profile it lands
// in: the folder a skill is copied from, the session files an importer reads, or the project folder an instruction file is written to.
// It returns "" for a value carried whole in what was read, such as a skill given by its files.
func Located(value Value) string {
	switch v := value.(type) {
	case Skill:
		return v.Folder
	case Sessions:
		// The lander reads every path it is given, so any one of them names a file of that computer.
		for _, path := range v.Paths {
			if path != "" {
				return path
			}
		}
	case Instructions:
		return v.Folder
	}
	return ""
}

// KindInfo pairs a Kind ID with its display title.
type KindInfo struct {
	ID    Kind
	Title string
}

// Kinds returns all item kinds in dependency and display order (for example, providers before models and skills before jobs).
func Kinds() []KindInfo {
	return []KindInfo{
		{Provider{}.Kind(), "Providers"},
		{Variable{}.Kind(), "Keys and variables"},
		{Model{}.Kind(), "Model"},
		{Setting{}.Kind(), "Settings"},
		{Identity{}.Kind(), "Identity"},
		{Instructions{}.Kind(), "Instruction files"},
		{Memory{}.Kind(), "Memory"},
		{Skill{}.Kind(), "Skills"},
		{Server{}.Kind(), "MCP servers"},
		{Rule{}.Kind(), "Command rules"},
		{Hook{}.Kind(), "Hooks"},
		{Job{}.Kind(), "Scheduled jobs"},
		{Person{}.Kind(), "Allowed contacts"},
		{Sessions{}.Kind(), "Sessions"},
		{File{}.Kind(), "Saved files"},
	}
}

// Returns the sort index of k in Kinds, or -1 if unknown.
func (k Kind) place() int {
	return slices.IndexFunc(Kinds(), func(info KindInfo) bool { return info.ID == k })
}

// Title returns the display title for k, or the raw kind string if unknown.
func (k Kind) Title() string {
	if at := k.place(); at >= 0 {
		return Kinds()[at].Title
	}
	return string(k)
}

// Thing represents a single importable item from an external agent setup.
type Thing struct {
	// Stable identifier prefixed by kind, e.g. "server/github" or "setting/terminal.cwd".
	Key string
	// Display title, e.g. "MCP server github".
	Title string
	// Source file and optional location within it, e.g. "~/.claude.json, mcpServers.github".
	From string
	// Option ID controlling this item.
	Option string
	// Sub-part name for multi-part exports, such as a specific bot.
	Part  string
	Value Value
	// Source digest for change detection; derived from Value if empty.
	Digest string
	// True if this item contains a secret requiring --keys to import.
	Secret bool
	// Advisory note shown to the user.
	Note string
}

// Kind returns the Kind of t.Value, or empty if nil.
func (t Thing) Kind() Kind {
	if t.Value == nil {
		return ""
	}
	return t.Value.Kind()
}

// Sum returns t.Digest if set, otherwise a digest of t.Value.
func (t Thing) Sum() string {
	if t.Digest != "" {
		return t.Digest
	}
	return Digest(t.Value)
}

// Shown formats a single-line summary of t with secrets masked.
func (t Thing) Shown() string {
	hidden := func(value string) string {
		if value == "" {
			return ""
		}
		return redact.Short(value)
	}
	switch v := t.Value.(type) {
	case Provider:
		line := strs.Filled(v.Title, v.Name)
		if v.Address != "" {
			line += ", " + redact.Shapes(v.Address, redact.Mode{Force: true, URLs: true})
		}
		switch {
		case v.SignIn != "":
			line += ", signed in with " + v.SignIn
		case v.Key != "":
			line += ", key " + hidden(v.Key)
		case v.Variable != "":
			line += ", key in " + v.Variable
		}
		return line
	case Variable:
		if v.Secret {
			return v.Name + " = " + hidden(v.Value)
		}
		return v.Name + " = " + v.Value
	case Model:
		line := v.Name
		if v.Provider != "" {
			line = v.Provider + " / " + v.Name
		}
		if v.Effort != "" {
			line += ", thinking " + v.Effort
		}
		return line
	case Setting:
		if v.Add {
			return v.Key + " + " + fmt.Sprint(v.Value)
		}
		return v.Key + " = " + fmt.Sprint(v.Value)
	case Identity:
		return strs.Line(v.Text)
	case Instructions:
		return filepath.Join(v.Folder, v.Name)
	case Memory:
		return strs.Count(len(v.Entries), "entry")
	case Skill:
		return strs.Filled(v.Description, v.Name)
	case Server:
		if v.URL != "" {
			return redact.Shapes(v.URL, redact.Mode{Force: true, URLs: true})
		}
		return redact.Shapes(strs.Quote(append([]string{v.Command}, v.Args...)...), redact.Mode{Force: true, URLs: true})
	case Rule:
		if v.Deny {
			return "never " + v.Pattern
		}
		return "allow " + v.Pattern
	case Hook:
		line := v.Event
		if v.Matcher != "" {
			line += " for " + v.Matcher
		}
		return line + ": " + v.Command
	case Job:
		return v.Schedule + ": " + strs.Line(v.Prompt)
	case Person:
		return v.App + " " + strs.Filled(v.Name, v.ID)
	case Sessions:
		return strs.Count(len(v.Paths), "session")
	case File:
		return v.Name + ", " + strs.Size(float64(len(v.Data)))
	}
	return ""
}

// Digest returns the hex SHA-256 hash of value serialized as JSON.
func Digest(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
