// Package mcp registers MCP servers declared in active profile extension manifests.
package mcp

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/extensions/apps"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type servers struct {
	host *extensions.Extensions
}

func Register(registry *mcp.Registry, kinds *extensions.Registry) {
	registry.Register(servers{host: kinds.Host()})
}

// Dormant returns the names of the MCP servers that extensions installed in cfg's profile bring but that are not set up now: the extension
// is turned off or cannot load, or icebath runs in safe mode. Catalog lists those of the active extensions, which are set up; these come
// back under the same names once their extension is active again.
func (s servers) Dormant(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	safe := extensions.Safe(cfg)
	var out []string
	for _, e := range s.host.Installed(cfg) {
		if e.Manifest == nil || !safe && e.On && e.Problem == "" {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(e.Manifest.Servers)) {
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out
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
		for _, name := range slices.Sorted(maps.Keys(e.Manifest.Servers)) {
			if owner, taken := owners[name]; taken {
				out = append(out, mcp.Entry{Name: name, Description: "From " + e.Title() + " extension", Extension: e.Name,
					Problem: fmt.Sprintf("Extension %s already brings an MCP server named %s, so the one from extension %s is left out. "+
						"Remove one of the two extensions with /extensions remove <extension>.", owner, name, e.Name)})
				continue
			}
			owners[name] = e.Name
			out = append(out, entry(cfg, e, name))
		}
	}
	slices.SortStableFunc(out, func(a, b mcp.Entry) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// entry converts the server name that extension e brings into its catalog entry, or an entry with the problem that keeps it from running.
func entry(cfg *config.Config, e *extensions.Extension, name string) mcp.Entry {
	data := e.DataDir(cfg)
	// The server's API key variable reads the key the person saves for it under this extension, never the key of the profile's own
	// server or of another extension's.
	server := e.Manifest.Servers[name].Keyed(mcp.ExtensionKeyEnv(name, e.Name))
	out := mcp.Entry{Name: name, Description: "From " + e.Title() + " extension", Source: e.Manifest.Homepage, Auth: signIn(server),
		Extension: e.Name, Trust: server.Trust, Timeout: time.Duration(server.Timeout * float64(time.Second)), Costs: server.Costs,
		SpendLimit: server.SpendLimit, CostUnit: server.CostUnit}
	// A server that drives a desktop application is judged now: one whose application is missing, too old or not running stays set
	// up and fails each connection with the sentence that says what to do, and one whose running application names its own loopback
	// address connects there with the token that application wrote.
	var live apps.Endpoint
	if declared, err := e.Manifest.Servers[name].Declaration(name); err == nil && declared.Declared() {
		st := declared.Status()
		out.Unavailable, live = declared.Describe(e.Title(), st), st.Endpoint
	}
	if server.URL != "" {
		out.Launch = mcp.Launch{Type: "http", URL: extensions.Placed(server.URL, e.Dir, data), Headers: placedAll(server.Headers, e.Dir, data)}
		if live.URL != "" {
			out.Launch.URL = live.URL
			// A token that holds a ${...} reference is left out, since the MCP host would expand it with a value of this profile.
			if live.Token != "" && !strings.Contains(live.Token, "${") {
				if out.Launch.Headers == nil {
					out.Launch.Headers = map[string]string{}
				}
				for header := range out.Launch.Headers {
					if strings.EqualFold(header, "authorization") {
						delete(out.Launch.Headers, header)
					}
				}
				out.Launch.Headers["Authorization"] = "Bearer " + live.Token
			}
		}
		// A portable package's remote server drops its headers on a redirect to another origin, as the Agent Plugins format requires.
		out.Strict = e.Manifest.Portable
		return out
	}
	env := placedAll(server.Env, e.Dir, data)
	if env == nil {
		env = map[string]string{}
	}
	env["PLUGIN_ROOT"], env["PLUGIN_DATA"] = e.Dir, data
	out.Launch = mcp.Launch{Type: "stdio", Command: located(extensions.Placed(server.Command, e.Dir, data), e.Dir), Env: env}
	for _, arg := range server.Args {
		out.Launch.Args = append(out.Launch.Args, located(extensions.Placed(arg, e.Dir, data), e.Dir))
	}
	cwd, problem := workFolder(name, server.Cwd, e, data)
	if problem != "" {
		out.Problem = problem
		return out
	}
	// A portable package's local server starts in the package folder unless it names another, as the Agent Plugins format requires.
	if cwd == "" && e.Manifest.Portable {
		cwd = e.Dir
	}
	out.Cwd = cwd
	// The data folder exists before the server starts, so a server that keeps its state there finds it, and so does a working folder
	// inside it. Folders of the package itself are never created.
	if err := os.MkdirAll(data, 0o700); err != nil {
		out.Problem = fmt.Sprintf("The data folder of extension %s could not be created at %s, so its MCP server %s cannot start: %s. "+
			"Check the folder's permissions, then reload the MCP servers.", e.Name, data, name, strings.TrimSuffix(err.Error(), "."))
		return out
	}
	if cwd != "" && fsx.Within(cwd, data) {
		if err := os.MkdirAll(cwd, 0o700); err != nil {
			out.Problem = fmt.Sprintf("The working folder %s of MCP server %s could not be created: %s. Check the folder's permissions, then "+
				"reload the MCP servers.", cwd, name, strings.TrimSuffix(err.Error(), "."))
		}
	}
	return out
}

// workFolder returns the working folder a local server names, with its folder variables expanded and relative to the extension folder,
// or "" when it names none. A folder outside the extension folder and its data folder, after links are followed, is refused with the
// problem to show.
func workFolder(name, cwd string, e *extensions.Extension, data string) (string, string) {
	if cwd = strings.TrimSpace(cwd); cwd == "" {
		return "", ""
	}
	placed := filepath.FromSlash(extensions.Placed(cwd, e.Dir, data))
	if !filepath.IsAbs(placed) {
		placed = filepath.Join(e.Dir, placed)
	}
	placed = filepath.Clean(placed)
	if !fsx.Inside(placed, e.Dir) && !fsx.Inside(placed, data) {
		return "", fmt.Sprintf("MCP server %s of extension %s names the working folder %s, which is outside the extension folder and its "+
			"data folder, so it does not start. Update the extension with /extensions update %[2]s, or remove it with "+
			"/extensions remove %[2]s.", name, e.Name, cwd)
	}
	return placed, ""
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

// placedAll expands the extension and data folder variables across a map of values.
func placedAll(values map[string]string, dir, data string) map[string]string {
	out := maps.Clone(values)
	for key, value := range out {
		out[key] = extensions.Placed(value, dir, data)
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
