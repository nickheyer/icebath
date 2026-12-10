// Package mcp implements the Model Context Protocol client (stdio, Streamable HTTP, SSE, and OAuth), built-in server, and server catalog.
package mcp

import (
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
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

type Registry struct {
	registrants []Registrant
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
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

var keyChars = regexp.MustCompile(`[^A-Za-z0-9_]`)

// KeyEnv returns the MCP_<NAME>_API_KEY environment variable name for server.
func KeyEnv(server string) string {
	return "MCP_" + strings.Trim(keyChars.ReplaceAllString(strings.ToUpper(server), "_"), "_") + "_API_KEY"
}

type MCP struct {
	Registry
}

func New() *MCP {
	return &MCP{}
}
