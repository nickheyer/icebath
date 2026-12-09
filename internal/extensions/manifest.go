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

// Files an extension's folder is read from: icebath's own manifest, then one of the Agent Plugins format
const (
	ManifestFile = "extension.yaml"
	portableFile = "plugin.json"
)

// Forms an extension's code takes
const (
	// A program of the extension's folder that speaks the protocol on its standard input and output
	Program = "program"
	// A WebAssembly module of the extension's folder, run inside icebath with no access but what its grants allow
	Wasm = "wasm"
)

// Highest format of the manifest this build reads
const manifestFormat = 1

// Memory and longest call a module gets when its limits set none
const (
	defaultMemoryMB    = 256
	defaultCallSeconds = 120
)

// What an extension's folder says of it
type Manifest struct {
	// Format of the manifest, the first when unset
	Format      int    `yaml:"format"`
	Name        string `yaml:"name"`
	Title       string `yaml:"title"`
	Version     string `yaml:"version"`
	Description string `yaml:"description"`
	Author      person `yaml:"author"`
	Homepage    string `yaml:"homepage"`
	License     string `yaml:"license"`
	Tags        words  `yaml:"tags"`
	// Version of icebath it needs at least, empty for any
	Icebath string `yaml:"icebath"`
	// Extensions it works with, by name, which are said but not enforced
	Works words `yaml:"works"`
	// Form of its code and what starts it, none for an extension of files alone
	Runtime string `yaml:"runtime"`
	Entry   words  `yaml:"entry"`
	// Variables it can't run without, and those it reads when they are set
	Needs    []EnvSpec `yaml:"needs"`
	Optional []EnvSpec `yaml:"optional"`
	// Settings it declares, kept under extensions.<name>
	Settings []SettingSpec `yaml:"settings"`
	// Folders of skills, files of color themes, slash commands that send a prompt, and folders of language packs laid out as a profile's
	// own catalogs, all of its folder
	Skills   words           `yaml:"skills"`
	Styles   words           `yaml:"styles"`
	Commands []PromptCommand `yaml:"commands"`
	Locales  words           `yaml:"locales"`
	// Scheduled jobs it offers to start from among the blueprints of Jobs, a person filling in their slots
	Jobs []JobSpec `yaml:"jobs"`
	// MCP servers it ships, by name
	Servers map[string]Server `yaml:"servers"`
	Grants  Grants            `yaml:"grants"`
	Limits  Limits            `yaml:"limits"`
	// What it says it adds, shown before it is installed
	Adds Adds `yaml:"adds"`
	// Read from a manifest of the Agent Plugins format
	Portable bool `yaml:"-"`
}

// Memory a module may use and the longest one call may run
type Limits struct {
	MemoryMB    int `yaml:"memory_mb"`
	CallSeconds int `yaml:"call_seconds"`
}

// Tools and hooks an extension says it adds before its code ran
type Adds struct {
	Tools words `yaml:"tools"`
	Hooks words `yaml:"hooks"`
}

