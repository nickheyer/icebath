package tools

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
)

// Takes every write a user asks for of the servers and of the values they read, so the page, icebath mcp and the settings service end in
// the same functions and none keeps what another would refuse
func guard(cfg *config.Config, m *Manager) {
	cfg.Guard(mcpconfig.Servers, config.Guard{Check: m.checkWrite, Write: m.write, Rename: m.rename})
	cfg.Guard(mcpconfig.Values, config.Guard{Check: m.checkValue, Write: m.writeValue})
}

// Name of the server and the path of a field inside its settings of a key under the servers or the values, both empty for the whole table.
// The key comes as the settings keep it: the prefix spelled as declared, the name as written
func placed(prefix, key string) (name, path string) {
	rest := strings.TrimPrefix(strings.TrimPrefix(key, prefix), ".")
	name, path, _ = strings.Cut(rest, ".")
	return name, path
}

// Settings with the value put under the dotted path inside them, nil taking it out, a table left empty by it taken out with it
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

// Settings of a server once the write of a field is made, from those it starts from, as written
func (m *Manager) merged(cfg *config.Config, name, path string, value any) (map[string]any, error) {
	entry := m.base(cfg, name)
	if entry == nil {
		return nil, fmt.Errorf("No MCP server is called “%s”.", name)
	}
	return put(entry, path, value), nil
}

