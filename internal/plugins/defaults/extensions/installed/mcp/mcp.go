// Package mcp registers MCP servers declared in active profile extension manifests.
package mcp

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// folders lists placeholder tokens expanded to the extension directory, and datas those expanded to its data directory.
var (
	folders = []string{"${EXTENSION_DIR}", "$EXTENSION_DIR", "${CLAUDE_PLUGIN_ROOT}", "$CLAUDE_PLUGIN_ROOT", "${PLUGIN_ROOT}"}
	datas   = []string{"${EXTENSION_DATA}", "$EXTENSION_DATA", "${CLAUDE_PLUGIN_DATA}", "${PLUGIN_DATA}"}
)

type servers struct {
	host *extensions.Extensions
}

func Register(registry *mcp.Registry, kinds *extensions.Registry) {
	registry.Register(servers{host: kinds.Host()})
}

// Catalog returns MCP server entries declared by active extensions, resolving relative paths inside extension directories. A server name
// belongs to the first extension, by name, that brings it: a later extension's server of that name is listed with the problem, never in
// its place, so no extension takes over another's server, its sign-in, or its key.
func (s servers) Catalog(cfg *config.Config) []mcp.Entry {
	var out []mcp.Entry
	owners := map[string]string{}
	active := slices.Clone(s.host.Active(cfg))
	slices.SortFunc(active, func(a, b *extensions.Extension) int { return strings.Compare(a.Name, b.Name) })
	for _, e := range active {
		dirs := folder{dir: e.Dir, data: e.DataDir(cfg)}
		for _, name := range slices.Sorted(maps.Keys(e.Manifest.Servers)) {
			if owner, taken := owners[name]; taken {
				out = append(out, mcp.Entry{Name: name, Description: "From " + e.Title() + " extension", Extension: e.Name,
					Problem: fmt.Sprintf("Extension %s already brings an MCP server named %s, so the one from extension %s is left out. "+
						"Remove one of the two extensions in /extensions.", owner, name, e.Name)})
				continue
			}
			owners[name] = e.Name
			// The server's API key variable reads the key the person saves for it under this extension, never the key of the profile's
			// own server or of another extension's.
			server := e.Manifest.Servers[name].Keyed(mcp.ExtensionKeyEnv(name, e.Name))
			launch := mcp.Launch{Type: "stdio", Command: located(dirs.placed(server.Command), e.Dir), Env: dirs.placedAll(server.Env)}
			for _, arg := range server.Args {
				launch.Args = append(launch.Args, located(dirs.placed(arg), e.Dir))
			}
			if server.URL != "" {
				launch = mcp.Launch{Type: "http", URL: dirs.placed(server.URL), Headers: dirs.placedAll(server.Headers)}
			}
			// A local server's working folder is relative to the extension folder unless absolute, and never outside it.
			cwd := dirs.placed(server.Cwd)
			if cwd != "" && !filepath.IsAbs(cwd) {
				if cwd = filepath.Join(e.Dir, filepath.FromSlash(cwd)); !fsx.Below(cwd, e.Dir) {
					cwd = e.Dir
				}
			}
			out = append(out, mcp.Entry{Name: name, Description: "From " + e.Title() + " extension", Source: e.Manifest.Homepage, Launch: launch,
				Auth: signIn(server), Extension: e.Name, Trust: server.Trust, Cwd: cwd,
				Timeout: time.Duration(server.Timeout * float64(time.Second)), Costs: server.Costs, SpendLimit: server.SpendLimit,
				CostUnit: server.CostUnit})
		}
	}
	slices.SortStableFunc(out, func(a, b mcp.Entry) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// signIn converts the sign-in a package declares for its server into the catalog's form: an OAuth sign-in with the client the package
// registered, an API key the person saves, or none. The tokens and keys themselves stay with the MCP host.
func signIn(server extensions.Server) mcp.Auth {
	switch server.SignsIn() {
	case "oauth":
		o := server.OAuth
		block := map[string]any{}
		for key, value := range map[string]string{"client_id": o.ClientID, "client_secret": o.ClientSecret, "client_name": o.ClientName,
			"flow": o.Flow, "client_metadata_url": o.MetadataURL, "token_endpoint_auth_method": o.AuthMethod, "issuer": o.Issuer} {
			if value != "" {
				block[key] = value
			}
		}
		if len(o.Scopes) > 0 {
			block["scope"] = strings.Join(o.Scopes, " ")
		}
		if o.RedirectPort > 0 {
			block["redirect_port"] = o.RedirectPort
		}
		if o.Timeout > 0 {
			block["timeout"] = o.Timeout
		}
		return mcp.Auth{Type: "oauth", Scopes: slices.Clone([]string(o.Scopes)), OAuth: block}
	case "api_key":
		return mcp.Auth{Type: "api_key"}
	}
	return mcp.Auth{Type: "none"}
}

// folder holds the extension and data directories placeholders expand to.
type folder struct{ dir, data string }

// placed expands extension and data directory placeholders in text.
func (f folder) placed(text string) string {
	for _, mark := range folders {
		text = strings.ReplaceAll(text, mark, f.dir)
	}
	for _, mark := range datas {
		text = strings.ReplaceAll(text, mark, f.data)
	}
	return text
}

// placedAll expands extension and data directory placeholders across a map of values.
func (f folder) placedAll(values map[string]string) map[string]string {
	out := maps.Clone(values)
	for key, value := range out {
		out[key] = f.placed(value)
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
