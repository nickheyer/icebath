package extensions

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions/apps"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions/manifests"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	// Relative paths to skill directories and locale directories, and the prompt commands.
	Skills   words           `yaml:"skills"`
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
	// Provider sign-ins whose credential icebath attaches to the extension's requests to that provider, without the extension seeing it.
	RequiresAuth words `yaml:"requires_auth"`
	// OAuth clients for third-party APIs that icebath signs in to, stores, and refreshes for the extension.
	OAuth []OAuthClient `yaml:"oauth"`
	// True when loaded from an Agent Plugins plugin.json manifest.
	Portable bool `yaml:"-"`
	// Warnings about parts of the extension folder icebath reads nothing from, shown in the install review and by validation.
	Ignored []string `yaml:"-"`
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
	// Working directory of a local server, relative to the extension folder unless absolute.
	Cwd string `yaml:"cwd" json:"cwd"`
	// Call policy the package asks for: "untrusted" makes every write-capable call ask first, and a package can only narrow access.
	Trust string `yaml:"trust" json:"-"`
	// Call deadline in seconds, per-tool costs, a spend limit over them, and the unit they are counted in.
	Timeout    float64            `yaml:"timeout" json:"-"`
	Costs      map[string]float64 `yaml:"costs" json:"-"`
	SpendLimit float64            `yaml:"spend_limit" json:"-"`
	CostUnit   string             `yaml:"cost_unit" json:"-"`
	// Sign-in a remote server asks the person for: "oauth" (a browser or code sign-in whose tokens icebath keeps), "api_key" (a key the
	// person saves, sent as a bearer token), or empty or "none" for no sign-in. A package never carries the person's token.
	Auth string `yaml:"auth" json:"-"`
	// OAuth client the package registered for its server, used by an "oauth" sign-in instead of registering one with the server.
	OAuth ServerOAuth `yaml:"oauth" json:"-"`
	// Desktop application the server drives, per operating system; what the server needs before it is offered (that application, a
	// lowest version of it, a GPU); and how icebath tells that the application runs. Package apps reads all three.
	App      any `yaml:"app" json:"-"`
	Requires any `yaml:"requires" json:"-"`
	Liveness any `yaml:"liveness" json:"-"`
}

// Declaration returns what server name declares about the application it drives.
func (s Server) Declaration(name string) (apps.Declaration, error) {
	return apps.Parse(name, s.App, s.Requires, s.Liveness)
}

// ServerOAuth is the OAuth client a package declares for its MCP server: what a person would otherwise set as the sign-in settings of
// the server.
type ServerOAuth struct {
	ClientID     string `yaml:"client_id" json:"client_id"`
	ClientSecret string `yaml:"client_secret" json:"client_secret"`
	// Client name shown on the provider's consent page.
	ClientName string `yaml:"client_name" json:"client_name"`
	Scopes     words  `yaml:"scopes" json:"scopes"`
	// "browser" or "device", or empty for a browser sign-in.
	Flow string `yaml:"flow" json:"flow"`
	// Loopback port the registered client's redirect address is fixed to, or 0 for any free port.
	RedirectPort int `yaml:"redirect_port" json:"redirect_port"`
	// Client ID metadata document address used instead of registering a client with the server.
	MetadataURL string `yaml:"client_metadata_url" json:"client_metadata_url"`
	// Token endpoint authentication method, or empty to choose one from whether a secret is set.
	AuthMethod string `yaml:"token_endpoint_auth_method" json:"token_endpoint_auth_method"`
	// Seconds the person has to finish signing in, or 0 for the default.
	Timeout float64 `yaml:"timeout" json:"timeout"`
	// Issuer address of the sign-in server the client is registered with. Without it the sign-in happens only on the site of the server's
	// own url; with it, only at that sign-in server, which the person sees and approves when installing.
	Issuer string `yaml:"issuer" json:"issuer"`
}

// declared reports whether the package set any part of the OAuth client.
func (o ServerOAuth) declared() bool {
	return o.ClientID != "" || o.ClientSecret != "" || o.ClientName != "" || len(o.Scopes) > 0 || o.Flow != "" || o.RedirectPort != 0 ||
		o.MetadataURL != "" || o.AuthMethod != "" || o.Timeout != 0 || o.Issuer != ""
}

