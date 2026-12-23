package tools

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	lspconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lsp/v1/lspv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// entryKeys returns the server entry field keys shared by all servers and the keys exclusive to custom servers, built on first use.
var entryKeys = sync.OnceValues(func() ([]string, []string) {
	shared := lspconfig.Keys(false)
	return shared, slices.DeleteFunc(lspconfig.Keys(true), func(key string) bool { return slices.Contains(shared, key) })
})

// sections provides dynamic config.Section definitions for custom and built-in language servers.
type sections struct{}

func (sections) Prefixes() []string {
	return []string{lspconfig.Servers}
}

func (sections) Sections(values *config.Config) []config.Section {
	stored, _ := values.Stored(lspconfig.Servers).(map[string]any)
	var out []config.Section
	add := func(id, about string, added bool) {
		key := lspconfig.Servers + "." + id
		fields := lspconfig.Fields(key, added)
		for i := range fields {
			if fields[i].Domain != nil {
				domain := fields[i].Domain.Clone()
				domain.Resource = id
				fields[i].Domain = domain
			}
		}
		out = append(out, config.Section{Key: key, Parent: lspconfig.Key, Title: id, About: about, Order: (len(out) + 1) * 10,
			Domain: &config.Domain{
				Domain:   "lsp",
				Service:  lspv1connect.LspServiceName,
				RPCs:     []string{"Status", "Add", "Turn", "Remove"},
				Resource: id,
				Label:    "Language servers",
			},
			Settings: fields})
	}
	for _, id := range slices.Sorted(maps.Keys(stored)) {
		// Read fields by key so they remain accessible during section construction.
		server := values.View(lspconfig.Servers).View(id)
		if _, ok := stored[id].(map[string]any); ok && added(id, server.Stored(lspconfig.Extensions)) {
			about, _ := server.Stored(lspconfig.Description).(string)
			add(id, strs.Filled(about, "Custom language server"), true)
		}
	}
	for _, srv := range builtins() {
		add(srv.id, srv.about, false)
	}
	return out
}

// added reports whether id represents a user-defined custom server entry.
func added(id string, extensions any) bool {
	return !builtin(id) && config.Named(id) && extensions != nil
}

// guard registers validation, write, and rename hooks on the servers config key.
func guard(cfg *config.Config, m *Servers) {
	cfg.Guard(lspconfig.Servers, config.Guard{Check: m.check, Write: m.write, Rename: m.rename})
}

// placed splits a servers config key into the server ID and nested field path.
func placed(key string) (id, path string) {
	rest := strings.TrimPrefix(strings.TrimPrefix(key, lspconfig.Servers), ".")
	id, path, _ = strings.Cut(rest, ".")
	return id, path
}

// entryOf returns a mutable deep copy of the stored config entry for server id.
func entryOf(cfg *config.Config, id string) map[string]any {
	stored, _ := cfg.Stored(lspconfig.Servers + "." + id).(map[string]any)
	return cloneDeep(stored)
}

// cloneDeep returns a deep copy of table.
func cloneDeep(table map[string]any) map[string]any {
	out := make(map[string]any, len(table))
	for k, v := range table {
		if inner, ok := v.(map[string]any); ok {
			v = cloneDeep(inner)
		}
		out[k] = v
	}
	return out
}

// lookup retrieves the value at a dotted path within entry.
func lookup(entry map[string]any, path string) (any, bool) {
	parts := strings.Split(path, ".")
	node := entry
	for _, part := range parts[:len(parts)-1] {
		child, ok := node[part].(map[string]any)
		if !ok {
			return nil, false
		}
		node = child
	}
	value, ok := node[parts[len(parts)-1]]
	return value, ok
}

// put sets or deletes (when value is nil) the field at a dotted path in entry.
func put(entry map[string]any, path string, value any) map[string]any {
	parts := strings.Split(path, ".")
	node := entry
	for _, part := range parts[:len(parts)-1] {
		child, ok := node[part].(map[string]any)
		if !ok {
			if value == nil {
				return entry
			}
			child = map[string]any{}
			node[part] = child
		}
		node = child
	}
	if value == nil {
		delete(node, parts[len(parts)-1])
	} else {
		node[parts[len(parts)-1]] = value
	}
	return entry
}

// check validates a proposed write to a servers config key.
func (m *Servers) check(cfg *config.Config, key string, value any) error {
	id, path := placed(key)
	switch {
	case id == "":
		table, _ := value.(map[string]any)
		for name, v := range table {
			entry, _ := v.(map[string]any)
			if err := checkEntry(name, entry, nil); err != nil {
				return err
			}
		}
		return nil
	case path == "":
		if value == nil {
			return nil
		}
		entry, _ := value.(map[string]any)
		return checkEntry(id, entry, nil)
	}
	if _, held := cfg.Stored(lspconfig.Servers + "." + id).(map[string]any); !held && !builtin(id) {
		// Defer validation for unstored custom server fields until the full entry is saved or renamed.
		return nil
	}
	return checkEntry(id, put(entryOf(cfg, id), path, value), entryOf(cfg, id))
}

