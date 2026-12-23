package tools

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
)

// guard registers config write guards for MCP servers and variables so all write paths share the same validation and persistence rules.
func guard(cfg *config.Config, m *Servers) {
	cfg.Guard(mcpconfig.Servers, config.Guard{Check: m.checkWrite, Write: m.write, Rename: m.rename})
	cfg.Guard(mcpconfig.Values, config.Guard{Check: m.checkValue, Write: m.writeValue})
}

// placed splits a config key under prefix into server/value name and nested field path.
func placed(prefix, key string) (name, path string) {
	rest := strings.TrimPrefix(strings.TrimPrefix(key, prefix), ".")
	name, path, _ = strings.Cut(rest, ".")
	return name, path
}

// put sets or deletes value at a dotted path in settings, pruning empty parent maps.
func put(settings map[string]any, path string, value any) map[string]any {
	parts := strings.Split(path, ".")
	node := settings
	var trail []map[string]any
	for _, part := range parts[:len(parts)-1] {
		child, ok := node[part].(map[string]any)
		if !ok {
			if value == nil {
				return settings
			}
			child = map[string]any{}
			node[part] = child
		}
		trail = append(trail, node)
		node = child
	}
	if value != nil {
		node[parts[len(parts)-1]] = value
		return settings
	}
	delete(node, parts[len(parts)-1])
	for i := len(trail) - 1; i >= 0 && len(node) == 0; i-- {
		delete(trail[i], parts[i])
		node = trail[i]
	}
	return settings
}

// merged returns a server's base configuration updated with a pending field write.
func (m *Servers) merged(cfg *config.Config, name, path string, value any) (map[string]any, error) {
	entry := m.base(cfg, name)
	if entry == nil {
		return nil, fmt.Errorf("No MCP server named %q exists.", name)
	}
	return put(entry, path, value), nil
}

// refused validates a server configuration both as written and after variable expansion, returning any error.
func (m *Servers) refused(cfg *config.Config, name string, settings map[string]any) error {
	issues := m.Check(name, normal(settings, nil))
	if len(issues) == 0 {
		issues = m.Attacks(cfg, name, settings, nil)
	}
	if len(issues) == 0 {
		if _, err := parseCosts(name, m.rendered(cfg, settings)); err != nil {
			issues = append(issues, err.Error())
		}
	}
	if len(issues) > 0 {
		return errors.New(strings.Join(issues, " "))
	}
	return nil
}

// Attacks checks a server configuration for security issues before and after variable expansion, preserving original ${NAME} references in messages.
func (m *Servers) Attacks(cfg *config.Config, name string, settings map[string]any, values map[string]string) []string {
	if issues := validate(name, settings); len(issues) > 0 {
		return issues
	}
	r := renderWith(cfg, "", table(cfg.Get(mcpconfig.Values)), values)
	rendered, _ := r.render(settings, "").(map[string]any)
	said := &spec{resolved: r.resolved}
	var issues []string
	for _, issue := range validate(name, rendered) {
		issues = append(issues, said.unrendered(issue))
	}
	return issues
}

// rendered expands ${NAME} variable references in settings using the profile's values.
func (m *Servers) rendered(cfg *config.Config, settings map[string]any) map[string]any {
	out, _ := renderWith(cfg, "", table(cfg.Get(mcpconfig.Values)), nil).render(settings, "").(map[string]any)
	return out
}

// checkWrite validates a pending write to tools.mcp.servers or any nested server key.
func (m *Servers) checkWrite(cfg *config.Config, key string, value any) error {
	name, path := placed(mcpconfig.Servers, key)
	switch {
	case name == "":
		servers, _ := value.(map[string]any)
		for _, each := range slices.Sorted(maps.Keys(servers)) {
			entry, _ := servers[each].(map[string]any)
			if err := m.refused(cfg, each, entry); err != nil {
				return err
			}
		}
		return nil
	case path == "" && value == nil:
		return nil
	case path == "":
		entry, _ := value.(map[string]any)
		return m.refused(cfg, name, entry)
	}
	entry, err := m.merged(cfg, name, path, fieldValue(path, value))
	if err != nil {
		return err
	}
	return m.refused(cfg, name, entry)
}

