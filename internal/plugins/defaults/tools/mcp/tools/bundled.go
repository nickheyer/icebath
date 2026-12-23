package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
)

// Server fields whose value is a whole map the profile replaces rather than merges into the package's: a changed header or variable list
// is the list the person wants, so a package entry they removed stays removed.
var wholeFields = []string{mcpconfig.Headers, mcpconfig.Env}

// tokenFolder returns the folder holding the OAuth sign-ins of the servers extension bundles, inside the profile's MCP token folder. A
// name that is not one plain folder name is replaced by its digest, so no extension name reaches outside that folder.
func tokenFolder(tokens, extension string) string {
	folder := extension
	if !filepath.IsLocal(folder) || strings.ContainsAny(folder, `/\:`) || folder != filepath.Base(folder) {
		sum := sha256.Sum256([]byte(extension))
		folder = hex.EncodeToString(sum[:8])
	}
	return filepath.Join(tokens, "extensions", folder)
}

// storeOf returns the on-disk OAuth token store of the server name: the profile's own servers keep theirs in the profile's MCP token
// folder, and a server an extension bundles keeps its in a folder of that extension, so a same-named server of the profile or of another
// extension never reads its tokens.
func (p *pool) storeOf(name, extension string) *mcp.Store {
	tokens := filepath.Join(p.dir(), "mcp-tokens")
	if extension != "" {
		tokens = tokenFolder(tokens, extension)
	}
	return mcp.NewStore(tokens, name)
}

// bundler returns the extension that brings the server named name in this profile, or "" when the profile configures that server itself
// or no server has that name.
func (p *pool) bundler(name string) string {
	if s, ok := p.spec(name); ok {
		return s.Extension
	}
	return ""
}

// overlay returns the profile's own changes to the server name that extension brings, or nil when it has none.
func overlay(cfg *config.Config, extension, name string) map[string]any {
	return table(table(table(cfg.Get(mcpconfig.Bundled))[extension])[name])
}

// overlaid returns the package's settings for a bundled server with the profile's changes laid over them: groups such as tools or oauth
// merge field by field, and headers and env are replaced whole.
func overlaid(base, changes map[string]any) map[string]any {
	out := cloneDeep(base)
	for key, value := range changes {
		inner, group := value.(map[string]any)
		held := table(out[key])
		switch {
		case value == nil:
			delete(out, key)
		case group && held != nil && !slices.Contains(wholeFields, key):
			out[key] = overlaid(held, inner)
		case group:
			out[key] = cloneDeep(inner)
		default:
			out[key] = value
		}
	}
	return out
}

// differences returns the fields of entry that differ from base, the form a bundled server's changes are kept in.
func differences(base, entry map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range entry {
		inner, group := value.(map[string]any)
		held, both := base[key].(map[string]any)
		switch {
		case same(value, base[key]):
		case group && both && !slices.Contains(wholeFields, key):
			if changed := differences(held, inner); len(changed) > 0 {
				out[key] = changed
			}
		default:
			out[key] = value
		}
	}
	return out
}

// same reports whether two settings values are equal: maps and lists element by element, numbers by value whatever their Go type, and
// anything else by its printed form.
func same(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for key, value := range x {
			other, held := y[key]
			if !held || !same(value, other) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		return ok && slices.EqualFunc(x, y, same)
	case []string:
		y, ok := b.([]string)
		return ok && slices.Equal(x, y)
	case nil:
		return b == nil
	}
	if f, ok := number(a); ok {
		g, ok := number(b)
		return ok && f == g
	}
	switch b.(type) {
	case nil, map[string]any, []any, []string:
		return false
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}

// number returns a settings number as a float64 and reports whether value is one.
func number(value any) (float64, bool) {
	switch n := value.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	case float32:
		return float64(n), true
	}
	return 0, false
}

// bundled returns the catalog entry of the server name an extension brings in cfg's profile, when the profile does not configure a server
// of that name itself.
func (m *Servers) bundled(cfg *config.Config, name string) (mcp.Entry, bool) {
	if m.Stored(cfg, name) != nil {
		return mcp.Entry{}, false
	}
	for _, entry := range m.catalog.Bundled(m.config.In(cfg.Profile())) {
		if entry.Name == name {
			return entry, true
		}
	}
	return mcp.Entry{}, false
}

// Settings returns the settings the server name connects with in cfg's profile, or nil when no server has that name: the profile's own
// entry, or for a server an extension brings the package's settings with the person's changes laid over them.
func (m *Servers) Settings(cfg *config.Config, name string) map[string]any {
	if stored := m.Stored(cfg, name); stored != nil {
		return cloneDeep(stored)
	}
	entry, ok := m.bundled(cfg, name)
	if !ok {
		return nil
	}
	return m.pool(cfg).tokened(entry, overlaid(entryConfig(entry, ""), overlay(cfg, entry.Extension, name)))
}

// tokened sets raw, the settings of the server entry an extension brings, to sign in with OAuth when the package ships a remote server
// with no sign-in method and the person signed in to it: the tokens saved for it in the extension's own token folder say so.
func (p *pool) tokened(entry mcp.Entry, raw map[string]any) map[string]any {
	if link, _ := raw["url"].(string); link != "" && raw["auth"] == nil && len(table(raw["headers"])) == 0 &&
		p.storeOf(entry.Name, entry.Extension).HasTokens() {
		raw["auth"] = "oauth"
	}
	return raw
}