// write applies a validated write to a servers config key.
func (m *Servers) write(cfg *config.Config, key string, value any) (bool, error) {
	id, path := placed(key)
	switch {
	case id == "":
		return true, m.replace(cfg, value)
	case path == "" && value == nil:
		return true, m.Remove(cfg, id)
	case path == "":
		entry, _ := value.(map[string]any)
		return true, m.keep(cfg, id, entry, nil)
	}
	return true, m.Change(cfg, id, path, value)
}

// rename renames a custom server entry or a nested field in place, preserving comments and references.
func (m *Servers) rename(cfg *config.Config, key, to string) (bool, error) {
	id, path := placed(key)
	if id == "" {
		return true, errors.New("Only individual custom language servers can be renamed.")
	}
	before := entryOf(cfg, id)
	if path != "" {
		value, ok := lookup(before, path)
		if !ok {
			return true, nil
		}
		head := path[:strings.LastIndex(path, ".")+1]
		if err := checkEntry(id, put(put(entryOf(cfg, id), path, nil), head+to, value), before); err != nil {
			return true, err
		}
		return true, m.moved(cfg, key, id, to)
	}
	switch {
	case to == id || cfg.Stored(key) == nil:
		return true, nil
	case !config.Named(to):
		return true, fmt.Errorf("“%s” is not a valid language server name. Use lower case letters, digits, - and _.", to)
	case cfg.Stored(lspconfig.Servers+"."+to) != nil:
		return true, fmt.Errorf("A language server named %s already exists, so %s was not renamed.", to, id)
	case builtin(id) && !builtin(to):
		return true, fmt.Errorf("%s is a built-in language server and cannot be renamed. Add a custom server named %s instead.", id, to)
	case !builtin(id) && builtin(to) && added(id, before[lspconfig.Extensions]):
		return true, fmt.Errorf("%s is already a built-in server name. Choose another name.", to)
	}
	if err := checkEntry(to, before, before); err != nil {
		return true, err
	}
	return true, m.moved(cfg, key, id, to)
}

// moved executes the in-place rename and resets cached state for the old server name.
func (m *Servers) moved(cfg *config.Config, key, id, to string) error {
	if err := cfg.Move(key, to); err != nil {
		return err
	}
	m.unwarn("custom:" + id)
	m.settled(cfg)
	return nil
}

// settled invalidates cached binary lookups and rebuilds the profile's LSP service.
func (m *Servers) settled(cfg *config.Config) {
	m.lookAgain(cfg.Profile())
	m.service(cfg)
}

// checkEntry validates a server configuration entry. before is the existing entry when updating a single field.
func checkEntry(id string, entry, before map[string]any) error {
	_, was := before[lspconfig.Extensions]
	lacked := func(field string) bool { return was && reflect.DeepEqual(entry[field], before[field]) }
	if !config.Named(id) {
		return fmt.Errorf("“%s” is not a valid language server name. Use lower case letters, digits, - and _.", id)
	}
	shared, own := entryKeys()
	for field := range entry {
		if !slices.Contains(shared, field) && (builtin(id) || !slices.Contains(own, field)) {
			if slices.Contains(own, field) {
				return fmt.Errorf("%s uses built-in file detection, so its %s cannot be changed.", id, fieldWords(field))
			}
			return fmt.Errorf("Unknown language server setting %q.", field)
		}
	}
	if builtin(id) {
		return nil
	}
	if command, ok := entry[lspconfig.Command].(string); ok && !lacked(lspconfig.Command) {
		if _, err := strs.Shell(command); err != nil {
			return fmt.Errorf("Invalid command for %s: %s", id, err.Error())
		}
	}
	if len(commandOf(entry[lspconfig.Command])) == 0 && !lacked(lspconfig.Command) {
		return fmt.Errorf("%s requires a startup command, such as gopls serve.", id)
	}
	if types, ok := texts(entry[lspconfig.Extensions]); (!ok || len(types) == 0) && !lacked(lspconfig.Extensions) {
		return fmt.Errorf("%s requires at least one file extension, such as .go.", id)
	}
	return nil
}

// fieldWords returns the human-readable name of a custom-only server field, or "" for any other field.
func fieldWords(field string) string {
	switch field {
	case lspconfig.Extensions:
		return "file types"
	case lspconfig.RootMarkers:
		return "project files"
	case lspconfig.LanguageID:
		return "language name"
	case lspconfig.Description:
		return "description"
	}
	return ""
}

