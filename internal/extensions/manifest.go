package extensions

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Supported extension manifest filenames (native YAML and Agent Plugins JSON).
const (
	ManifestFile = "extension.yaml"
	portableFile = "plugin.json"
)

// Supported extension execution runtimes.
const (
	// Program runs a native executable communicating over stdin/stdout frames.
	Program = "program"
	// Wasm runs a WebAssembly module sandboxed inside icebath.
	Wasm = "wasm"
)

// Highest manifest format version supported by this build.
const manifestFormat = 1

// Default module memory limit and per-call timeout when omitted from limits.
const (
	defaultMemoryMB    = 256
	defaultCallSeconds = 120
)

// Manifest describes an extension's metadata, runtime, capabilities, settings, and permission grants.
type Manifest struct {
	// Manifest schema format version (defaults to 1 when unset).
	Format      int    `yaml:"format"`
	Name        string `yaml:"name"`
	Title       string `yaml:"title"`
	Version     string `yaml:"version"`
	Description string `yaml:"description"`
	Author      person `yaml:"author"`
	Homepage    string `yaml:"homepage"`
	License     string `yaml:"license"`
	Tags        words  `yaml:"tags"`
	// Minimum required icebath version, or empty if any version is allowed.
	Icebath string `yaml:"icebath"`
	// Informational list of companion extension names.
	Works words `yaml:"works"`
	// Execution runtime and entrypoint arguments, or empty for asset-only extensions.
	Runtime string `yaml:"runtime"`
	Entry   words  `yaml:"entry"`
	// Required and optional environment variables read by the extension.
	Needs    []EnvSpec `yaml:"needs"`
	Optional []EnvSpec `yaml:"optional"`
	// Extension-specific settings stored under extensions.<name>.
	Settings []SettingSpec `yaml:"settings"`
	// Relative paths to skill directories, theme files, prompt commands, and locale directories.
	Skills   words           `yaml:"skills"`
	Styles   words           `yaml:"styles"`
	Commands []PromptCommand `yaml:"commands"`
	Locales  words           `yaml:"locales"`
	// Scheduled job blueprints offered by this extension.
	Jobs []JobSpec `yaml:"jobs"`
	// Bundled MCP servers keyed by server name.
	Servers map[string]Server `yaml:"servers"`
	Grants  Grants            `yaml:"grants"`
	Limits  Limits            `yaml:"limits"`
	// Declared tools and hooks displayed before installation.
	Adds Adds `yaml:"adds"`
	// True when loaded from an Agent Plugins plugin.json manifest.
	Portable bool `yaml:"-"`
}

// Limits configures memory and call timeout caps for extension modules.
type Limits struct {
	MemoryMB    int `yaml:"memory_mb"`
	CallSeconds int `yaml:"call_seconds"`
}

// Adds lists tools and hooks declared by an extension manifest.
type Adds struct {
	Tools words `yaml:"tools"`
	Hooks words `yaml:"hooks"`
}

// EnvSpec describes an environment variable used by an extension.
type EnvSpec struct {
	Name   string `yaml:"name"`
	About  string `yaml:"about"`
	URL    string `yaml:"url"`
	Secret *bool  `yaml:"secret"`
	// Overrides whether this variable is withheld from agent shell commands; defaults to the extension's kind privacy.
	Private *bool `yaml:"private"`
}

func (e *EnvSpec) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		e.Name = strings.TrimSpace(node.Value)
		return nil
	}
	type plain EnvSpec
	return node.Decode((*plain)(e))
}

// Hidden reports whether this variable stores a secret, using the explicit flag or variable name heuristics.
func (e EnvSpec) Hidden() bool {
	if e.Secret != nil {
		return *e.Secret
	}
	return config.Credential(e.Name)
}