// One variable an extension reads: its name alone, or with what it is and where to get it
type EnvSpec struct {
	Name   string `yaml:"name"`
	About  string `yaml:"about"`
	URL    string `yaml:"url"`
	Secret *bool  `yaml:"secret"`
	// Whether no command the agent runs gets the variable and no passthrough list gives it: as the manifest says, otherwise as the kinds
	// the extension brings say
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

// Whether the variable holds a secret: as the manifest says, otherwise as its name says
func (e EnvSpec) Hidden() bool {
	if e.Secret != nil {
		return *e.Secret
	}
	return config.Credential(e.Name)
}

// One setting an extension declares
type SettingSpec struct {
	Key   string `yaml:"key"`
	Title string `yaml:"title"`
	About string `yaml:"about"`
	Help  string `yaml:"help"`
	// toggle, number, decimal, list, duration, secret or text
	Type    string    `yaml:"type"`
	Default yaml.Node `yaml:"default"`
	Options []choice  `yaml:"options"`
	Env     words     `yaml:"env"`
	// How a list written as one text splits into its items, by a word of config.SplitNames: words, the default, at commas and spaces;
	// names at commas and new lines; lines, one item for each. Or arguments, as a shell splits a command line
	Split string `yaml:"split"`
	// Whether no command the agent runs gets the variables the setting reads and no passthrough list gives them: as the manifest says,
	// otherwise as the kinds the extension brings say. Those of a secret setting never reach a command
	Private *bool `yaml:"private"`
}

// One value a setting may take: the value alone, or with its title and what it means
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

// Slash command of an extension of files: the text of its prompt, $ARGUMENTS standing for what follows the command
type PromptCommand struct {
	Name   string `yaml:"name"`
	About  string `yaml:"about"`
	Prompt string `yaml:"prompt"`
}

// Blueprint of a scheduled job an extension offers: what a user knows it by, the heading it is listed under, its schedule and prompt with
// the slots in braces, where it delivers when the user picks nothing else and the skills it loads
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

// One value a user fills in a job an extension offers, named in braces in its schedule or prompt
type SlotSpec struct {
	Name string `yaml:"name"`
	// time, enum, text or weekdays, text when not given
	Kind    string `yaml:"kind"`
	Label   string `yaml:"label"`
	Default string `yaml:"default"`
	Help    string `yaml:"help"`
	Options words  `yaml:"options"`
	// It may be left empty, and only its options are taken
	Optional bool `yaml:"optional"`
	Strict   bool `yaml:"strict"`
}

// MCP server an extension ships
type Server struct {
	Command string            `yaml:"command" json:"command"`
	Args    []string          `yaml:"args" json:"args"`
	Env     map[string]string `yaml:"env" json:"env"`
	URL     string            `yaml:"url" json:"url"`
	Headers map[string]string `yaml:"headers" json:"headers"`
}

// Reference to a variable in a value of a server, ${NAME} or ${env:NAME}, which the settings the server is kept in read from the profile's
// environment
var reference = regexp.MustCompile(`\$\{\s*(?:env:\s*)?([A-Za-z_][A-Za-z0-9_]*)\s*\}`)

// Marks of the extension's folder a server may name, written out as the folder before the server is kept, so no variable
var folderMarks = []string{"EXTENSION_DIR", "CLAUDE_PLUGIN_ROOT"}

// Variables the server's command, arguments, address, environment and headers name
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

// What an extension may reach through icebath: files, hosts and variables, the kinds of registration of trust its code brings, each by the
// word its kind is granted by, such as memory, and the requests its code makes that features of icebath answer, each by the word its
// answer is granted by, such as tools, messages or questions
type Grants struct {
	Read     words `yaml:"read"`
	Write    words `yaml:"write"`
	Net      words `yaml:"net"`
	Env      words `yaml:"env"`
	Kinds    words `yaml:"kinds"`
	Requests words `yaml:"requests"`
}

// What the user agrees to an extension reaching as it installs, kept in its record: its grants with every variable it may read in place
// of those they name, the form its code runs in, and how each MCP server it ships starts or where it is
type Reach struct {
	Grants
	Runtime string   `json:"runtime,omitempty"`
	Servers []string `json:"servers,omitempty"`
}

// Forms of code by how far they reach: none, a module sealed inside icebath, a program with the user's access to this computer
var forms = []string{"", Wasm, Program}

// Whether what was agreed to covers all the reach asks for: every file, host and variable, every kind of trust and request, a form of code
// that reaches no further, and MCP servers each started or found as before
func (r Reach) Covers(asked Reach) bool {
	within := func(agreed, asked []string) bool {
		return !slices.ContainsFunc(asked, func(item string) bool { return !slices.Contains(agreed, item) })
	}
	return within(r.Read, asked.Read) && within(r.Write, asked.Write) && within(r.Net, asked.Net) && within(r.Env, asked.Env) &&
		within(r.Kinds, asked.Kinds) && within(r.Requests, asked.Requests) &&
		slices.Index(forms, r.Runtime) >= slices.Index(forms, asked.Runtime) && within(r.Servers, asked.Servers)
}

// What the extension reaches, as the user agrees to it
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

// What the extension may do, one line each in a user's words: the files, hosts and variables its grants name, and the MCP servers it
// ships. What its kinds of trust and its requests may do is said by the host, which knows them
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
	add("Reads the variables", m.Readable())
	var programs, remote []string
	for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
		if m.Servers[name].URL != "" {
			remote = append(remote, name)
		} else {
			programs = append(programs, name)
		}
	}
	if len(programs) > 0 {
		out = append(out, "Runs the MCP servers "+strings.Join(programs, ", ")+" as programs on this computer.")
	}
	add("Connects the agent to the MCP servers", remote)
	return out
}