// fieldValue normalizes args and env values before storing a single server field.
func fieldValue(path string, value any) any {
	switch path {
	case mcpconfig.Args, mcpconfig.Env:
		return normal(map[string]any{path: value}, nil)[path]
	}
	return value
}

// write handles config writes under tools.mcp.servers, supporting single fields, whole servers, removals, and table replacements.
func (m *Servers) write(cfg *config.Config, key string, value any) (bool, error) {
	name, path := placed(mcpconfig.Servers, key)
	switch {
	case name == "":
		if err := m.checkWrite(cfg, key, value); err != nil {
			return true, err
		}
		next, _ := value.(map[string]any)
		for _, existing := range m.StoredNames(cfg) {
			if _, kept := next[existing]; !kept {
				if _, err := m.Remove(cfg, existing); err != nil {
					return true, err
				}
			}
		}
		for _, each := range slices.Sorted(maps.Keys(next)) {
			entry, _ := next[each].(map[string]any)
			if err := m.saved(cfg, each, entry); err != nil {
				return true, err
			}
		}
		return true, nil
	case path == "" && value == nil:
		_, err := m.Remove(cfg, name)
		return true, err
	case path == "":
		entry, _ := value.(map[string]any)
		// Saving the whole of a server an extension brings keeps what differs from the package, so the server stays the extension's.
		if bundle, ok := m.bundled(cfg, name); ok {
			if err := m.refused(cfg, name, entry); err != nil {
				return true, err
			}
			return true, m.writeOverlay(cfg, bundle.Extension, name, differences(entryConfig(bundle, ""), normal(entry, nil)))
		}
		return true, m.saved(cfg, name, entry)
	}
	return true, m.keepFields(cfg, name, map[string]any{path: value})
}