// keep validates and saves a server entry, removing it if empty.
func (m *Servers) keep(cfg *config.Config, id string, entry, before map[string]any) error {
	if err := checkEntry(id, entry, before); err != nil {
		return err
	}
	var value any = entry
	if len(entry) == 0 {
		value = nil
	}
	defer m.settled(cfg)
	return cfg.Set(lspconfig.Servers+"."+id, value)
}

// replace validates and saves the entire servers config table.
func (m *Servers) replace(cfg *config.Config, value any) error {
	if err := m.check(cfg, lspconfig.Servers, value); err != nil {
		return err
	}
	defer m.settled(cfg)
	return cfg.Set(lspconfig.Servers, value)
}

// fileTypes parses comma- or space-separated extensions or filenames, normalizing extensions to lowercase.
func fileTypes(typed string) []string {
	var out []string
	for _, item := range strings.FieldsFunc(typed, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		if strings.HasPrefix(item, ".") {
			item = strings.ToLower(item)
		}
		if !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
}

// Add validates and saves a new custom language server.
func (m *Servers) Add(cfg *config.Config, name, command, types string) error {
	name, command = strings.TrimSpace(name), strings.TrimSpace(command)
	switch {
	case name == "":
		return errors.New("Provide a server name, such as gopls.")
	case !config.Named(name):
		return errors.New("Server names may only use lowercase letters, digits, -, and _, such as my-server.")
	case builtin(name):
		return fmt.Errorf("%s is already a built-in server name. Choose another name.", name)
	case added(name, entryOf(cfg, name)[lspconfig.Extensions]):
		return fmt.Errorf("A custom server named %s already exists. Choose another name.", name)
	case command == "":
		return errors.New("Provide a startup command, such as gopls serve.")
	}
	if words, err := strs.Shell(command); err != nil {
		return fmt.Errorf("Invalid command: %s", err.Error())
	} else if len(words) == 0 {
		return errors.New("Provide a startup command, such as gopls serve.")
	}
	found := fileTypes(types)
	if len(found) == 0 {
		return errors.New("Provide at least one file extension, such as .go or .mod.")
	}
	return m.keep(cfg, name, map[string]any{lspconfig.Command: command, lspconfig.Extensions: anyList(found)}, nil)
}

// Change updates or resets a single field of a server entry, removing the entry if empty.
func (m *Servers) Change(cfg *config.Config, id, path string, value any) error {
	if m.service(cfg).byID(id) == nil {
		return fmt.Errorf("Unknown language server “%s”.", id)
	}
	if text, ok := value.(string); ok && strings.TrimSpace(text) == "" {
		value = nil
	}
	before := entryOf(cfg, id)
	after := put(entryOf(cfg, id), path, value)
	if err := checkEntry(id, after, before); err != nil {
		return err
	}
	defer m.settled(cfg)
	if len(after) == 0 {
		return cfg.Set(lspconfig.Servers+"."+id, nil)
	}
	return cfg.Set(lspconfig.Servers+"."+id+"."+path, value)
}

// Turn enables or disables a language server.
func (m *Servers) Turn(cfg *config.Config, id string, on bool) error {
	var off any
	if !on {
		off = true
	}
	return m.Change(cfg, id, lspconfig.Disabled, off)
}

// Remove deletes a custom server or clears overrides for a built-in server.
func (m *Servers) Remove(cfg *config.Config, id string) error {
	if m.service(cfg).byID(id) == nil {
		return fmt.Errorf("Unknown language server “%s”.", id)
	}
	m.unwarn("custom:" + id)
	defer m.settled(cfg)
	return cfg.Set(lspconfig.Servers+"."+id, nil)
}

// StopRunning shuts down all running servers for the profile and returns the count stopped.
func (m *Servers) StopRunning(cfg *config.Config) int {
	name := cfg.Profile()
	m.mu.Lock()
	s := m.services[name]
	delete(m.services, name)
	m.mu.Unlock()
	if s == nil {
		return 0
	}
	clients, _, _ := s.snapshot()
	s.shutdown()
	return len(clients)
}

// Trust marks untrusted workspace folders that blocked servers as trusted and returns them.
func (m *Servers) Trust(cfg *config.Config) ([]string, error) {
	_, _, untrusted := m.service(cfg).snapshot()
	var roots []string
	for _, pair := range untrusted {
		if !slices.Contains(roots, pair[1]) {
			roots = append(roots, pair[1])
		}
	}
	if len(roots) == 0 {
		return nil, errors.New("No untrusted folders were skipped.")
	}
	return roots, addTrusted(cfg, roots)
}

// addTrusted appends roots to the trusted workspaces setting.
func addTrusted(cfg *config.Config, roots []string) error {
	return tools.Trust(cfg, roots...)
}

func anyList(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}