// Variables the extension may read: those its grants name, those it needs or reads when set, those its settings read, and those its MCP
// servers name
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

// Variables the extension declares as its own that no command the agent runs gets: each one it needs, reads when it is set or has a
// setting read whose declaration keeps it, or that private keeps where the declaration says nothing, private being whether the extension
// brings a kind whose variables are icebath's alone, and those of each secret setting whatever it says. Those its grants and its MCP
// servers name are the user's, so none of them is kept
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

// Whether the setting holds a secret, which its type says
func (s SettingSpec) secret() bool {
	return s.Type == "secret" || s.Type == "password"
}

// Whether the extension runs code of its own
func (m *Manifest) Code() bool { return m.Runtime == Program || m.Runtime == Wasm }

// Text of one word or of a list of words, each trimmed, empty ones left out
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
		return fmt.Errorf("line %d holds neither text nor a list of text", node.Line)
	}
	*w = nil
	for _, item := range items {
		if item = strings.TrimSpace(item); item != "" {
			*w = append(*w, item)
		}
	}
	return nil
}

// Who made an extension: a name, or a name with an email and an address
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

// Parts that are set, joined by commas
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
	// Name of a slot of a job, as its schedule and prompt name it in braces
	slotName = regexp.MustCompile(`^[a-z_]+$`)
)

// Kinds a slot of a job may be
var slotKinds = []string{runner.SlotTime, runner.SlotChoice, runner.SlotText, runner.SlotDays}

// Name an extension can have: lower case letters, digits, dashes and underscores, 64 at most, none of the area's own settings, nor the name
// the widgets of icebath's own are listed under
func ValidName(name string) bool {
	return extensionName.MatchString(name) && !slices.Contains(extensionsconfig.Own, name) && name != Itself
}

// Reads the manifest of an extension's folder, its own or one of the Agent Plugins format
func ReadManifest(dir string) (*Manifest, error) {
	return readManifest(os.DirFS(dir), dir)
}