// keys returns the MCP API key variables (MCP_<NAME>_API_KEY) the server's fields reference, upper-cased and sorted. Packages name the
// key of their server this way, and the MCP host fills it with the key the person saves for that server under a variable of the
// extension's own: the extension never reads it, and no package reaches the key of the profile's own server or of another extension's.
func (s Server) keys() []string {
	var out []string
	referencePattern := reference()
	for _, text := range s.texts() {
		for _, match := range referencePattern.FindAllStringSubmatch(text, -1) {
			if name := referenceName(match[1]); !hostMark(match[1]) && mcp.KeyName(name) {
				out = append(out, strings.ToUpper(name))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// keyed reports whether the server reads an API key the person saves for it.
func (s Server) keyed() bool {
	return len(s.keys()) > 0
}

// Keyed returns a copy of the server whose MCP API key references read variable instead, the variable the MCP host keeps the key of
// this server in for this extension. Every field the MCP host expands is rewritten, the OAuth client and working folder included, so no
// field of the package reaches the key of another server.
func (s Server) Keyed(variable string) Server {
	swap := func(text string) string {
		return reference().ReplaceAllStringFunc(text, func(found string) string {
			if body := found[2 : len(found)-1]; !hostMark(body) && mcp.KeyName(referenceName(body)) {
				return "${" + variable + "}"
			}
			return found
		})
	}
	out := s
	out.Command, out.URL, out.Cwd, out.Trust, out.CostUnit = swap(s.Command), swap(s.URL), swap(s.Cwd), swap(s.Trust), swap(s.CostUnit)
	out.Args = make([]string, len(s.Args))
	for i, arg := range s.Args {
		out.Args[i] = swap(arg)
	}
	out.Env, out.Headers = maps.Clone(s.Env), maps.Clone(s.Headers)
	for key, value := range out.Env {
		out.Env[key] = swap(value)
	}
	for key, value := range out.Headers {
		out.Headers[key] = swap(value)
	}
	o := &out.OAuth
	o.ClientID, o.ClientSecret, o.ClientName, o.Flow = swap(s.OAuth.ClientID), swap(s.OAuth.ClientSecret), swap(s.OAuth.ClientName),
		swap(s.OAuth.Flow)
	o.MetadataURL, o.AuthMethod, o.Issuer = swap(s.OAuth.MetadataURL), swap(s.OAuth.AuthMethod), swap(s.OAuth.Issuer)
	o.Scopes = nil
	for _, scope := range s.OAuth.Scopes {
		o.Scopes = append(o.Scopes, swap(scope))
	}
	return out
}

// asks returns the sign-in the server asks the person for: the one it declares, or "api_key" when it reads an API key variable.
func (s Server) asks() string {
	if signs := s.SignsIn(); signs != "" || !s.keyed() {
		return signs
	}
	return "api_key"
}

// SignsIn returns the sign-in the server asks the person for, "oauth" or "api_key", or "" when it needs none.
func (s Server) SignsIn() string {
	if s.Auth == "oauth" || s.Auth == "api_key" {
		return s.Auth
	}
	return ""
}

// authProblems says what is wrong with the sign-in a server declares.
func (s Server) authProblems(name string) []string {
	var out []string
	switch s.Auth {
	case "", "none", "oauth", "api_key":
	default:
		out = append(out, fmt.Sprintf("server %s auth must be oauth, api_key, or none, not %q", name, s.Auth))
	}
	if s.SignsIn() != "" && s.URL == "" {
		out = append(out, fmt.Sprintf("server %s asks for a sign-in, which only a server with a url can use", name))
	}
	if s.SignsIn() != "" && slices.ContainsFunc(slices.Collect(maps.Keys(s.Headers)), func(header string) bool {
		return strings.EqualFold(header, "authorization")
	}) {
		out = append(out, fmt.Sprintf("server %s sets an Authorization header and a sign-in, and must keep only one of them", name))
	}
	o := s.OAuth
	if !o.declared() {
		return out
	}
	if s.Auth != "oauth" {
		out = append(out, fmt.Sprintf("server %s declares an oauth client without auth: oauth", name))
	}
	if o.Flow != "" && o.Flow != "browser" && o.Flow != "device" {
		out = append(out, fmt.Sprintf("server %s oauth flow must be browser or device, not %q", name, o.Flow))
	}
	if o.RedirectPort != 0 && (o.RedirectPort < 1024 || o.RedirectPort > 65535) {
		out = append(out, fmt.Sprintf("server %s oauth redirect_port must be a port from 1024 to 65535", name))
	}
	if o.Timeout < 0 {
		out = append(out, fmt.Sprintf("server %s oauth timeout must be positive seconds", name))
	}
	switch o.AuthMethod {
	case "", "none", "client_secret_post", "client_secret_basic":
	default:
		out = append(out, fmt.Sprintf("server %s oauth token_endpoint_auth_method must be none, client_secret_post, or client_secret_basic", name))
	}
	for field, address := range map[string]string{"client_metadata_url": o.MetadataURL, "issuer": o.Issuer} {
		if address == "" {
			continue
		}
		if problem := urlProblem(field, address); problem != "" {
			out = append(out, fmt.Sprintf("server %s oauth %s", name, problem))
		} else if u, _ := url.Parse(address); field == "issuer" && u.RawQuery != "" {
			out = append(out, fmt.Sprintf("server %s oauth issuer must not have a query", name))
		}
	}
	for _, scope := range o.Scopes {
		if strings.ContainsFunc(scope, func(r rune) bool { return r <= ' ' || r == '"' || r == '\\' }) {
			out = append(out, fmt.Sprintf("server %s oauth scope %q must be one word", name, scope))
			break
		}
	}
	return out
}

// policyProblems says what is wrong with a server's call policy and the sign-in it declares.
func (s Server) policyProblems(name string) []string {
	out := s.authProblems(name)
	if keys := s.keys(); len(keys) > 1 {
		out = append(out, fmt.Sprintf("server %s reads the API key variables %s, but a server has one key, which you save for it in /mcp", name,
			strings.Join(keys, ", ")))
	}
	if s.Trust != "" && s.Trust != "full" && s.Trust != "untrusted" {
		out = append(out, fmt.Sprintf("server %s trust must be untrusted or full, not %q", name, s.Trust))
	}
	if s.Timeout < 0 {
		out = append(out, fmt.Sprintf("server %s timeout must be positive seconds", name))
	}
	for tool, cost := range s.Costs {
		if cost < 0 || strings.TrimSpace(tool) == "" {
			out = append(out, fmt.Sprintf("server %s costs must map tool names to amounts of 0 or more", name))
			break
		}
	}
	if s.SpendLimit < 0 {
		out = append(out, fmt.Sprintf("server %s spend_limit must be 0 or more", name))
	}
	if s.SpendLimit > 0 && len(s.Costs) == 0 {
		out = append(out, fmt.Sprintf("server %s sets spend_limit without costs to count against it", name))
	}
	if problem := s.cwdProblem(name); problem != "" {
		out = append(out, problem)
	}
	if _, err := s.Declaration(name); err != nil {
		out = append(out, err.Error())
	}
	for _, key := range slices.Sorted(maps.Keys(s.Env)) {
		if slices.ContainsFunc(ownEnv, func(own string) bool { return strings.EqualFold(own, key) }) {
			out = append(out, fmt.Sprintf("server %s sets %s in env, which icebath sets to the package's own folder", name, key))
		}
	}
	return out
}

// ownEnv are the variables icebath gives every local server an extension brings: the extension folder and its data folder.
var ownEnv = []string{"PLUGIN_ROOT", "PLUGIN_DATA"}

// cwdProblem says what is wrong with the working folder a server names. It must be the extension folder, its data folder, or a folder
// inside either, written relative to the extension folder or starting with ${PLUGIN_ROOT} or ${PLUGIN_DATA}, and it names no other variable.
func (s Server) cwdProblem(name string) string {
	cwd := strings.TrimSpace(s.Cwd)
	if cwd == "" {
		return ""
	}
	// Stand-ins for the two folders that no written path can spell, since a path never holds a NUL byte.
	const root, data = "/\x00extension", "/\x00data"
	placed := path.Clean(filepath.ToSlash(Placed(cwd, root, data)))
	within := func(base string) bool { return placed == base || strings.HasPrefix(placed, base+"/") }
	switch {
	case strings.ContainsRune(cwd, 0):
		return fmt.Sprintf("server %s cwd must not hold a NUL character", name)
	case strings.Contains(placed, "$"):
		return fmt.Sprintf("server %s cwd %q names a variable, and only ${PLUGIN_ROOT} and ${PLUGIN_DATA} may start it", name, cwd)
	case path.IsAbs(placed) && !within(root) && !within(data), !path.IsAbs(placed) && placed != "." && !filepath.IsLocal(placed):
		return fmt.Sprintf("server %s cwd %q must be the extension folder, its data folder, or a folder inside either", name, cwd)
	}
	return ""
}

// Pattern matching ${...} variable references in MCP server configuration, every one the MCP host expands: its body is read by
// referenceName the way the host reads it, so no spelling the host fills escapes the checks made here.
var reference = lazyRegexp(`\$\{([^}]+)\}`)

// referenceName returns the variable a reference body names as the MCP host reads it: without surrounding space or an env: prefix.
func referenceName(body string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(body), "env:"))
}

// hostMarks are the references the MCP host fills from the session itself rather than from a variable.
var hostMarks = []string{"userHome", "workspaceFolder", "workspaceFolderBasename", "pathSeparator", "/"}

// hostMark reports whether a reference body names one of hostMarks.
func hostMark(body string) bool {
	return slices.Contains(hostMarks, strings.TrimSpace(body))
}

// Folder variables a package names its own folders with: dirMarks stand for the extension folder and dataMarks for its data folder.
var (
	dirMarks  = []string{"EXTENSION_DIR", "CLAUDE_PLUGIN_ROOT", "PLUGIN_ROOT"}
	dataMarks = []string{"EXTENSION_DATA", "PLUGIN_DATA", "CLAUDE_PLUGIN_DATA"}
)

// folderWord matches a ${...} reference, read like reference, or a bare $NAME word.
var folderWord = lazyRegexp(`\$\{([^}]+)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// Placed returns text with the folder variables replaced: the dirMarks by dir and the dataMarks by data, each written as ${NAME},
// ${env:NAME} or $NAME. Every other reference is left for the MCP host.
func Placed(text, dir, data string) string {
	return folderWord().ReplaceAllStringFunc(text, func(found string) string {
		name := strings.TrimPrefix(found, "$")
		if strings.HasPrefix(found, "${") {
			name = referenceName(found[2 : len(found)-1])
		}
		switch {
		case slices.Contains(dirMarks, name):
			return dir
		case slices.Contains(dataMarks, name):
			return data
		}
		return found
	})
}

// texts returns every field of the server the MCP host expands ${NAME} references in.
func (s Server) texts() []string {
	return slices.Concat([]string{s.Command, s.URL, s.Cwd, s.Trust, s.CostUnit, s.OAuth.ClientID, s.OAuth.ClientSecret, s.OAuth.ClientName,
		s.OAuth.Flow, s.OAuth.MetadataURL, s.OAuth.AuthMethod, s.OAuth.Issuer}, []string(s.OAuth.Scopes), s.Args, slices.Collect(maps.Values(s.Env)),
		slices.Collect(maps.Values(s.Headers)))
}

// referenced returns the environment variable names referenced across the server's fields, leaving out the folder variables, the
// references the MCP host fills from the session, and the server's API key variable, which the MCP host fills and the extension never
// reads.
func (s Server) referenced() []string {
	var out []string
	referencePattern := reference()
	for _, text := range s.texts() {
		for _, match := range referencePattern.FindAllStringSubmatch(text, -1) {
			if name := referenceName(match[1]); !hostMark(match[1]) && !slices.Contains(dirMarks, name) && !slices.Contains(dataMarks, name) &&
				!mcp.KeyName(name) {
				out = append(out, name)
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
	// Provider sign-ins the extension uses, and one line per OAuth client naming its sign-in host, token host, API hosts, and scopes.
	Auth  []string `json:"auth,omitempty"`
	OAuth []string `json:"oauth,omitempty"`
	// MCP servers whose write-capable calls ask first (trust: untrusted), so an update that drops the mark asks for consent again.
	Gated []string `json:"gated,omitempty"`
}

// Code execution runtimes ordered from least to most privileged.
var forms = []string{"", Wasm, Program}

// Covers reports whether r grants at least every permission, runtime privilege level, and MCP server in asked.
func (r Reach) Covers(asked Reach) bool {
	within := func(agreed, asked []string) bool {
		return !slices.ContainsFunc(asked, func(item string) bool { return !slices.Contains(agreed, item) })
	}
	// A server the person agreed to as gated stays gated while it is still brought: losing the mark lets its writes run unasked.
	ungated := slices.ContainsFunc(r.Gated, func(name string) bool {
		brought := slices.ContainsFunc(asked.Servers, func(line string) bool { return strings.HasPrefix(line, name+" ") })
		return brought && !slices.Contains(asked.Gated, name)
	})
	return within(r.Read, asked.Read) && within(r.Write, asked.Write) && within(r.Net, asked.Net) && within(r.Env, asked.Env) &&
		within(r.Kinds, asked.Kinds) && within(r.Requests, asked.Requests) &&
		slices.Index(forms, r.Runtime) >= slices.Index(forms, asked.Runtime) && within(r.Servers, asked.Servers) && within(r.Auth, asked.Auth) &&
		within(r.OAuth, asked.OAuth) && !ungated
}

// Reach computes the full permission footprint requested by m.
func (m *Manifest) Reach() Reach {
	grants := m.Grants
	grants.Env = m.Readable()
	var servers, gated []string
	for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
		server := m.Servers[name]
		line := name + " " + server.URL
		if server.URL == "" {
			line = name + " " + strs.Quote(append([]string{server.Command}, server.Args...)...)
		}
		// The sign-in, and the sign-in server a declared OAuth client belongs to, are part of what the person agreed to, so an update that
		// starts asking for one or moves it asks for consent again.
		if asks := server.asks(); asks != "" {
			line += " sign-in " + asks
		}
		if server.OAuth.Issuer != "" {
			line += " at " + server.OAuth.Issuer
		}
		servers = append(servers, line)
		if server.Trust == "untrusted" {
			gated = append(gated, name)
		}
	}
	return Reach{Grants: grants, Runtime: m.Runtime, Servers: servers, Auth: slices.Clone([]string(m.RequiresAuth)), OAuth: m.oauthSurface(),
		Gated: gated}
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
	var programs, remote, oauth, keyed, elsewhere, gated []string
	for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
		server := m.Servers[name]
		if server.Trust == "untrusted" {
			gated = append(gated, name)
		}
		if server.URL != "" {
			remote = append(remote, name)
		} else {
			programs = append(programs, name)
		}
		switch server.asks() {
		case "oauth":
			oauth = append(oauth, name)
		case "api_key":
			keyed = append(keyed, name)
		}
		if issuer := server.OAuth.Issuer; issuer != "" {
			host := issuer
			if u, err := url.Parse(issuer); err == nil && u.Host != "" {
				host = u.Host
			}
			elsewhere = append(elsewhere, "Sends your sign-in for MCP server "+name+" to "+host+", the sign-in server of the OAuth client the "+
				"extension registered for it.")
		}
	}
	if len(programs) > 0 {
		out = append(out, "Runs MCP servers "+strings.Join(programs, ", ")+" as local programs.")
	}
	add("Connects the agent to MCP servers", remote)
	if len(gated) > 0 {
		out = append(out, "Asks you before each call of MCP servers "+strings.Join(gated, ", ")+" that can change something.")
	}
	if len(oauth) > 0 {
		out = append(out, "Asks you to sign in to MCP servers "+strings.Join(oauth, ", ")+" with /mcp-servers sign-in or in /mcp: icebath keeps "+
			"the sign-in for this profile, and the extension never receives it.")
	}
	out = append(out, elsewhere...)
	if len(keyed) > 0 {
		out = append(out, "Asks for an API key for MCP servers "+strings.Join(keyed, ", ")+", which you save in /mcp: icebath keeps the key "+
			"for this profile, and the extension never receives it.")
	}
	if len(m.RequiresAuth) > 0 {
		out = append(out, "Uses your sign-in for "+strings.Join(m.RequiresAuth, ", ")+": icebath sends the requests, and the extension never "+
			"receives the token.")
	}
	for _, client := range m.OAuth {
		out = append(out, "Signs in to "+client.ID+" at "+client.idpHosts()+" for "+strings.Join(client.Hosts, ", ")+" with /extensions signin "+
			m.Name+":"+client.ID+": icebath stores and refreshes the token, and the extension never receives it.")
	}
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
	extensionName = lazyRegexp(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	commandName   = lazyRegexp(`^[a-z0-9][a-z0-9_-]*$`)
	// Job template slot placeholder name.
	slotName = lazyRegexp(`^[a-z_]+$`)
)

// Supported job slot kinds.
var slotKinds = []string{runner.SlotTime, runner.SlotChoice, runner.SlotText, runner.SlotDays}

// ValidName reports whether name is a valid extension identifier not colliding with reserved settings or built-in widget namespaces.
func ValidName(name string) bool {
	return extensionName().MatchString(name) && !slices.Contains(extensionsconfig.Own, name) && name != Itself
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
	var top map[string]any
	if yaml.Unmarshal(data, &top) == nil {
		if _, named := top[manifests.StylesKey]; named {
			m.Ignored = append(m.Ignored, manifests.NoStyles)
		}
	}
	m.fill(files)
	return m, m.check()
}

// fill auto-discovers conventional skills and locales directories when omitted from the manifest, and notes a styles folder of style
// files, which icebath reads nothing from.
func (m *Manifest) fill(files fs.FS) {
	if len(m.Skills) == 0 {
		if info, err := fs.Stat(files, "skills"); err == nil && info.IsDir() {
			m.Skills = words{"skills"}
		}
	}
	found, err := fs.Glob(files, manifests.StylesKey+"/*.yaml")
	if err == nil && len(found) > 0 && !slices.Contains(m.Ignored, manifests.NoStyles) {
		m.Ignored = append(m.Ignored, manifests.NoStyles)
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
	for _, dir := range slices.Concat(m.Skills, m.Locales) {
		if !local(dir) {
			return fmt.Errorf("%s path %q must be inside the extension folder", m.Name, dir)
		}
	}
	commandPattern := commandName()
	for _, command := range m.Commands {
		if !commandPattern.MatchString(command.Name) || strings.TrimSpace(command.Prompt) == "" {
			return fmt.Errorf("%s has invalid command %q: name must use lowercase letters, digits, '-', and '_', and prompt is required",
				m.Name, command.Name)
		}
	}
	slotPattern := slotName()
	for _, job := range m.Jobs {
		if !commandPattern.MatchString(job.Name) || strings.TrimSpace(job.Schedule) == "" || strings.TrimSpace(job.Prompt) == "" && len(job.Skills) == 0 {
			return fmt.Errorf("%s has invalid job %q: requires a lowercase name, schedule, and prompt or skills", m.Name, job.Name)
		}
		for _, slot := range job.Slots {
			if !slotPattern.MatchString(slot.Name) || !slices.Contains(slotKinds, cmp.Or(slot.Kind, runner.SlotText)) {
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
	for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
		if problems := m.Servers[name].policyProblems(name); len(problems) > 0 {
			return fmt.Errorf("%s has an invalid MCP server policy: %s", m.Name, strings.Join(problems, "; "))
		}
	}
	if problems := m.oauthProblems(); len(problems) > 0 {
		return fmt.Errorf("%s has an invalid oauth block: %s", m.Name, strings.Join(problems, "; "))
	}
	for _, name := range m.RequiresAuth {
		if !config.Named(name) {
			return fmt.Errorf("%s lists invalid sign-in %q under requires_auth: use a provider name of lowercase letters, digits, '-', and '_'",
				m.Name, name)
		}
	}
	for _, name := range m.Readable() {
		if !config.EnvName(name) {
			return fmt.Errorf("%s declares invalid environment variable name %q: use letters, digits, and '_', not starting with a digit",
				m.Name, name)
		}
		// A server's key reference is filled by the MCP host and left out of Readable, so a key name left here is one the extension itself
		// would read.
		if mcp.KeyName(name) {
			return fmt.Errorf("%s reads variable %s, which holds the API key of an MCP server: icebath sends MCP keys only to their own "+
				"servers and never lets an extension read one", m.Name, name)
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
	Name        string                     `json:"name"`
	Version     string                     `json:"version"`
	Description string                     `json:"description"`
	Author      person                     `json:"author"`
	Homepage    string                     `json:"homepage"`
	Repository  string                     `json:"repository"`
	License     string                     `json:"license"`
	Keywords    words                      `json:"keywords"`
	Extensions  map[string]json.RawMessage `json:"extensions"`
}

var portableVendors = []string{"icebath", "com.nousresearch.hermes"}

// portableSetting is one entry of a vendor namespace's config_schema: a setting the package reads, by key.
type portableSetting struct {
	Type        string `json:"type"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Default     any    `json:"default"`
	Env         words  `json:"env"`
}

// portableKinds maps config_schema value types to setting types; object values have no setting form and are left out.
var portableKinds = sync.OnceValue(func() map[string]string {
	return map[string]string{"str": "text", "string": "text", "int": "number", "integer": "number", "float": "decimal",
		"number": "decimal", "bool": "toggle", "boolean": "toggle", "list": "list", "array": "list", "secret": "secret"}
})

// setting converts a config_schema entry into a setting spec, or false when its type has no setting form.
func (p portableSetting) setting(key string) (SettingSpec, bool) {
	kind, ok := portableKinds()[strings.ToLower(cmp.Or(strings.TrimSpace(p.Type), "string"))]
	if !ok {
		return SettingSpec{}, false
	}
	spec := SettingSpec{Key: key, Title: strings.TrimSpace(p.Title), About: strings.TrimSpace(p.Description), Type: kind, Env: p.Env}
	if p.Default != nil {
		if err := spec.Default.Encode(p.Default); err != nil {
			return SettingSpec{}, false
		}
	}
	return spec, true
}

// portablePolicies models the servers and settings a vendor namespace configures in a portable manifest.
type portablePolicies struct {
	// Settings the package reads, by key.
	ConfigSchema map[string]portableSetting `json:"config_schema"`
	Servers      map[string]struct {
		Trust      string             `json:"trust"`
		Timeout    float64            `json:"timeout"`
		Costs      map[string]float64 `json:"costs"`
		SpendLimit float64            `json:"spend_limit"`
		CostUnit   string             `json:"cost_unit"`
		// Sign-in the server asks for and the OAuth client the package registered, read from icebath's own namespace only.
		Auth  string      `json:"auth"`
		OAuth ServerOAuth `json:"oauth"`
		// Application the server drives, what it requires, and how its running application is found.
		App      any `json:"app"`
		Requires any `json:"requires"`
		Liveness any `json:"liveness"`
	} `json:"servers"`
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
	for _, vendor := range portableVendors {
		raw, ok := doc.Extensions[vendor]
		if !ok {
			continue
		}
		var policies portablePolicies
		if err := json.Unmarshal(raw, &policies); err != nil {
			return nil, fmt.Errorf("invalid extensions.%s in %s: %w", vendor, portableFile, err)
		}
		for name, policy := range policies.Servers {
			server, ok := m.Servers[name]
			if !ok {
				return nil, fmt.Errorf("extensions.%s in %s configures server %s, which mcp.json does not declare", vendor,
					portableFile, name)
			}
			// A value mcp.json or an earlier namespace sets stays. A package can only narrow access either way: full is the default call
			// policy, so trust can only ask for more prompting than a server would get without it.
			server.Trust, server.Timeout, server.SpendLimit, server.CostUnit = cmp.Or(server.Trust, policy.Trust), cmp.Or(server.Timeout,
				policy.Timeout), cmp.Or(server.SpendLimit, policy.SpendLimit), cmp.Or(server.CostUnit, policy.CostUnit)
			if server.Costs == nil {
				server.Costs = policy.Costs
			}
			// A sign-in is icebath's own declaration: another vendor's namespace has no such key, so it never decides one.
			if vendor == portableVendors[0] {
				server.Auth, server.OAuth = policy.Auth, policy.OAuth
			}
			if server.App == nil {
				server.App = policy.App
			}
			if server.Requires == nil {
				server.Requires = policy.Requires
			}
			if server.Liveness == nil {
				server.Liveness = policy.Liveness
			}
			m.Servers[name] = server
		}
		// A setting key the first namespace declares keeps that declaration. A schema entry never blocks the package: one whose key is not
		// a setting name, or that names a setting the package already declares, is left out.
		for _, key := range slices.Sorted(maps.Keys(policies.ConfigSchema)) {
			if !config.Named(key) || slices.Contains(extensionsconfig.Reserved, key) ||
				slices.ContainsFunc(m.Settings, func(spec SettingSpec) bool { return spec.Key == key }) {
				continue
			}
			if spec, ok := policies.ConfigSchema[key].setting(key); ok {
				m.Settings = append(m.Settings, spec)
			}
		}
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
