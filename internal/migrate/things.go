package migrate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What sort of thing another agent's setup holds, which decides the feature that takes it in
type Kind string

// What a thing holds, of one of the types below, which says its kind
type Value interface {
	Kind() Kind
}

// What a setup says of a provider of models the agent may answer with, and of the key or the sign-in its accounts use
type Provider struct {
	// What the program calls it, which a model names it by
	Name  string
	Title string
	// Where its API is reached, which tells its kind: the kind whose hosts it is on, otherwise one of an address of its own
	Address string
	// Shape its requests take when it is no kind icebath knows: openai, responses or anthropic
	API string
	// Where its key is read from, a variable as the program names it. The key itself when the program keeps one
	Variable, Key string
	// Header the program sends its key in: bearer, x-api-key, api-key or x-goog-api-key. Empty leaves the header to the kind
	KeyHeader string
	// Program whose sign-in on this computer its account uses, such as Claude Code, instead of a key
	SignIn string
	// Every model the program lists for it
	Models []string
}

// One value of the profile's environment by its name, such as the token of a chat app, which something of icebath reads
type Variable struct {
	Name, Value string
	// Its value is a key, a token or a password
	Secret bool
}

// Which model the agent answers with, and how hard it thinks
type Model struct {
	// Which provider serves it, as the setup names it: the provider of a Provider thing of the same setup or a kind of icebath. Empty for
	// the one in use
	Provider string
	Name     string
	// How hard it thinks, such as low, medium, high or xhigh, empty to leave it
	Effort string
	// Most steps one reply may take, 0 to leave it
	Turns int
	// Longest one reply may take, in seconds, 0 to leave it
	Seconds int
	// Task is the helper task that the model does, such as compression, when the model is a helper model rather than the agent's model.
	// Its provider and model land in that task's auxiliary settings.
	Task string
}

// A value for one setting of icebath, by its key
type Setting struct {
	Key   string
	Value any
	// Its values, a list, are added to the list the setting holds rather than taking its place, such as domains of a blocklist
	Add bool
}

// Who the agent is, the profile's SOUL.md
type Identity struct {
	// Who it was in the program, said in the heading of the text
	Name string
	Text string
}

// An instruction file the agent reads in a folder it works in, such as AGENTS.md
type Instructions struct {
	Folder, Name, Text string
}

// Entries of what the agent remembers
type Memory struct {
	// What the agent knows of the user, rather than its notes
	User    bool
	Entries []string
}

// What a skill is made of: a folder holding SKILL.md, or its files written out
type Skill struct {
	Name        string
	Description string
	// Where it is copied from, empty for one of Files
	Folder string
	// What it is made of, each file by its path inside it, SKILL.md among them
	Files map[string]string
	// Folder of the skills it goes in, such as claude-code
	Category string
}

// An MCP server the agent connects to
type Server struct {
	Name string
	// Program run on this computer and its arguments, or the address of a server reached over HTTP
	Command string
	Args    []string
	URL     string
	// Variables it is started with and headers its requests carry that hold no secret
	Env, Headers map[string]string
	// Variables and headers that hold one, each kept in the profile's .env and named in its settings
	Secrets, SecretHeaders map[string]string
	// Variables of the profile's environment it is handed by name, such as those a program read from its own
	Passed []string
	Cwd    string
	Off    bool
	// Seconds one call may take, and connecting may take, 0 for icebath's
	Timeout, Connect float64
	// Tools it gives the agent alone, or all but these
	Include, Exclude []string
}

// The server with the values of its secrets left out, their names kept, for a setup brought in without its keys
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

// A command the agent runs without asking, or never
type Rule struct {
	Pattern string
	Deny    bool
}

// A command icebath runs on an event of the agent
type Hook struct {
	// Hook point, such as pre_tool_call
	Event string
	// Tools it is for, a pattern of their names, every tool when empty
	Matcher string
	Command string
	// Seconds it may take, icebath's when 0
	Timeout int
}

// A prompt the agent runs on a schedule
type Job struct {
	Name, Prompt string
	// When it runs, as a scheduled job takes it: a cron expression, every 30m, a time
	Schedule string
	// Time zone its schedule is in, the profile's when empty
	Zone string
	// It waits until the user resumes it, so it does not run twice while the program still runs it
	Paused bool
	// What it loads before it runs, skills by their names here
	Skills  []string
	Workdir string
}

// Someone who may write to the agent on a chat app
type Person struct {
	// Chat app, by the name icebath gives it, such as telegram
	App, ID, Name string
}

// Conversations of the program a session importer reads
type Sessions struct {
	// Name of the session importer
	Importer string
	Paths    []string
}

// Something kept for the user as it is, such as settings with no place here, in the folder of the import
type File struct {
	// Where it goes inside the folder, slash separated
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

// A kind as a plan lists it
type KindInfo struct {
	ID    Kind
	Title string
}

// Every kind, in the order a plan lists them and an import lands them: providers and keys before the model that names them, skills before
// the jobs that load them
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
		{Person{}.Kind(), "People who may write"},
		{Sessions{}.Kind(), "Sessions"},
		{File{}.Kind(), "Kept for you"},
	}
}

// Where the kind stands in the order of Kinds
func (k Kind) place() int {
	return slices.IndexFunc(Kinds(), func(info KindInfo) bool { return info.ID == k })
}

// What a user reads for the kind, its name for one Kinds does not hold
func (k Kind) Title() string {
	if at := k.place(); at >= 0 {
		return Kinds()[at].Title
	}
	return string(k)
}

// One thing of another agent's setup that can come into a profile
type Thing struct {
	// Name of it within the setup, the same from one reading to the next, its kind first: "server/github", "setting/terminal.cwd"
	Key string
	// What it is, as a user reads it: "MCP server github"
	Title string
	// Where it comes from: a file, and the place in it when the file holds more, such as "~/.claude.json, mcpServers.github"
	From string
	// The group of the source it belongs to, an option the user takes or leaves as a whole
	Option string
	// The piece of the setup it belongs to when the setup holds several, such as one bot of a Grok Bot export, which the user may pick
	Part  string
	Value Value
	// Tells a later reading whether it changed at its source: a sum of what it is there, made of the value when empty
	Digest string
	// It holds a key, a token or a password: it comes only when the user brings keys, and its value never leaves this computer
	Secret bool
	// Something the user should know of it, a sentence
	Note string
}

// Says what sort of thing it is, from its value
func (t Thing) Kind() Kind {
	if t.Value == nil {
		return ""
	}
	return t.Value.Kind()
}

// Sum returns the thing's digest at its source: the digest its source gave, otherwise its value's digest.
func (t Thing) Sum() string {
	if t.Digest != "" {
		return t.Digest
	}
	return Digest(t.Value)
}

// Shown returns the whole thing in one line a user reads, with every secret in it shown by its ends only.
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
			line += ", " + v.Address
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
			return v.URL
		}
		return strs.Quote(append([]string{v.Command}, v.Args...)...)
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

// Sums up a value as JSON writes it, which two readings of the same thing share
func Digest(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
