// Package mcp registers MCP servers declared in active profile extension manifests.
package mcp

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// folders lists placeholder tokens expanded to the extension directory.
var folders = []string{"${EXTENSION_DIR}", "$EXTENSION_DIR", "${CLAUDE_PLUGIN_ROOT}", "$CLAUDE_PLUGIN_ROOT"}

type servers struct {
	host *extensions.Extensions
}

func Register(registry *mcp.Registry, kinds *extensions.Registry) {
	registry.Register(servers{host: kinds.Host()})
}

// Catalog returns MCP server entries declared by active extensions, resolving relative paths inside extension directories.
func (s servers) Catalog(cfg *config.Config) []mcp.Entry {
	var out []mcp.Entry
	for _, e := range s.host.Active(cfg) {
		for name, server := range e.Manifest.Servers {
			launch := mcp.Launch{Type: "stdio", Command: located(placed(server.Command, e.Dir), e.Dir), Env: placedAll(server.Env, e.Dir)}
			for _, arg := range server.Args {
				launch.Args = append(launch.Args, located(placed(arg, e.Dir), e.Dir))
			}
			if server.URL != "" {
				launch = mcp.Launch{Type: "http", URL: server.URL, Headers: placedAll(server.Headers, e.Dir)}
			}
			out = append(out, mcp.Entry{Name: name, Description: "From " + e.Title() + " extension", Source: e.Manifest.Homepage, Launch: launch,
				Auth: mcp.Auth{Type: "none"}, Extension: e.Name})
		}
	}
	slices.SortFunc(out, func(a, b mcp.Entry) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// placed expands extension directory placeholders in text.
func placed(text, dir string) string {
	for _, mark := range folders {
		text = strings.ReplaceAll(text, mark, dir)
	}
	return text
}

// placedAll expands extension directory placeholders across a map of values.
func placedAll(values map[string]string, dir string) map[string]string {
	out := maps.Clone(values)
	for key, value := range out {
		out[key] = placed(value, dir)
	}
	return out
}

// located resolves relative paths inside the extension directory, leaving binaries on PATH and flags unchanged.
func located(word, dir string) string {
	if word == "" || filepath.IsAbs(word) || !strings.ContainsAny(word, `./\`) {
		return word
	}
	if full := filepath.Join(dir, filepath.FromSlash(word)); fsx.Below(full, dir) && fsx.Exists(full) {
		return full
	}
	return word
}