// SettingSpec declares a configurable extension setting.
type SettingSpec struct {
	Key   string `yaml:"key"`
	Title string `yaml:"title"`
	About string `yaml:"about"`
	Help  string `yaml:"help"`
	// Value type: toggle, number, decimal, list, duration, secret, or text.
	Type    string    `yaml:"type"`
	Default yaml.Node `yaml:"default"`
	Options []choice  `yaml:"options"`
	Env     words     `yaml:"env"`
	// List splitting mode from config.SplitNames: words (default), names, lines, or arguments.
	Split string `yaml:"split"`
	// Overrides whether Env variables are withheld from agent shell commands; secret settings are always withheld.
	Private *bool `yaml:"private"`
}

// choice defines a selectable option value for a text setting.
type choice config.Option

func (c *choice) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		c.Value = strings.TrimSpace(node.Value)
		return nil
	}
	var fields struct {
		Value string `yaml:"value"`
		Title string `yaml:"title"`
		About string `yaml:"about"`
	}
	if err := node.Decode(&fields); err != nil {
		return err
	}
	*c = choice{Value: fields.Value, Title: fields.Title, About: fields.About}
	return nil
}

// PromptCommand defines a prompt-based slash command where $ARGUMENTS expands to trailing user input.
type PromptCommand struct {
	Name   string `yaml:"name"`
	About  string `yaml:"about"`
	Prompt string `yaml:"prompt"`
}

// JobSpec defines a scheduled job template with braced placeholder slots and optional delivery target and skills.
type JobSpec struct {
	Name     string     `yaml:"name"`
	Title    string     `yaml:"title"`
	About    string     `yaml:"about"`
	Category string     `yaml:"category"`
	Schedule string     `yaml:"schedule"`
	Prompt   string     `yaml:"prompt"`
	Slots    []SlotSpec `yaml:"slots"`
	Deliver  string     `yaml:"deliver"`
	Skills   words      `yaml:"skills"`
}

// SlotSpec defines a user-supplied template slot referenced in braces inside a JobSpec schedule or prompt.
type SlotSpec struct {
	Name string `yaml:"name"`
	// Slot type: time, enum, text (default), or weekdays.
	Kind     string `yaml:"kind"`
	Label    string `yaml:"label"`
	Default  string `yaml:"default"`
	Help     string `yaml:"help"`
	Options  words  `yaml:"options"`
	Optional bool   `yaml:"optional"`
	Strict   bool   `yaml:"strict"`
}

// Server configures a bundled MCP server.
type Server struct {
	Command string            `yaml:"command" json:"command"`
	Args    []string          `yaml:"args" json:"args"`
	Env     map[string]string `yaml:"env" json:"env"`
	URL     string            `yaml:"url" json:"url"`
	Headers map[string]string `yaml:"headers" json:"headers"`
}

// Pattern matching ${NAME} or ${env:NAME} variable references in MCP server configuration.
var reference = regexp.MustCompile(`\$\{\s*(?:env:\s*)?([A-Za-z_][A-Za-z0-9_]*)\s*\}`)

// Folder placeholders expanded directly to the extension directory without reading environment variables.
var folderMarks = []string{"EXTENSION_DIR", "CLAUDE_PLUGIN_ROOT"}

// referenced returns all environment variable names referenced across the server's fields.
func (s Server) referenced() []string {
	var out []string
	texts := slices.Concat([]string{s.Command, s.URL}, s.Args, slices.Collect(maps.Values(s.Env)), slices.Collect(maps.Values(s.Headers)))
	for _, text := range texts {
		for _, match := range reference.FindAllStringSubmatch(text, -1) {
			if !slices.Contains(folderMarks, match[1]) {
				out = append(out, match[1])
			}
		}
	}
	return out
}

// Grants declares filesystem, network, environment, capability kind, and host request permissions for an extension.
type Grants struct {
	Read     words `yaml:"read"`
	Write    words `yaml:"write"`
	Net      words `yaml:"net"`
	Env      words `yaml:"env"`
	Kinds    words `yaml:"kinds"`
	Requests words `yaml:"requests"`
}