// Reads the manifest of an extension's folder through the files of the folder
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
		return nil, fmt.Errorf("%s of %s is not a manifest icebath can read: %w", ManifestFile, dir, err)
	}
	if m.Format > manifestFormat {
		return nil, fmt.Errorf("%s needs a newer icebath. Its manifest uses format %d and this icebath supports up to %d.", m.Name, m.Format,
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

// Folders and files an extension has by convention when its manifest names none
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

// What is wrong with the manifest, nil when it can be loaded
func (m *Manifest) check() error {
	if !ValidName(m.Name) {
		return fmt.Errorf("The name %q can't be used. Use up to 64 lower case letters, digits, - and _, and avoid extension setting names.",
			m.Name)
	}
	switch m.Runtime {
	case "", Program, Wasm:
	default:
		return fmt.Errorf("%s runs as %q. icebath runs extensions as a program or a wasm module.", m.Name, m.Runtime)
	}
	if m.Code() && len(m.Entry) == 0 {
		return fmt.Errorf("%s runs as %s but has no entry naming what starts it.", m.Name, m.Runtime)
	}
	if m.Runtime == Wasm && len(m.Entry) != 1 {
		return fmt.Errorf("%s runs as wasm, which takes one entry: the module file inside its folder.", m.Name)
	}
	if m.Code() && !local(m.Entry[0]) {
		return fmt.Errorf("%s names %q as its entry, which must be a file inside its folder.", m.Name, m.Entry[0])
	}
	if m.Limits.MemoryMB < 16 || m.Limits.MemoryMB > 4096 {
		return fmt.Errorf("%s sets limits.memory_mb to %d. It must be from 16 to 4096.", m.Name, m.Limits.MemoryMB)
	}
	if m.Limits.CallSeconds < 0 {
		return fmt.Errorf("%s sets limits.call_seconds to %d. It must be more than 0.", m.Name, m.Limits.CallSeconds)
	}
	for _, dir := range slices.Concat(m.Skills, m.Styles, m.Locales) {
		if !local(dir) {
			return fmt.Errorf("%s names %q, which must be inside its folder.", m.Name, dir)
		}
	}
	for _, command := range m.Commands {
		if !commandName.MatchString(command.Name) || strings.TrimSpace(command.Prompt) == "" {
			return fmt.Errorf("%s has a command %q that can't be used. Its name needs lower case letters, digits, - and _, and it needs a prompt.",
				m.Name, command.Name)
		}
	}
	for _, job := range m.Jobs {
		if !commandName.MatchString(job.Name) || strings.TrimSpace(job.Schedule) == "" || strings.TrimSpace(job.Prompt) == "" && len(job.Skills) == 0 {
			return fmt.Errorf("%s has a job %q that can't be used. Its name needs lower case letters, digits, - and _, and it needs a schedule "+
				"and a prompt or skills.", m.Name, job.Name)
		}
		for _, slot := range job.Slots {
			if !slotName.MatchString(slot.Name) || !slices.Contains(slotKinds, cmp.Or(slot.Kind, runner.SlotText)) {
				return fmt.Errorf("%s has a job %q with a slot %q that can't be used. Its name needs lower case letters, digits and _, and its "+
					"kind must be time, enum, text or weekdays.", m.Name, job.Name, slot.Name)
			}
		}
	}
	for _, setting := range m.Settings {
		if !config.Named(setting.Key) || slices.Contains(extensionsconfig.Reserved, setting.Key) {
			return fmt.Errorf("%s has a setting named %q. Use lower case letters, digits, - and _, and a name other than %s.", m.Name,
				setting.Key, strs.Or(extensionsconfig.Reserved))
		}
	}
	for _, granted := range m.Grants.Kinds {
		if !config.Named(granted) {
			return fmt.Errorf("%s grants the kind %q, which can't be the name of one. Use lower case letters, digits, - and _.", m.Name, granted)
		}
	}
	for _, granted := range m.Grants.Requests {
		if !config.Named(granted) {
			return fmt.Errorf("%s grants the request %q, which can't be the name of one. Use lower case letters, digits, - and _.", m.Name,
				granted)
		}
	}
	for _, name := range m.Readable() {
		if !config.EnvName(name) {
			return fmt.Errorf("%s names %q as a variable, which can't be the name of one. Use letters, digits and _, not starting with a digit.",
				m.Name, name)
		}
	}
	return nil
}

// Whether a path names something inside the extension's folder
func local(name string) bool {
	clean := path.Clean(filepath.ToSlash(strings.TrimSpace(name)))
	return clean != "." && filepath.IsLocal(clean)
}

// A manifest of the Agent Plugins format: plugin.json at the top or in .claude-plugin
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

// MCP servers of the mcp.json or .mcp.json of an extension of the Agent Plugins format
type portableServers struct {
	Servers map[string]struct {
		Server
		Type string `json:"type"`
	} `json:"mcpServers"`
}

// Reads a manifest of the Agent Plugins format, its skills folder, its commands folder of prompts and the MCP servers of its mcp.json or
// .mcp.json
func readPortable(files fs.FS, dir string) (*Manifest, error) {
	data, err := fs.ReadFile(files, portableFile)
	if errors.Is(err, fs.ErrNotExist) {
		data, err = fs.ReadFile(files, ".claude-plugin/"+portableFile)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s has no %s or %s, so it is not an extension.", dir, ManifestFile, portableFile)
	}
	if err != nil {
		return nil, err
	}
	var doc portable
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s of %s is not JSON icebath can read: %w", portableFile, dir, err)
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
			return nil, fmt.Errorf("%s of %s is not JSON icebath can read: %w", name, dir, err)
		}
		m.Servers = map[string]Server{}
		for server, settings := range servers.Servers {
			if strings.EqualFold(settings.Type, "sse") {
				return nil, fmt.Errorf("The MCP server %s in %s uses SSE, which the Agent Plugins format does not support.", server, m.Name)
			}
			m.Servers[server] = settings.Server
		}
		break
	}
	m.fill(files)
	return m, m.check()
}

// Words of a portable manifest's list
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