// Why a server's settings would be refused, judged as they are written and as they read once every ${NAME} in them is put in: a name the
// settings can't hold, a backdoor shape, or costs that don't parse. A reference can't hide what it stands for, and what is said of the
// server names its references as written, never the values they stand for
func (m *Manager) refused(cfg *config.Config, name string, settings map[string]any) error {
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

// Signs of a backdoor in a server's settings as they are written, then as they read once every ${NAME} in them is put in with the values
// given over those the profile keeps, each said with the references as written. None for a server of no such shape. What the connect, the
// save and the security audit all judge a server by
func (m *Manager) Attacks(cfg *config.Config, name string, settings map[string]any, values map[string]string) []string {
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

// Settings of a server as they read once every ${NAME} in them is put in, as its connection reads them
func (m *Manager) rendered(cfg *config.Config, settings map[string]any) map[string]any {
	out, _ := renderWith(cfg, "", table(cfg.Get(mcpconfig.Values)), nil).render(settings, "").(map[string]any)
	return out
}

// Why a write of a key under the servers would be refused, nil when it would be kept: the name and the shape of every server it saves, each
// as it would be once the write is made
func (m *Manager) checkWrite(cfg *config.Config, key string, value any) error {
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

// Value a write of one field of a server keeps: the words of its command as one line a shell splits, its variables written as a list of
// NAME=value as a table of names and values, anything else as it is
func fieldValue(path string, value any) any {
	switch path {
	case mcpconfig.Args, mcpconfig.Env:
		return normal(map[string]any{path: value}, nil)[path]
	}
	return value
}

// Makes a write of a key under the servers through the functions of what it changes: one field of a server, which is written alone once
// the server as it would be checks out. A server saved whole or removed. Or every server at once. A field of a server only an extension
// ships keeps the whole server from then on, as the profile's own settings of a server win over the extension's
func (m *Manager) write(cfg *config.Config, key string, value any) (bool, error) {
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
		return true, m.saved(cfg, name, entry)
	}
	return true, m.keepFields(cfg, name, map[string]any{path: value})
}

// Keeps fields of a server under their dotted paths inside it, nil taking one out, once the server as it would be checks out. A server the
// profile keeps is changed in those fields alone, each by its own key, so every other part of it stays exactly as the settings file holds
// it, references, comments and order among them. A group of fields left empty goes with its last field. A server only an extension ships
// is kept whole from then on, with what the extension gives it
func (m *Manager) keepFields(cfg *config.Config, name string, fields map[string]any) error {
	entry := m.base(cfg, name)
	if entry == nil {
		return fmt.Errorf("No MCP server is called “%s”. Your servers are in /mcp.", name)
	}
	for _, path := range slices.Sorted(maps.Keys(fields)) {
		entry = put(entry, path, fieldValue(path, fields[path]))
	}
	if err := m.refused(cfg, name, entry); err != nil {
		return err
	}
	// Written through the view the caller gave, so a plan's group of writes covers these too
	own := cfg.In(cfg.Profile())
	if m.Stored(cfg, name) == nil {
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
		// A group the field was the last of goes with it, so the file keeps no empty group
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

// Gives a server, or an entry inside one such as a header, another name in place, once the server as it would be checks out: a server
// renamed keeps its place in the settings file, its comments and every reference in it, and takes its sign-in along, its connection
// stopped under the old name. A server only an extension ships has a name of the extension's, which no rename changes
func (m *Manager) rename(cfg *config.Config, key, to string) (bool, error) {
	name, path := placed(mcpconfig.Servers, key)
	if name == "" {
		return false, nil
	}
	if path != "" {
		entry := m.base(cfg, name)
		if entry == nil {
			return true, fmt.Errorf("No MCP server is called “%s”. Your servers are in /mcp.", name)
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
		return true, fmt.Errorf("“%s” is not a valid MCP server name. Use lower case letters, digits, dashes and underscores.", to)
	}
	stored := m.Stored(cfg, name)
	if stored == nil {
		if m.base(cfg, name) != nil {
			return true, fmt.Errorf("The MCP server %s comes with an extension, so it can't be renamed. Add your own server instead.", name)
		}
		return true, fmt.Errorf("No MCP server is called “%s”. Your servers are in /mcp.", name)
	}
	if m.base(cfg, to) != nil {
		return true, fmt.Errorf("There is an MCP server called %s already, so %s was not renamed.", to, name)
	}
	if err := m.refused(cfg, to, stored); err != nil {
		return true, err
	}
	p := m.pool(cfg)
	if store := p.store(to); store.HasTokens() || store.Client() != nil {
		return true, fmt.Errorf("The MCP server %s already has its own sign-in, so %s was not renamed.", to, name)
	}
	if err := cfg.In(cfg.Profile()).Move(key, to); err != nil {
		return true, err
	}
	p.drop(name)
	p.forgetProvider(name)
	p.forgetProvider(to)
	return true, p.store(name).Move(to)
}

// Saves a server, its issues as the error that refused it
func (m *Manager) saved(cfg *config.Config, name string, settings map[string]any) error {
	issues, err := m.Save(cfg, name, settings)
	if err == nil && len(issues) > 0 {
		err = errors.New(strings.Join(issues, " "))
	}
	return err
}

// Why a write of a key under the values would be refused: a name a value can't have
func (m *Manager) checkValue(_ *config.Config, key string, value any) error {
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
	if !envName.MatchString(name) {
		return fmt.Errorf("“%s” is not a valid value name. Use letters, digits and underscores, and do not start with a digit.", name)
	}
	return nil
}

// Makes a write of a key under the values through the one function that sets and removes them
func (m *Manager) writeValue(cfg *config.Config, key string, value any) (bool, error) {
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

// One settings section for each server of the profile, holding the fields of its settings by the way it connects, and one for each group
// of its fields with a page of its own. Made from what the file keeps and what the extensions shipped when the servers were last read, since
// reading any setting looks through these sections
type sections struct{ m *Manager }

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
		// The address of a server the file keeps read by its key, which answers to it in any case while these sections are made
		remote := raw[mcpconfig.URL] != nil || extensions[name] == "" && values.Stored(key+"."+mcpconfig.URL) != nil
		about := "An MCP server you added"
		if extension := extensions[name]; extension != "" {
			about = "An MCP server the extension " + extension + " ships"
		}
		fields := mcpconfig.Fields(key, remote)
		if extensions[name] != "" {
			fields = shipped(fields, key, raw)
		}
		out = append(out, config.Section{Key: key, Parent: mcpconfig.Key, Title: name, About: about, Order: (place + 1) * 10, Settings: fields})
		for order, part := range mcpconfig.Parts(remote) {
			out = append(out, config.Section{Key: key + "." + part.Key, Parent: key, Title: part.Title, About: part.About, Order: (order + 1) * 10,
				Settings: part.Fields(key + "." + part.Key)})
		}
	}
	return out
}

// Fields of a server an extension ships, each defaulting to what the extension gives it, so what is shown is what runs until it is changed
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

// Entries of the catalog extensions ship that the profile's servers were last read with
func (p *pool) shipped() []mcp.Entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.bundled)
}

// How a server stands, in the words every page, command and message says it
func (s Status) Words() string {
	switch {
	case s.State == "disabled":
		return "Off"
	case s.State == "connected":
		return "Connected"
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

// Names of the values a server's settings read as ${NAME}, the names of the context and of its folders left out, each once
func reads(raw any) []string {
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			for _, m := range reference.FindAllStringSubmatch(x, -1) {
				name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m[1]), "env:"))
				if !slices.Contains(mcpconfig.Context, name) && !slices.Contains(out, name) && envName.MatchString(name) {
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