// Reach snapshots the permissions approved by the user at install time, including runtime and bundled MCP servers.
type Reach struct {
	Grants
	Runtime string   `json:"runtime,omitempty"`
	Servers []string `json:"servers,omitempty"`
}

// Code execution runtimes ordered from least to most privileged.
var forms = []string{"", Wasm, Program}

// Covers reports whether r grants at least every permission, runtime privilege level, and MCP server in asked.
func (r Reach) Covers(asked Reach) bool {
	within := func(agreed, asked []string) bool {
		return !slices.ContainsFunc(asked, func(item string) bool { return !slices.Contains(agreed, item) })
	}
	return within(r.Read, asked.Read) && within(r.Write, asked.Write) && within(r.Net, asked.Net) && within(r.Env, asked.Env) &&
		within(r.Kinds, asked.Kinds) && within(r.Requests, asked.Requests) &&
		slices.Index(forms, r.Runtime) >= slices.Index(forms, asked.Runtime) && within(r.Servers, asked.Servers)
}

// Reach computes the full permission footprint requested by m.
func (m *Manifest) Reach() Reach {
	grants := m.Grants
	grants.Env = m.Readable()
	var servers []string
	for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
		server := m.Servers[name]
		if server.URL != "" {
			servers = append(servers, name+" "+server.URL)
			continue
		}
		servers = append(servers, name+" "+strs.Quote(append([]string{server.Command}, server.Args...)...))
	}
	return Reach{Grants: grants, Runtime: m.Runtime, Servers: servers}
}

// Lines formats user-facing permission sentences for filesystem, network, env, and MCP server grants.
func (m *Manifest) Lines() []string {
	var out []string
	add := func(prefix string, items []string) {
		if len(items) > 0 {
			out = append(out, prefix+" "+strings.Join(items, ", ")+".")
		}
	}
	add("Reads", m.Grants.Read)
	add("Writes", m.Grants.Write)
	add("Connects to", m.Grants.Net)
	add("Reads variables", m.Readable())
	var programs, remote []string
	for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
		if m.Servers[name].URL != "" {
			remote = append(remote, name)
		} else {
			programs = append(programs, name)
		}
	}
	if len(programs) > 0 {
		out = append(out, "Runs MCP servers "+strings.Join(programs, ", ")+" as local programs.")
	}
	add("Connects the agent to MCP servers", remote)
	return out
}