// foreignKey returns an MCP API key variable other than the server's own that the package's settings of entry reference, read the way
// the renderer reads a reference, or "" when they reference none.
func foreignKey(entry mcp.Entry) string {
	own := mcp.ExtensionKeyEnv(entry.Name, entry.Extension)
	found := ""
	var walk func(value any)
	walk = func(value any) {
		switch x := value.(type) {
		case string:
			for _, match := range reference().FindAllStringSubmatch(x, -1) {
				name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(match[1]), "env:"))
				if found == "" && mcp.KeyName(name) && !strings.EqualFold(name, own) {
					found = name
				}
			}
		case map[string]any:
			for _, item := range x {
				walk(item)
			}
		case []any:
			for _, item := range x {
				walk(item)
			}
		}
	}
	walk(entryConfig(entry, ""))
	return found
}

// keepOverlay sets fields, by dotted path, in the profile's changes to the server name that extension brings (nil returns a field to
// the package's value), so the server stays the extension's: it follows the extension's updates and goes when the extension goes.
func (m *Servers) keepOverlay(cfg *config.Config, extension, name string, fields map[string]any) error {
	changes := cloneDeep(overlay(cfg, extension, name))
	for _, path := range slices.Sorted(maps.Keys(fields)) {
		changes = put(changes, path, fieldValue(path, fields[path]))
	}
	return m.writeOverlay(cfg, extension, name, changes)
}

// writeOverlay replaces the profile's changes to the server name that extension brings, removing the record when nothing is left.
func (m *Servers) writeOverlay(cfg *config.Config, extension, name string, changes map[string]any) error {
	own := cfg.In(cfg.Profile())
	all := cloneDeep(table(own.Get(mcpconfig.Bundled)))
	servers := table(all[extension])
	if servers == nil {
		servers = map[string]any{}
	}
	if len(changes) == 0 {
		delete(servers, name)
	} else {
		servers[name] = changes
	}
	if len(servers) == 0 {
		delete(all, extension)
	} else {
		all[extension] = servers
	}
	if len(all) == 0 {
		return own.Set(mcpconfig.Bundled, nil)
	}
	return own.Set(mcpconfig.Bundled, all)
}

// ForgetExtension drops what this profile keeps for the servers extension brought once the extension is removed: their sign-ins, the
// API keys saved for them, the person's changes to their settings, and the approvals given to their tools, and it stops any of them still
// connected. A server of that name that the profile sets up itself or another extension brings was never this extension's, so it keeps
// running with everything it has.
func (m *Servers) ForgetExtension(cfg *config.Config, extension string, servers []string) error {
	p := m.pool(cfg)
	var errs []error
	// The servers the person changed count too, so an extension whose manifest could not be read still leaves nothing behind.
	servers = slices.Clone(servers)
	for name := range table(table(cfg.In(cfg.Profile()).Get(mcpconfig.Bundled))[extension]) {
		if !slices.Contains(servers, name) {
			servers = append(servers, name)
		}
	}
	p.mu.Lock()
	own := slices.DeleteFunc(slices.Clone(servers), func(name string) bool {
		srv := p.servers[name]
		if srv == nil {
			return false
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return srv.spec == nil || srv.spec.Extension != extension
	})
	p.mu.Unlock()
	if len(own) > 0 {
		p.drop(own...)
	}
	for _, name := range own {
		p.forgetProvider(name)
	}
	values := table(cfg.Get(mcpconfig.Values))
	for _, name := range servers {
		if variable := mcp.ExtensionKeyEnv(name, extension); values[variable] != nil {
			if err := m.SetValue(cfg, variable, ""); err != nil {
				errs = append(errs, fmt.Errorf("Could not remove the saved API key of MCP server %s: %w", name, err))
			}
		}
	}
	if err := os.RemoveAll(tokenFolder(filepath.Join(p.dir(), "mcp-tokens"), extension)); err != nil {
		errs = append(errs, fmt.Errorf("Could not remove the MCP sign-ins of extension %s: %w", extension, err))
	}
	profile := cfg.In(cfg.Profile())
	if all := cloneDeep(table(profile.Get(mcpconfig.Bundled))); all[extension] != nil {
		delete(all, extension)
		var next any = all
		if len(all) == 0 {
			next = nil
		}
		if err := profile.Set(mcpconfig.Bundled, next); err != nil {
			errs = append(errs, fmt.Errorf("Could not remove your settings for the MCP servers of extension %s: %w", extension, err))
		}
	}
	if allow := m.helpers.Approvals; allow != nil {
		var granted []string
		for _, entry := range allow.Allowed(profile) {
			if extensionTrust(entry.Value, extension) {
				granted = append(granted, entry.Value)
			}
		}
		if len(granted) > 0 {
			if _, err := allow.Disallow(profile, granted); err != nil {
				errs = append(errs, fmt.Errorf("Could not remove the approvals given to the MCP tools of extension %s: %w", extension, err))
			}
		}
	}
	return errors.Join(errs...)
}
