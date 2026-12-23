// Package mcp implements the Model Context Protocol: the client icebath's agent reaches MCP servers with (stdio, Streamable HTTP, SSE
// and OAuth), the server side icebath answers other programs' MCP clients with (Server, carried by Exchange over a stream of messages
// and by Serving over Streamable HTTP), and the server catalog.
package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Entry describes an MCP server from the bundled catalog, manifest directory, or extension.
type Entry struct {
	Name        string
	Description string
	// Documentation URL.
	Source string
	Launch Launch
	Auth   Auth
	// Hosted connector slug, or empty if none.
	ConnectorSlug string
	Tools         ToolDefaults
	// Initial trust level ("untrusted" prompts before mutating tools, and empty defaults to full trust).
	Trust string
	// Source repository for servers built from source, or nil.
	Install *GitInstall
	// Message displayed during installation.
	PostInstall string
	// Manifest file path, or empty for plugin-registered entries.
	Manifest string
	// Extension name (extension servers connect without explicit installation unless overridden in the profile).
	Extension string
	// Server defaults a package declares, which the profile's own entry for the server replaces: the working directory of a local
	// server, the tool call deadline, per-tool costs with a spend limit over them, and the unit they are counted in.
	Cwd        string
	Timeout    time.Duration
	Costs      map[string]float64
	SpendLimit float64
	CostUnit   string
	// Strict drops the configured headers of a remote server on a redirect to another origin, as the server's package requires.
	Strict bool
	// Unavailable says why the server cannot run on this computer now, such as a desktop application it drives that is missing, too old
	// or not running, and what to do. The server stays set up, and each connection fails with this sentence until it clears.
	Unavailable string
	// Reason installation is unavailable, and whether a newer icebath version is required.
	Problem string
	Future  bool
}

// Launch configures how an MCP server is started or reached.
type Launch struct {
	// stdio or http
	Type    string
	Command string
	Args    []string
	URL     string
	Env     map[string]string
	// HTTP request headers (values support ${NAME} config interpolation).
	Headers map[string]string
}

// Auth configures server authentication.
type Auth struct {
	// none, api_key, or oauth
	Type string
	// Variables prompted at install time for ${NAME} interpolation.
	Env []EnvSpec
	// Third-party OAuth provider name, or "" to use the server's own OAuth.
	Provider string
	Scopes   []string
	// Raw OAuth configuration block.
	OAuth map[string]any
}

// EnvSpec describes an environment variable prompted during server installation.
type EnvSpec struct {
	Name     string
	Prompt   string
	Required bool
	Secret   bool
	Default  string
}

// ToolDefaults specifies default tool enable/exclude lists set at install time.
type ToolDefaults struct {
	Enabled  []string
	Excluded []string
}

// GitInstall describes a source repository cloned at a pinned ref with bootstrap commands.
type GitInstall struct {
	URL       string
	Ref       string
	Bootstrap []string
}

// Registrant supplies MCP catalog entries for a given config profile.
type Registrant interface {
	Catalog(cfg *config.Config) []Entry
}

// Sleeper is implemented by registrants that know of MCP servers installed for a profile that are not set up now, such as those an
// extension brings while it is turned off, cannot load, or icebath runs in safe mode. Their tools are named after them again once they
// are set up, so a name of one is no mistake while it sleeps.
type Sleeper interface {
	Dormant(cfg *config.Config) []string
}

type Registry struct {
	registrants []Registrant
	// Host the registry belongs to.
	host *MCP
}

// Host returns the MCP host the registry belongs to.
func (r *Registry) Host() *MCP {
	return r.host
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Dormant returns the names of the MCP servers installed for cfg's profile that are not set up now, from every Sleeper registrant.
func (r *Registry) Dormant(cfg *config.Config) []string {
	var out []string
	for _, registrant := range r.registrants {
		if sleeper, ok := registrant.(Sleeper); ok {
			for _, name := range sleeper.Dormant(cfg) {
				if !slices.Contains(out, name) {
					out = append(out, name)
				}
			}
		}
	}
	return out
}

// Catalog returns all registered entries, including unavailable ones.
func (r *Registry) Catalog(cfg *config.Config) []Entry {
	var entries []Entry
	for _, registrant := range r.registrants {
		entries = append(entries, registrant.Catalog(cfg)...)
	}
	return entries
}

// Installable returns catalog entries with no Problem, sorted by name.
func (r *Registry) Installable(cfg *config.Config) []Entry {
	entries := slices.DeleteFunc(r.Catalog(cfg), func(e Entry) bool { return e.Problem != "" })
	slices.SortFunc(entries, func(a, b Entry) int { return strings.Compare(a.Name, b.Name) })
	return entries
}

// Entry looks up an installable entry by name, stripping any "official/" prefix.
func (r *Registry) Entry(cfg *config.Config, name string) (Entry, bool) {
	name = strings.TrimPrefix(strings.TrimSpace(name), "official/")
	for _, entry := range r.Installable(cfg) {
		if entry.Name == name {
			return entry, true
		}
	}
	return Entry{}, false
}

// Bundled returns installable entries provided by extensions.
func (r *Registry) Bundled(cfg *config.Config) []Entry {
	return slices.DeleteFunc(r.Installable(cfg), func(e Entry) bool { return e.Extension == "" })
}

var keyChars = lazyRegexp(`[^A-Za-z0-9_]`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// KeyEnv returns the MCP_<NAME>_API_KEY environment variable name for server.
func KeyEnv(server string) string {
	return "MCP_" + strings.Trim(keyChars().ReplaceAllString(strings.ToUpper(server), "_"), "_") + "_API_KEY"
}

// ExtensionKeyEnv returns the variable that holds the API key of the server named server that extension brings, or KeyEnv(server) for a
// server of the profile itself (extension empty). An extension's key is MCP_<NAME>_<DIGEST>_API_KEY, where the 80-bit digest of the
// extension and server names keeps it apart from the profile's own server of that name and from every other extension's: no package can
// choose names that make its server read another's key.
func ExtensionKeyEnv(server, extension string) string {
	if extension == "" {
		return KeyEnv(server)
	}
	sum := sha256.Sum256([]byte(extension + "\x00" + server))
	return KeyEnv(server + "_" + strings.ToUpper(hex.EncodeToString(sum[:10])))
}

// KeyName reports whether name has the form of the variables that hold MCP server API keys (MCP_<NAME>_API_KEY, ignoring case). The
// MCP host sends their values to its servers, and no extension reads one.
func KeyName(name string) bool {
	upper := strings.ToUpper(name)
	return len(upper) > len("MCP__API_KEY") && strings.HasPrefix(upper, "MCP_") && strings.HasSuffix(upper, "_API_KEY")
}

type MCP struct {
	Registry
	// Reports the address the icebath server listens on, nil until Listening ran.
	listening atomic.Pointer[func() string]
}

func New() *MCP {
	m := &MCP{}
	m.Registry.host = m
	return m
}

// Listening hands the host what reports the address the icebath server listens on (host:port), empty while it listens on none. The
// addresses of the server's MCP endpoint are built from it.
func (m *MCP) Listening(at func() string) {
	m.listening.Store(&at)
}

// Address returns the address the icebath server listens on, empty while it listens on none, before Listening ran, and for a nil host
// (the host of a registry made on its own, as a test makes one).
func (m *MCP) Address() string {
	if m == nil {
		return ""
	}
	if at := m.listening.Load(); at != nil && *at != nil {
		return (*at)()
	}
	return ""
}