// keepFields updates specific dotted fields for a server while preserving unrelated fields, comments, and key ordering.
func (m *Servers) keepFields(cfg *config.Config, name string, fields map[string]any) error {
	entry := m.base(cfg, name)
	if entry == nil {
		return fmt.Errorf("No MCP server named %q exists. Send /mcp to list this profile's servers.", name)
	}
	for _, path := range slices.Sorted(maps.Keys(fields)) {
		entry = put(entry, path, fieldValue(path, fields[path]))
	}
	if err := m.refused(cfg, name, entry); err != nil {
		return err
	}
	// Write through the caller's config view so planned batches include these changes.
	own := cfg.In(cfg.Profile())
	if m.Stored(cfg, name) == nil {
		// A server an extension brings stays the extension's: only the changed fields are kept, laid over the package's settings.
		if bundle, ok := m.bundled(cfg, name); ok {
			return m.keepOverlay(cfg, bundle.Extension, name, fields)
		}
		return m.saved(cfg, name, entry)
	}
	key := mcpconfig.Servers + "." + name
	for _, path := range slices.Sorted(maps.Keys(fields)) {
		value := fieldValue(path, fields[path])
		if value == nil && !own.Holds(key+"."+path) {
			continue
		}
		if err := own.Set(key+"."+path, value); err != nil {
			return err
		}
		// Remove empty parent groups after deleting their last child field.
		for at := strings.LastIndex(path, "."); value == nil && at > 0; at = strings.LastIndex(path, ".") {
			path = path[:at]
			if group, held := own.Stored(key + "." + path).(map[string]any); !held || len(group) > 0 {
				break
			}
			if err := own.Set(key+"."+path, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// rename renames a profile-configured MCP server or validates an inner field rename, moving its stored OAuth credentials and stopping the old connection.
func (m *Servers) rename(cfg *config.Config, key, to string) (bool, error) {
	name, path := placed(mcpconfig.Servers, key)
	if name == "" {
		return false, nil
	}
	if path != "" {
		entry := m.base(cfg, name)
		if entry == nil {
			return true, fmt.Errorf("No MCP server named %q exists. Send /mcp to list this profile's servers.", name)
		}
		parent, last := "", path
		if at := strings.LastIndex(path, "."); at >= 0 {
			parent, last = path[:at], path[at+1:]
		}
		inside := entry
		if parent != "" {
			inside = table(lookupPath(entry, "."+parent))
		}
		if inside != nil {
			if value, ok := inside[last]; ok {
				delete(inside, last)
				inside[to] = value
			}
		}
		return false, m.refused(cfg, name, entry)
	}
	if strings.EqualFold(name, to) && name != to || !config.Named(to) {
		return true, fmt.Errorf("“%s” is not a valid MCP server name. Use lowercase letters, digits, dashes, and underscores.", to)
	}
	stored := m.Stored(cfg, name)
	if stored == nil {
		if m.base(cfg, name) != nil {
			return true, fmt.Errorf("MCP server %s is bundled by an extension and cannot be renamed. Add a custom server instead.", name)
		}
		return true, fmt.Errorf("No MCP server named %q exists. Send /mcp to list this profile's servers.", name)
	}
	if m.base(cfg, to) != nil {
		return true, fmt.Errorf("An MCP server named %s already exists, so %s was not renamed.", to, name)
	}
	if err := m.refused(cfg, to, stored); err != nil {
		return true, err
	}
	p := m.pool(cfg)
	if store := p.store(to); store.HasTokens() || store.Client() != nil {
		return true, fmt.Errorf("MCP server %s already has saved credentials, so %s was not renamed.", to, name)
	}
	if err := cfg.In(cfg.Profile()).Move(key, to); err != nil {
		return true, err
	}
	p.drop(name)
	p.forgetProvider(name)
	p.forgetProvider(to)
	return true, p.store(name).Move(to)
}

// saved persists a server configuration and converts validation issues into an error.
func (m *Servers) saved(cfg *config.Config, name string, settings map[string]any) error {
	issues, err := m.Save(cfg, name, settings)
	if err == nil && len(issues) > 0 {
		err = errors.New(strings.Join(issues, " "))
	}
	return err
}

// checkValue validates variable names written under tools.mcp.values.
func (m *Servers) checkValue(_ *config.Config, key string, value any) error {
	name, _ := placed(mcpconfig.Values, key)
	if name != "" {
		return checkName(name)
	}
	table, _ := value.(map[string]any)
	for each := range table {
		if err := checkName(each); err != nil {
			return err
		}
	}
	return nil
}

func checkName(name string) error {
	if !envName().MatchString(name) {
		return fmt.Errorf("“%s” is not a valid variable name. Use letters, digits, and underscores, and do not start with a digit.", name)
	}
	return nil
}

// writeValue applies writes under tools.mcp.values via SetValue.
func (m *Servers) writeValue(cfg *config.Config, key string, value any) (bool, error) {
	name, _ := placed(mcpconfig.Values, key)
	if name != "" {
		text := ""
		if value != nil {
			text = fmt.Sprint(value)
		}
		return true, m.SetValue(cfg, name, text)
	}
	if err := m.checkValue(cfg, key, value); err != nil {
		return true, err
	}
	kept := table(cfg.Get(mcpconfig.Values))
	next, _ := value.(map[string]any)
	for each := range kept {
		if _, stays := next[each]; !stays {
			if err := m.SetValue(cfg, each, ""); err != nil {
				return true, err
			}
		}
	}
	for each, v := range next {
		if err := m.SetValue(cfg, each, fmt.Sprint(v)); err != nil {
			return true, err
		}
	}
	return true, nil
}

// sections dynamically generates config sections and field schemas for each configured or extension-bundled MCP server.
type sections struct{ m *Servers }

func (sections) Prefixes() []string {
	return []string{mcpconfig.Servers}
}

func (s sections) Sections(values *config.Config) []config.Section {
	stored, _ := values.Stored(mcpconfig.Servers).(map[string]any)
	servers := map[string]map[string]any{}
	for name, value := range stored {
		if entry, ok := value.(map[string]any); ok && config.Named(name) {
			servers[name] = entry
		}
	}
	extensions := map[string]string{}
	if p := s.m.existing(values.Profile()); p != nil {
		for _, entry := range p.shipped() {
			if _, kept := servers[entry.Name]; !kept {
				servers[entry.Name], extensions[entry.Name] = entryConfig(entry, ""), entry.Extension
			}
		}
	}
	var out []config.Section
	for place, name := range slices.Sorted(maps.Keys(servers)) {
		raw := servers[name]
		key := mcpconfig.Servers + "." + name
		// Determine remote vs stdio using either raw entry or stored URL key.
		remote := raw[mcpconfig.URL] != nil || extensions[name] == "" && values.Stored(key+"."+mcpconfig.URL) != nil
		about := "User-configured MCP server"
		if extension := extensions[name]; extension != "" {
			about = "MCP server bundled by " + extension
		}
		fields := withServerResource(mcpconfig.Fields(key, remote), name)
		if extensions[name] != "" {
			fields = shipped(fields, key, raw)
		}
		serverDomain := &config.Domain{
			Domain:   "mcp",
			Service:  mcpv1connect.McpServiceName,
			RPCs:     []string{"List", "Get", "Save", "Enable", "Probe", "Remove"},
			Resource: name,
			Label:    "MCP servers",
		}
		out = append(out, config.Section{Key: key, Parent: mcpconfig.Key, Title: name, About: about, Order: (place + 1) * 10,
			Domain: serverDomain, Settings: fields})
		for order, part := range mcpconfig.Parts(remote) {
			partRPCs := []string{"List", "Get", "Save"}
			if part.Key == mcpconfig.Filter {
				partRPCs = []string{"List", "Get", "Probe", "SetFilter", "Save"}
			}
			out = append(out, config.Section{Key: key + "." + part.Key, Parent: key, Title: part.Title, About: part.About, Order: (order + 1) * 10,
				Domain: &config.Domain{
					Domain:   "mcp",
					Service:  mcpv1connect.McpServiceName,
					RPCs:     partRPCs,
					Resource: name,
					Label:    "MCP servers",
				},
				Settings: withServerResource(part.Fields(key+"."+part.Key), name)})
		}
	}
	return out
}

// withServerResource stamps resource onto cloned domain metadata for settings in a server section.
func withServerResource(fields []config.Setting, resource string) []config.Setting {
	out := slices.Clone(fields)
	for i := range out {
		if out[i].Domain != nil {
			domain := out[i].Domain.Clone()
			domain.Resource = resource
			out[i].Domain = domain
		}
	}
	return out
}

// shipped sets field defaults on bundled server settings so the UI shows effective values prior to user overrides.
func shipped(fields []config.Setting, key string, raw map[string]any) []config.Setting {
	out := slices.Clone(fields)
	for i, field := range out {
		value, ok := raw[strings.TrimPrefix(field.Key, key+".")]
		if !ok {
			continue
		}
		switch field.Default.(type) {
		case string:
			if text, ok := value.(string); ok {
				out[i].Default = text
			}
		case []string:
			out[i].Default = stringList(value)
		case map[string]any:
			if group, ok := value.(map[string]any); ok {
				out[i].Default = group
			}
		}
	}
	return out
}

// shipped returns the catalog entries bundled by extensions from the last config evaluation.
func (p *pool) shipped() []mcp.Entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.bundled)
}

// Words returns the user-facing status label for the server.
func (s Status) Words() string {
	switch {
	case s.State == "disabled":
		return "Off"
	case s.State == "connected":
		return "Connected"
	case s.NeedsAuth && s.SignedIn:
		return "Sign in again"
	case s.NeedsAuth:
		return "Not signed in"
	case s.State == "failed":
		return "Failed"
	case len(s.Missing) > 0:
		return "Needs values"
	case s.OAuth && !s.SignedIn:
		return "Not signed in"
	}
	return map[string]string{"configured": "Not connected", "connecting": "Connecting", "lazy": "Starts on first use",
		"recycled": "Resting until used"}[s.State]
}

// reads returns sorted ${NAME} variable names referenced in raw, excluding built-in context variables.
func reads(raw any) []string {
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			for _, m := range reference().FindAllStringSubmatch(x, -1) {
				name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m[1]), "env:"))
				if !slices.Contains(mcpconfig.Context, name) && !slices.Contains(out, name) && envName().MatchString(name) {
					out = append(out, name)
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
	walk(raw)
	slices.Sort(out)
	return out
}
