// MCP servers the extensions of a profile ship, which connect without being installed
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

// Marks a server's command, arguments, environment and headers may name its extension's folder with: icebath's own, and the variable of the
// Agent Plugins format
var folders = []string{"${EXTENSION_DIR}", "$EXTENSION_DIR", "${CLAUDE_PLUGIN_ROOT}", "$CLAUDE_PLUGIN_ROOT"}

type servers struct {
	host *extensions.Extensions
}

func Register(registry *mcp.Registry, kinds *extensions.Registry) {
	registry.Register(servers{host: kinds.Host()})
}

// Servers the manifests of the extensions of the profile that are on ship, by name, each naming the files of its extension's folder by
// their whole paths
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
			out = append(out, mcp.Entry{Name: name, Description: "From the extension " + e.Title(), Source: e.Manifest.Homepage, Launch: launch,
				Auth: mcp.Auth{Type: "none"}, Extension: e.Name})
		}
	}
	slices.SortFunc(out, func(a, b mcp.Entry) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Text with every mark of the extension's folder written out as the folder
func placed(text, dir string) string {
	for _, mark := range folders {
		text = strings.ReplaceAll(text, mark, dir)
	}
	return text
}

// Values with every mark of the extension's folder written out as the folder
func placedAll(values map[string]string, dir string) map[string]string {
	out := maps.Clone(values)
	for key, value := range out {
		out[key] = placed(value, dir)
	}
	return out
}

// A command or an argument that names a file of the extension's folder by a path from it, such as ./server.js or dist/index.js, as the
// whole path of that file; any other word as it is, so a program on the search path, a flag or a package name stays
func located(word, dir string) string {
	if word == "" || filepath.IsAbs(word) || !strings.ContainsAny(word, `./\`) {
		return word
	}
	if full := filepath.Join(dir, filepath.FromSlash(word)); fsx.Below(full, dir) && fsx.Exists(full) {
		return full
	}
	return word
}
