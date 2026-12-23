package mcp

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Bundled catalog manifests.
//
//go:embed catalog
var bundled embed.FS

// Supported catalog manifest format version.
const manifestVersion = 1

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

var (
	// envPattern matches a valid environment variable name.
	envPattern = lazyRegexp(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// envReference takes the variable name of each ${NAME} reference.
	envReference = lazyRegexp(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
	// slugPattern matches a hosted connector slug.
	slugPattern = lazyRegexp(`^[a-z0-9][a-z0-9_-]*$`)
	oauthKeys   = []string{"client_id", "client_secret", "client_name", "redirect_host", "redirect_port", "scope", "token_endpoint_auth_method"}
	// authMethods are the client authentication methods a catalog entry may declare.
	authMethods = []string{"none", "client_secret_post", "client_secret_basic"}
)

// Maximum number of external catalog directories cached in memory.
const keptFolders = 4

// catalog loads bundled and user-configured MCP server manifests with directory caching.
type catalog struct {
	mu sync.Mutex
	// Cached manifest entries per catalog directory and LRU directory order.
	folders map[string]map[string]read
	order   []string
}

// read pairs a parsed catalog entry with its file version stamp.
type read struct {
	version string
	entry   mcp.Entry
}

func Register(registry *mcp.Registry) {
	registry.Register(&catalog{folders: map[string]map[string]read{}})
}

// Catalog returns entries from tools.mcp.catalog_dir if set, or the bundled catalog. Invalid manifests set Problem.
func (c *catalog) Catalog(cfg *config.Config) []mcp.Entry {
	if dir := cfg.GetPath(mcpconfig.CatalogDir); dir != "" {
		return c.folder(dir)
	}
	return slices.Clone(shipped())
}

// shipped loads and caches the bundled catalog manifests once.
var shipped = sync.OnceValue(func() []mcp.Entry {
	root, _ := fs.Sub(bundled, "catalog")
	children, err := fs.ReadDir(root, ".")
	if err != nil {
		return nil
	}
	var entries []mcp.Entry
	for _, child := range children {
		rel := child.Name() + "/manifest.yaml"
		if info, err := fs.Stat(root, rel); err != nil || !info.Mode().IsRegular() {
			continue
		}
		entry, _ := load(root, rel, filepath.Join("optional-mcps", child.Name(), "manifest.yaml"), child.Name())
		entries = append(entries, entry)
	}
	return entries
})

// folder reads catalog manifests from dir, reusing cached entries with matching unchanged file stamps.
func (c *catalog) folder(dir string) []mcp.Entry {
	root := os.DirFS(dir)
	children, err := fs.ReadDir(root, ".")
	if err != nil {
		return nil
	}
	c.mu.Lock()
	known := c.folders[dir]
	c.mu.Unlock()
	reads := make(map[string]read, len(children))
	var entries []mcp.Entry
	for _, child := range children {
		rel := child.Name() + "/manifest.yaml"
		info, err := fs.Stat(root, rel)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		path := filepath.Join(dir, child.Name(), "manifest.yaml")
		version, settled := fsx.Settled(path)
		if was, ok := known[child.Name()]; ok && settled && was.version == version {
			reads[child.Name()] = was
			entries = append(entries, was.entry)
			continue
		}
		entry, whole := load(root, rel, path, child.Name())
		if whole && settled {
			reads[child.Name()] = read{version: version, entry: entry}
		}
		entries = append(entries, entry)
	}
	c.keep(dir, reads)
	return entries
}

// keep updates the cached manifests for dir and evicts the least recently used directories beyond keptFolders.
func (c *catalog) keep(dir string, reads map[string]read) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.folders[dir] = reads
	c.order = append(slices.DeleteFunc(c.order, func(kept string) bool { return kept == dir }), dir)
	for len(c.order) > keptFolders {
		delete(c.folders, c.order[0])
		c.order = c.order[1:]
	}
}

// load reads and validates a catalog manifest file, returning a Problem entry on error and whether the file could be read.
func load(root fs.FS, rel, path, name string) (mcp.Entry, bool) {
	var entry mcp.Entry
	data, err := fs.ReadFile(root, rel)
	whole := err == nil
	if whole {
		entry, err = manifest(data, path)
	} else {
		err = fmt.Errorf("Could not read the catalog file %s: %w", path, err)
	}
	if err != nil {
		future := strings.Contains(err.Error(), "manifest_version") && strings.Contains(err.Error(), "but this icebath reads version")
		return mcp.Entry{Name: name, Manifest: path, Problem: err.Error(), Future: future}, whole
	}
	return entry, true
}

// manifest parses and validates a catalog manifest YAML document.
func manifest(data []byte, path string) (mcp.Entry, error) {
	var doc map[string]any
	err := yaml.Unmarshal(data, &doc)
	if err != nil {
		return mcp.Entry{}, fmt.Errorf("Could not read catalog file %s: %w", path, err)
	}
	if doc == nil {
		return mcp.Entry{}, fmt.Errorf("Catalog file %s must contain a table.", path)
	}
	if version, ok := doc["manifest_version"].(int); !ok || version != manifestVersion {
		return mcp.Entry{}, fmt.Errorf("Catalog file %s has manifest_version %v, but this icebath reads version %d.", path, doc["manifest_version"], manifestVersion)
	}
	// Validate name since it becomes the server key and source checkout directory name.
	name, _ := doc["name"].(string)
	if !config.Named(name) {
		return mcp.Entry{}, fmt.Errorf("Catalog file %s has an invalid name: use lowercase letters, digits, -, and _.", path)
	}
	description := strings.TrimSpace(text(doc["description"]))
	if description == "" {
		return mcp.Entry{}, fmt.Errorf("Catalog file %s requires a description.", path)
	}
	entry := mcp.Entry{Name: name, Description: description, Source: strings.TrimSpace(text(doc["source"])), PostInstall: text(doc["post_install"]), Manifest: path}
	if entry.Launch, err = launch(path, doc["transport"]); err != nil {
		return mcp.Entry{}, err
	}
	if entry.Auth, err = auth(path, doc["auth"], name, entry.Launch.Type == "http"); err != nil {
		return mcp.Entry{}, err
	}
	if entry.Tools, err = toolDefaults(path, doc["tools"]); err != nil {
		return mcp.Entry{}, err
	}
	if slug, present := doc["connector_slug"]; present && slug != nil {
		text, ok := slug.(string)
		if !ok || !slugPattern().MatchString(text) {
			return mcp.Entry{}, fmt.Errorf("connector_slug in the catalog file %s must be a hosted connector.", path)
		}
		entry.ConnectorSlug = text
	}
	if trust, present := doc["trust"]; present && trust != nil {
		text, _ := trust.(string)
		if text != "full" && text != "untrusted" {
			return mcp.Entry{}, fmt.Errorf("trust in the catalog file %s must be full or untrusted.", path)
		}
		entry.Trust = text
	}
	if entry.Install, err = install(path, doc["install"]); err != nil {
		return mcp.Entry{}, err
	}
	return entry, nil
}

func text(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func mapping(path, key string, raw any, empty map[string]any) (map[string]any, error) {
	if raw == nil {
		return empty, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s in the catalog file %s must be a table.", key, path)
	}
	return m, nil
}

func list(path, field string, raw any) ([]any, error) {
	if raw == nil {
		return nil, nil
	}
	l, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s in the catalog file %s must be a list.", field, path)
	}
	return l, nil
}

func launch(path string, raw any) (mcp.Launch, error) {
	t, err := mapping(path, "transport", raw, map[string]any{})
	if err != nil {
		return mcp.Launch{}, err
	}
	kind, _ := t["type"].(string)
	if kind != "stdio" && kind != "http" {
		return mcp.Launch{}, fmt.Errorf("transport.type in the catalog file %s must be stdio or http.", path)
	}
	args, err := list(path, "transport.args", t["args"])
	if err != nil {
		return mcp.Launch{}, err
	}
	l := mcp.Launch{Type: kind, Command: text(t["command"]), URL: text(t["url"]), Env: map[string]string{}}
	for _, arg := range args {
		l.Args = append(l.Args, text(arg))
	}
	env, err := mapping(path, "transport.env", t["env"], map[string]any{})
	if err != nil {
		return mcp.Launch{}, err
	}
	for k, v := range env {
		value, ok := v.(string)
		if !ok {
			return mcp.Launch{}, fmt.Errorf("transport.env in the catalog file %s must be a table of names and text values.", path)
		}
		l.Env[k] = value
	}
	headers, err := mapping(path, "transport.headers", t["headers"], map[string]any{})
	if err != nil {
		return mcp.Launch{}, err
	}
	for k, v := range headers {
		value, ok := v.(string)
		if !ok {
			return mcp.Launch{}, fmt.Errorf("transport.headers in the catalog file %s must be a table of names and text values.", path)
		}
		if l.Headers == nil {
			l.Headers = map[string]string{}
		}
		l.Headers[k] = value
	}
	if kind == "stdio" && len(l.Headers) > 0 {
		return mcp.Launch{}, fmt.Errorf("Catalog file %s uses stdio transport and cannot define headers.", path)
	}
	if kind == "stdio" && l.Command == "" {
		return mcp.Launch{}, fmt.Errorf("Catalog file %s uses stdio transport and requires a command.", path)
	}
	if kind == "http" && l.URL == "" {
		return mcp.Launch{}, fmt.Errorf("Catalog file %s uses HTTP transport and requires a url.", path)
	}
	return l, nil
}

func auth(path string, raw any, name string, http bool) (mcp.Auth, error) {
	a, err := mapping(path, "auth", raw, map[string]any{"type": "none"})
	if err != nil {
		return mcp.Auth{}, err
	}
	kind := text(a["type"])
	if kind == "" {
		kind = "none"
	}
	if kind != "api_key" && kind != "oauth" && kind != "none" {
		return mcp.Auth{}, fmt.Errorf("auth.type in the catalog file %s must be api_key, oauth or none.", path)
	}
	envs, err := list(path, "auth.env", a["env"])
	if err != nil {
		return mcp.Auth{}, err
	}
	out := mcp.Auth{Type: kind, Provider: text(a["provider"])}
	declared := map[string]bool{}
	named := envPattern()
	for _, raw := range envs {
		e, ok := raw.(map[string]any)
		if !ok {
			return mcp.Auth{}, fmt.Errorf("Each auth.env entry must be a table, not %T.", raw)
		}
		envName, _ := e["name"].(string)
		if !named.MatchString(envName) {
			return mcp.Auth{}, fmt.Errorf("“%s” is not a valid variable name.", envName)
		}
		spec := mcp.EnvSpec{Name: envName, Prompt: envName, Required: true, Secret: true}
		if prompt := text(e["prompt"]); prompt != "" {
			spec.Prompt = prompt
		}
		if v, ok := e["required"].(bool); ok {
			spec.Required = v
		}
		if v, ok := e["secret"].(bool); ok {
			spec.Secret = v
		}
		spec.Default = text(e["default"])
		out.Env = append(out.Env, spec)
		declared[envName] = true
	}
	if http && kind == "api_key" && !declared[mcp.KeyEnv(name)] {
		return mcp.Auth{}, fmt.Errorf("Catalog file %s uses API key auth over HTTP and must declare %s in auth.env for the Authorization header.", path, mcp.KeyEnv(name))
	}
	oauth, err := mapping(path, "auth.oauth", a["oauth"], map[string]any{})
	if err != nil {
		return mcp.Auth{}, err
	}
	if len(oauth) > 0 && kind != "oauth" {
		return mcp.Auth{}, fmt.Errorf("auth.oauth in the catalog file %s works only when auth.type is oauth.", path)
	}
	var unknown, undeclared []string
	references := envReference()
	for k, v := range oauth {
		if !slices.Contains(oauthKeys, k) {
			unknown = append(unknown, k)
		}
		switch value := v.(type) {
		case string:
			for _, m := range references.FindAllStringSubmatch(value, -1) {
				if !declared[m[1]] && !slices.Contains(undeclared, m[1]) {
					undeclared = append(undeclared, m[1])
				}
			}
		case int:
		default:
			return mcp.Auth{}, fmt.Errorf("auth.oauth in catalog file %s only supports string or integer values for %s.", path, strings.Join(oauthKeys, ", "))
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return mcp.Auth{}, fmt.Errorf("auth.oauth in catalog file %s only supports %s, not %s.", path, strings.Join(oauthKeys, ", "), strings.Join(unknown, ", "))
	}
	if method, ok := oauth["token_endpoint_auth_method"]; ok && !slices.Contains(authMethods, text(method)) {
		return mcp.Auth{}, fmt.Errorf("auth.oauth.token_endpoint_auth_method in catalog file %s must be %s, not %s.", path,
			strings.Join(authMethods, ", "), text(method))
	}
	if len(undeclared) > 0 {
		slices.Sort(undeclared)
		return mcp.Auth{}, fmt.Errorf("auth.oauth in catalog file %s references undeclared auth.env variables: %s.", path, strings.Join(undeclared, ", "))
	}
	out.OAuth = oauth
	scopes, err := list(path, "auth.scopes", a["scopes"])
	if err != nil {
		return mcp.Auth{}, err
	}
	for _, scope := range scopes {
		out.Scopes = append(out.Scopes, text(scope))
	}
	return out, nil
}

func toolDefaults(path string, raw any) (mcp.ToolDefaults, error) {
	t, err := mapping(path, "tools", raw, map[string]any{})
	if err != nil {
		return mcp.ToolDefaults{}, err
	}
	names := func(key string) ([]string, error) {
		items, err := list(path, "tools."+key, t[key])
		if err != nil {
			return nil, err
		}
		if t[key] == nil {
			return nil, nil
		}
		out := []string{}
		for _, item := range items {
			name, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("tools.%s in the catalog file %s must be a list of tool names.", key, path)
			}
			out = append(out, name)
		}
		return out, nil
	}
	var d mcp.ToolDefaults
	if d.Enabled, err = names("default_enabled"); err != nil {
		return d, err
	}
	if d.Excluded, err = names("default_excluded"); err != nil {
		return d, err
	}
	if d.Enabled != nil && d.Excluded != nil {
		return d, fmt.Errorf("Catalog file %s cannot set both tools.default_enabled and tools.default_excluded.", path)
	}
	return d, nil
}

func install(path string, raw any) (*mcp.GitInstall, error) {
	if raw == nil {
		return nil, nil
	}
	m, err := mapping(path, "install", raw, nil)
	if err != nil {
		return nil, err
	}
	if kind, _ := m["type"].(string); kind != "git" {
		return nil, fmt.Errorf("install.type in the catalog file %s must be git, not %v.", path, m["type"])
	}
	g := &mcp.GitInstall{URL: text(m["url"]), Ref: text(m["ref"])}
	if g.URL == "" || g.Ref == "" {
		return nil, fmt.Errorf("Catalog file %s requires both install.url and install.ref.", path)
	}
	steps, err := list(path, "install.bootstrap", m["bootstrap"])
	if err != nil {
		return nil, err
	}
	for _, step := range steps {
		g.Bootstrap = append(g.Bootstrap, text(step))
	}
	return g, nil
}