// Readable returns all sorted environment variable names declared in grants, needs, optional, settings, and MCP server references.
func (m *Manifest) Readable() []string {
	names := slices.Clone([]string(m.Grants.Env))
	for _, spec := range slices.Concat(m.Needs, m.Optional) {
		names = append(names, spec.Name)
	}
	for _, setting := range m.Settings {
		names = append(names, setting.Env...)
	}
	for _, server := range m.Servers {
		names = append(names, server.referenced()...)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// withheld returns declared env vars to hide from agent shell commands (secret settings, explicit private vars, or all vars when private is true).
func (m *Manifest) withheld(private bool) []string {
	var out []string
	keep := func(said *bool, names ...string) {
		if said != nil && *said || said == nil && private {
			out = append(out, names...)
		}
	}
	for _, spec := range slices.Concat(m.Needs, m.Optional) {
		keep(spec.Private, spec.Name)
	}
	for _, setting := range m.Settings {
		if setting.secret() {
			out = append(out, setting.Env...)
			continue
		}
		keep(setting.Private, setting.Env...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// secret reports whether the setting type represents a secret value.
func (s SettingSpec) secret() bool {
	return s.Type == "secret" || s.Type == "password"
}

// Code reports whether the extension runs executable code (program or wasm).
func (m *Manifest) Code() bool { return m.Runtime == Program || m.Runtime == Wasm }

// words unmarshals either a scalar string or a YAML sequence of strings into a trimmed slice.
type words []string

func (w *words) UnmarshalYAML(node *yaml.Node) error {
	var items []string
	switch node.Kind {
	case yaml.ScalarNode:
		items = []string{node.Value}
	case yaml.SequenceNode:
		if err := node.Decode(&items); err != nil {
			return err
		}
	default:
		return fmt.Errorf("line %d must be text or a list of strings", node.Line)
	}
	*w = nil
	for _, item := range items {
		if item = strings.TrimSpace(item); item != "" {
			*w = append(*w, item)
		}
	}
	return nil
}

// person unmarshals an author string or {name, email, url} object.
type person string

func (p *person) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		*p = person(strings.TrimSpace(node.Value))
		return nil
	}
	var fields struct {
		Name  string `yaml:"name" json:"name"`
		Email string `yaml:"email" json:"email"`
		URL   string `yaml:"url" json:"url"`
	}
	if err := node.Decode(&fields); err != nil {
		return err
	}
	*p = person(joined(fields.Name, fields.Email, fields.URL))
	return nil
}

func (p *person) UnmarshalJSON(data []byte) error {
	var name string
	if json.Unmarshal(data, &name) == nil {
		*p = person(strings.TrimSpace(name))
		return nil
	}
	var fields struct {
		Name  string `json:"name"`
		Email string `json:"email"`
		URL   string `json:"url"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*p = person(joined(fields.Name, fields.Email, fields.URL))
	return nil
}

// joined joins non-empty trimmed strings with commas.
func joined(parts ...string) string {
	var out []string
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return strings.Join(out, ", ")
}

var (
	extensionName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	commandName   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	// Job template slot placeholder name.
	slotName = regexp.MustCompile(`^[a-z_]+$`)
)

// Supported job slot kinds.
var slotKinds = []string{runner.SlotTime, runner.SlotChoice, runner.SlotText, runner.SlotDays}

// ValidName reports whether name is a valid extension identifier not colliding with reserved settings or built-in widget namespaces.
func ValidName(name string) bool {
	return extensionName.MatchString(name) && !slices.Contains(extensionsconfig.Own, name) && name != Itself
}

// ReadManifest loads and validates the extension manifest from dir (native YAML or Agent Plugins JSON).
func ReadManifest(dir string) (*Manifest, error) {
	return readManifest(os.DirFS(dir), dir)
}

// readManifest reads and validates an extension manifest from files.
func readManifest(files fs.FS, dir string) (*Manifest, error) {
	data, err := fs.ReadFile(files, ManifestFile)
	if errors.Is(err, fs.ErrNotExist) {
		return readPortable(files, dir)
	}
	if err != nil {
		return nil, err
	}
	m := &Manifest{}
	if err := yaml.Unmarshal(data, m); err != nil {
		return nil, fmt.Errorf("invalid %s in %s: %w", ManifestFile, dir, err)
	}
	if m.Format > manifestFormat {
		return nil, fmt.Errorf("%s requires a newer icebath: manifest format %d exceeds supported format %d", m.Name, m.Format,
			manifestFormat)
	}
	m.Description = strs.Line(m.Description)
	m.Runtime = strings.ToLower(strings.TrimSpace(m.Runtime))
	if m.Runtime == "" && len(m.Entry) == 1 && strings.HasSuffix(strings.ToLower(m.Entry[0]), ".wasm") {
		m.Runtime = Wasm
	}
	if m.Runtime == "" && len(m.Entry) > 0 {
		m.Runtime = Program
	}
	for i := range m.Commands {
		m.Commands[i].Name = strings.TrimPrefix(strings.TrimSpace(m.Commands[i].Name), "/")
	}
	m.Limits.MemoryMB = cmp.Or(m.Limits.MemoryMB, defaultMemoryMB)
	m.Limits.CallSeconds = cmp.Or(m.Limits.CallSeconds, defaultCallSeconds)
	for _, items := range []*words{&m.Grants.Read, &m.Grants.Write, &m.Grants.Net, &m.Grants.Env, &m.Grants.Kinds, &m.Grants.Requests} {
		slices.Sort(*items)
		*items = slices.Compact(*items)
	}
	m.fill(files)
	return m, m.check()
}

// fill auto-discovers conventional skills, styles, and locales directories when omitted from the manifest.
func (m *Manifest) fill(files fs.FS) {
	if len(m.Skills) == 0 {
		if info, err := fs.Stat(files, "skills"); err == nil && info.IsDir() {
			m.Skills = words{"skills"}
		}
	}
	if len(m.Styles) == 0 {
		if found, err := fs.Glob(files, "styles/*.yaml"); err == nil {
			m.Styles = found
		}
	}
	if len(m.Locales) == 0 {
		if info, err := fs.Stat(files, "locales"); err == nil && info.IsDir() {
			m.Locales = words{"locales"}
		}
	}
}

// check validates manifest fields and returns a user-facing error if invalid.
func (m *Manifest) check() error {
	if !ValidName(m.Name) {
		return fmt.Errorf("invalid extension name %q: use up to 64 lowercase letters, digits, '-', and '_', avoiding reserved extension setting names",
			m.Name)
	}
	switch m.Runtime {
	case "", Program, Wasm:
	default:
		return fmt.Errorf("%s specifies unsupported runtime %q; use program or wasm", m.Name, m.Runtime)
	}
	if m.Code() && len(m.Entry) == 0 {
		return fmt.Errorf("%s specifies runtime %s without an entry command", m.Name, m.Runtime)
	}
	if m.Runtime == Wasm && len(m.Entry) != 1 {
		return fmt.Errorf("%s uses wasm runtime, which requires a single module entry path", m.Name)
	}
	if m.Code() && !local(m.Entry[0]) {
		return fmt.Errorf("%s entry %q must be a relative path inside the extension folder", m.Name, m.Entry[0])
	}
	if m.Limits.MemoryMB < 16 || m.Limits.MemoryMB > 4096 {
		return fmt.Errorf("%s limits.memory_mb is %d; must be between 16 and 4096", m.Name, m.Limits.MemoryMB)
	}
	if m.Limits.CallSeconds < 0 {
		return fmt.Errorf("%s limits.call_seconds is %d; must be 0 or greater", m.Name, m.Limits.CallSeconds)
	}
	for _, dir := range slices.Concat(m.Skills, m.Styles, m.Locales) {
		if !local(dir) {
			return fmt.Errorf("%s path %q must be inside the extension folder", m.Name, dir)
		}
	}
	for _, command := range m.Commands {
		if !commandName.MatchString(command.Name) || strings.TrimSpace(command.Prompt) == "" {
			return fmt.Errorf("%s has invalid command %q: name must use lowercase letters, digits, '-', and '_', and prompt is required",
				m.Name, command.Name)
		}
	}
	for _, job := range m.Jobs {
		if !commandName.MatchString(job.Name) || strings.TrimSpace(job.Schedule) == "" || strings.TrimSpace(job.Prompt) == "" && len(job.Skills) == 0 {
			return fmt.Errorf("%s has invalid job %q: requires a lowercase name, schedule, and prompt or skills", m.Name, job.Name)
		}
		for _, slot := range job.Slots {
			if !slotName.MatchString(slot.Name) || !slices.Contains(slotKinds, cmp.Or(slot.Kind, runner.SlotText)) {
				return fmt.Errorf("%s job %q has invalid slot %q: name must use lowercase letters and '_', and kind must be time, enum, text, or weekdays",
					m.Name, job.Name, slot.Name)
			}
		}
	}
	for _, setting := range m.Settings {
		if !config.Named(setting.Key) || slices.Contains(extensionsconfig.Reserved, setting.Key) {
			return fmt.Errorf("%s has invalid setting key %q: use lowercase letters, digits, '-', and '_', excluding %s", m.Name,
				setting.Key, strs.Or(extensionsconfig.Reserved))
		}
	}
	for _, granted := range m.Grants.Kinds {
		if !config.Named(granted) {
			return fmt.Errorf("%s grants invalid capability kind %q: use lowercase letters, digits, '-', and '_'", m.Name, granted)
		}
	}
	for _, granted := range m.Grants.Requests {
		if !config.Named(granted) {
			return fmt.Errorf("%s grants invalid request %q: use lowercase letters, digits, '-', and '_'", m.Name, granted)
		}
	}
	for _, name := range m.Readable() {
		if !config.EnvName(name) {
			return fmt.Errorf("%s declares invalid environment variable name %q: use letters, digits, and '_', not starting with a digit",
				m.Name, name)
		}
	}
	return nil
}

// local reports whether name is a non-root relative path inside the extension folder.
func local(name string) bool {
	clean := path.Clean(filepath.ToSlash(strings.TrimSpace(name)))
	return clean != "." && filepath.IsLocal(clean)
}

// portable models an Agent Plugins plugin.json manifest.
type portable struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
	Author      person `json:"author"`
	Homepage    string `json:"homepage"`
	Repository  string `json:"repository"`
	License     string `json:"license"`
	Keywords    words  `json:"keywords"`
}

// portableServers models mcp.json / .mcp.json from an Agent Plugins package.
type portableServers struct {
	Servers map[string]struct {
		Server
		Type string `json:"type"`
	} `json:"mcpServers"`
}

// readPortable loads an Agent Plugins manifest along with its commands, skills, and MCP servers.
func readPortable(files fs.FS, dir string) (*Manifest, error) {
	data, err := fs.ReadFile(files, portableFile)
	if errors.Is(err, fs.ErrNotExist) {
		data, err = fs.ReadFile(files, ".claude-plugin/"+portableFile)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s is not an extension: missing %s or %s", dir, ManifestFile, portableFile)
	}
	if err != nil {
		return nil, err
	}
	var doc portable
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("invalid %s in %s: %w", portableFile, dir, err)
	}
	m := &Manifest{Name: doc.Name, Version: doc.Version, Description: strs.Line(doc.Description), Author: doc.Author,
		Homepage: cmp.Or(doc.Homepage, doc.Repository), License: doc.License, Tags: doc.Keywords, Portable: true,
		Limits: Limits{MemoryMB: defaultMemoryMB, CallSeconds: defaultCallSeconds}}
	if found, err := fs.Glob(files, "commands/*.md"); err == nil {
		for _, file := range found {
			body, err := fs.ReadFile(files, file)
			if err != nil {
				continue
			}
			front, prompt := skills.Parse(string(body))
			m.Commands = append(m.Commands, PromptCommand{Name: strings.TrimSuffix(path.Base(file), ".md"), About: front.Description(),
				Prompt: strings.TrimSpace(prompt)})
		}
	}
	for _, name := range []string{"mcp.json", ".mcp.json"} {
		body, err := fs.ReadFile(files, name)
		if err != nil {
			continue
		}
		var servers portableServers
		if err := json.Unmarshal(body, &servers); err != nil {
			return nil, fmt.Errorf("invalid %s in %s: %w", name, dir, err)
		}
		m.Servers = map[string]Server{}
		for server, settings := range servers.Servers {
			if strings.EqualFold(settings.Type, "sse") {
				return nil, fmt.Errorf("MCP server %s in %s uses SSE, which the Agent Plugins format does not support", server, m.Name)
			}
			m.Servers[server] = settings.Server
		}
		break
	}
	m.fill(files)
	return m, m.check()
}

// UnmarshalJSON decodes a string or string array into a trimmed words slice.
func (w *words) UnmarshalJSON(data []byte) error {
	var items []string
	if err := json.Unmarshal(data, &items); err != nil {
		var one string
		if json.Unmarshal(data, &one) != nil {
			return err
		}
		items = []string{one}
	}
	*w = nil
	for _, item := range items {
		if item = strings.TrimSpace(item); item != "" {
			*w = append(*w, item)
		}
	}
	return nil
}
