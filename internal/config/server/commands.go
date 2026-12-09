package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/config/credential"
	"github.com/nickheyer/icebath/v2/internal/server"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// envShape matches a variable name that config set accepts: upper case letters, digits and underscores
var envShape = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// How many names a refusal or a line of config check lists before it counts the rest
const namesShown = 8

// Whether a key without dots names a variable of the .env that config set and unset keep as a credential, which they say as typed: one
// credential.EnvKey names, or the key a kind of provider declares
func (s *service) credentialKey(key string) bool {
	return credential.EnvKey(key) || !strings.Contains(key, ".") && s.providerKey(strings.ToUpper(key))
}

// Whether a kind of provider that signs in with a key declares the variable as that key
func (s *service) providerKey(name string) bool {
	variable, ok := s.providers.Declared(name)
	return ok && variable.Secret
}

// Whether a registered setting that is a secret reads the variable, or a field of the entries of a table that is one
func settingSecret(cfg *config.Config, name string) bool {
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if setting.Secret && slices.Contains(setting.Env, name) {
				return true
			}
			if setting.Entry == nil {
				continue
			}
			for _, field := range setting.Entry.Fields {
				if field.Secret && slices.Contains(field.Env, name) {
					return true
				}
			}
		}
	}
	return false
}

// Whether a variable of the .env holds a credential: its name says so, a kind of provider declares it as its key, or a registered setting
// that is a secret reads it
func (s *service) secretVariable(cfg *config.Config, name string) bool {
	return credential.Secret(name) || s.providerKey(name) || settingSecret(cfg, name)
}

// Whether a key names a variable of the profile's .env rather than a setting: no dots, and shaped like a variable, a credential
// credential.EnvKey names, a variable a kind of provider declares, or one a setting reads, in any case
func (s *service) envKey(cfg *config.Config, key string) bool {
	if strings.Contains(key, ".") || !config.EnvName(key) {
		return false
	}
	upper := strings.ToUpper(key)
	if envShape.MatchString(key) || credential.EnvKey(key) {
		return true
	}
	if _, declared := s.providers.Declared(upper); declared {
		return true
	}
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if slices.Contains(setting.Env, upper) {
				return true
			}
		}
	}
	return false
}

// Value with the credentials inside it masked, references to variables kept as they are. Text and numbers under a credential are masked, a
// switch never is, and the items of a list under a credential are credentials too
func redacted(value any, secret bool) any {
	switch v := value.(type) {
	case string:
		if secret && v != "" && !config.Reference(v) {
			return redact.Short(v)
		}
		return v
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		if secret {
			return redact.Short(fmt.Sprint(v))
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = redacted(item, credential.Secret(key))
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = redacted(item, secret)
		}
		return out
	}
	return value
}

// How the commands that show a value mask the credentials inside it: by what the setting declares of its entries, records and groups of
// fields, and by the names of its parts, as credentials are commonly named. Text cut to its ends and references to variables kept
type shield struct{}

var told shield

// Whether a value holds anything: text that is not empty, a list or a table with something in it, or any other value but nothing
func filled(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case []string:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

// Value of a setting with the credentials inside it masked as the commands mask them: its text when the setting or its name says it is
// one, and in a table or a list of records each entry by what the setting declares of its entries
func shielded(setting config.Setting, value any, secret bool) any {
	return told.value(setting, value, secret)
}

// Value of a setting with the credentials inside it masked: in a table or a list of records each entry by what the setting declares of its
// entries, and anything else as one part
func (w shield) value(setting config.Setting, value any, secret bool) any {
	switch held := value.(type) {
	case map[string]any:
		if setting.Kind() != config.Table {
			break
		}
		out := make(map[string]any, len(held))
		for name, entry := range held {
			out[name] = w.entry(setting, entry, credential.Secret(name))
		}
		return out
	case []any:
		if setting.Kind() != config.List {
			break
		}
		out := make([]any, len(held))
		for i, record := range held {
			out[i] = w.entry(setting, record, secret)
		}
		return out
	}
	return redacted(value, secret || setting.Secret)
}

// The one field of an entry that is one value, false for an entry of named fields or of none
func one(table config.Setting) (config.Setting, bool) {
	if table.Entry == nil || len(table.Entry.Fields) != 1 || table.Entry.Fields[0].Key != "" {
		return config.Setting{}, false
	}
	return table.Entry.Fields[0], true
}

// One entry of a table, one record of a list or one group of an entry's fields, with the credentials inside it masked: the one value it is,
// or each of its fields and groups, by what the setting declares of them and by their names
func (w shield) entry(table config.Setting, entry any, secret bool) any {
	if field, ok := one(table); ok {
		return w.value(field, entry, secret || table.Secret)
	}
	held, ok := entry.(map[string]any)
	if !ok {
		return redacted(entry, secret || table.Secret)
	}
	out := make(map[string]any, len(held))
	for name, item := range held {
		named := table.Secret || credential.Secret(name)
		switch part, grouped, declared := table.Entry.Declared(name); {
		case !declared:
			out[name] = redacted(item, named)
		case grouped:
			out[name] = w.entry(part, item, named)
		default:
			out[name] = w.value(part, item, named)
		}
	}
	return out
}

// Part of a table's value under a path inside it with the credentials inside it masked as the table declares them: one entry, a field
// of one, a group of its fields or a field of that, or a part of a table one of those is
func partShielded(table config.Setting, path string, value any, secret bool) any {
	name, rest, more := strings.Cut(path, ".")
	if field, ok := one(table); ok {
		switch {
		case !more:
			return shielded(field, value, secret || table.Secret)
		case field.Kind() == config.Table:
			return partShielded(field, rest, value, secret)
		}
		return redacted(value, secret || table.Secret)
	}
	if !more {
		return told.entry(table, value, credential.Secret(name))
	}
	return entryShielded(table, rest, value, secret)
}

// Part of one entry of the table under a path inside the entry with the credentials inside it masked, as partShielded masks it
func entryShielded(table config.Setting, path string, value any, secret bool) any {
	name, rest, more := strings.Cut(path, ".")
	part, grouped, declared := table.Entry.Declared(name)
	switch {
	case !declared:
	case grouped && !more:
		return told.entry(part, value, secret || table.Secret)
	case grouped:
		return entryShielded(part, rest, value, secret)
	case !more:
		return shielded(part, value, secret || table.Secret)
	case part.Kind() == config.Table:
		return partShielded(part, rest, value, secret)
	}
	return redacted(value, secret || table.Secret)
}

// Value of the section under the key with the credentials inside it masked setting by setting: each setting of the section and of the
// sections under it as the setting declares its secrets, whatever its name, and every part no setting declares by its name
func sectionShielded(cfg *config.Config, key string, value any) any {
	held, ok := value.(map[string]any)
	if !ok {
		return redacted(value, credential.Secret(key))
	}
	out := make(map[string]any, len(held))
	for name, item := range held {
		at := key + "." + config.Escape(name)
		if _, setting, known := cfg.Setting(at); known {
			out[name] = shielded(setting, item, credential.Secret(setting.Key))
			continue
		}
		if _, mapping := item.(map[string]any); mapping && holdsSettings(cfg, at) {
			out[name] = sectionShielded(cfg, at, item)
			continue
		}
		out[name] = redacted(item, credential.Secret(name))
	}
	return out
}

// Whether a section is registered under the key, or a setting below it
func holdsSettings(cfg *config.Config, key string) bool {
	if _, ok := cfg.Section(key); ok {
		return true
	}
	below := strings.ToLower(key) + "."
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if strings.HasPrefix(strings.ToLower(setting.Key), below) {
				return true
			}
		}
	}
	return false
}

// Value as YAML lists and tables are written in a file, scalars on their own
func block(value any) (string, error) {
	switch v := value.(type) {
	case nil:
		return "null", nil
	case bool:
		return strconv.FormatBool(v), nil
	case string:
		return v, nil
	case map[string]any, []any, []string:
		data, err := yaml.Marshal(v)
		return strings.TrimRight(string(data), " \t\r\n"), err
	}
	return fmt.Sprint(value), nil
}

// Refusal of a key no setting names, saying a write it asked for was not made, with the setting nearest to it when one is near
func (s *service) unknown(cfg *config.Config, key string, write bool) error {
	message := "There is no setting named " + key + "."
	if write {
		message += " Nothing was changed."
	}
	if near := nearest(cfg, key); near != "" {
		message += " Did you mean " + near + "?"
	}
	return connect.NewError(connect.CodeNotFound, message)
}

// Key of the setting nearest to the key, empty when none is near. A key that is a setting's key with parts in front of it, such as one
// written under another section, names that setting, which is proof where a near spelling is a guess
func nearest(cfg *config.Config, key string) string {
	parts := config.Parts(key)
	for i := 1; i < len(parts); i++ {
		if _, setting, ok := cfg.Setting(joinParts(parts[i:])); ok {
			return setting.Key
		}
	}
	var keys []string
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			keys = append(keys, setting.Key)
		}
	}
	slices.Sort(keys)
	if near := diff.Close(key, keys, 1, 0.6); len(near) > 0 {
		return near[0]
	}
	return ""
}

// What a value a config file holds under a key no setting names is, as config get says it beside the value: nothing reads it, with the
// setting nearest to it when one is near
func strayNote(cfg *config.Config, key string) string {
	note := key + " is not a setting, so icebath does not read it. The value shown comes from your settings file."
	if near := nearest(cfg, key); near != "" {
		note += " Did you mean " + near + "?"
	}
	return note
}

// Keys of the settings of a section as its refusal names them, below the section's key: its own settings in the order they were
// registered, then those of the sections under it, each by its dotted path below the section. A setting no person changes is named only
// where the section holds nothing else
func sectionSettings(cfg *config.Config, section config.Section) []string {
	below := section.Key + "."
	var shown, internal []string
	add := func(setting config.Setting) {
		name, ok := strings.CutPrefix(setting.Key, below)
		if !ok || slices.Contains(shown, name) || slices.Contains(internal, name) {
			return
		}
		if setting.Internal {
			internal = append(internal, name)
			return
		}
		shown = append(shown, name)
	}
	for _, setting := range section.Settings {
		add(setting)
	}
	for _, other := range cfg.Sections() {
		if strings.HasPrefix(other.Key, below) {
			for _, setting := range other.Settings {
				add(setting)
			}
		}
	}
	if len(shown) == 0 {
		return internal
	}
	return shown
}

// Names as a line lists them: all of them, or the first eight and how many more
func someOf(names []string) string {
	if len(names) <= namesShown {
		return strs.And(names)
	}
	return strings.Join(names[:namesShown], ", ") + " and " + strs.Number(float64(len(names)-namesShown)) + " more"
}

// Refusal of one value for a key that is a section, which every setting under it would then read as its default: how many settings the
// section holds, one of them to set by its key, and the first eight of them
func sectionRefusal(cfg *config.Config, section config.Section, key string) error {
	names := sectionSettings(cfg, section)
	if len(names) == 0 {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s is a section of settings, so it can't take one value. Nothing was "+
			"changed.", key))
	}
	return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s is a section of %s, so it can't take one value. Nothing was changed. "+
		"Set one of its settings by its key, such as %s. Its settings: %s.", key, strs.Count(len(names), "setting"),
		section.Key+"."+names[0], someOf(names)))
}

// Refusal of a key with spaces around it or an empty part between its dots
func spelling(key string) error {
	trimmed := strings.TrimFunc(key, unicode.IsSpace)
	if key != trimmed || trimmed == "" {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%q is not a valid setting key. A key can't be empty or have surrounding spaces.", key))
	}
	if slices.Contains(config.Parts(key), "") {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%q is not a valid setting key. Check for a leading or trailing dot, or two "+
			"dots in a row.", key))
	}
	return nil
}

func (s *service) Value(ctx context.Context, request *configv1.ValueRequest) (*configv1.ValueResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetKey()
	var value any
	found, secret, note := false, false, ""
	_, setting, known := cfg.Setting(key)
	table, path, under := config.Setting{}, "", false
	if !known {
		table, path, under = cfg.Under(key)
	}
	section, isSection := config.Section{}, false
	if !known && !under {
		section, isSection = cfg.Section(key)
	}
	// What masks the credentials of the value: its name alone, unless a setting declares what it holds
	shield := func(value any) any { return redacted(value, secret) }
	// A value is answered as it is written, every reference in it kept, and as it is read for use, the variables it names written out, only
	// for a raw request, which asks for the credentials as they are
	read, raw := cfg.Written, request.GetRaw()
	if raw {
		read = cfg.Get
	}
	// The setting whose reader the references of the value are looked up for
	declared := config.Setting{}
	switch {
	case s.envKey(cfg, key):
		name := strings.ToUpper(key)
		value, found = cfg.LookupEnv(name)
		stale := cfg.Stored(key)
		if _, table := stale.(map[string]any); !found && stale != nil && !table {
			value, found = fmt.Sprint(stale), true
			note = fmt.Sprintf("%s comes from a copy in the settings file, not the keys file. Setting it again moves it into the keys file, and "+
				"unsetting it removes the copy.", key)
		}
		secret = s.secretVariable(cfg, name)
	case known:
		value, found, secret, declared = read(setting.Key), true, credential.Secret(setting.Key), setting
		shield = func(value any) any { return shielded(setting, value, secret) }
	case under:
		value, secret, declared = read(key), credential.Secret(key), table
		found = value != nil
		shield = func(value any) any { return partShielded(table, path, value, secret) }
	case isSection:
		value = read(section.Key)
		found = value != nil
		shield = func(value any) any { return sectionShielded(cfg, section.Key, value) }
	case cfg.Stored(key) != nil:
		value, found = read(key), true
		secret = credential.Secret(key)
		note = strayNote(cfg, key)
	default:
		return nil, s.unknown(cfg, key, false)
	}
	if !found {
		return &configv1.ValueResponse{}, nil
	}
	if unset := cfg.Unset(declared, value); unset != "" && !raw {
		note = strings.TrimSpace(note + " " + unset)
	}
	if !raw && cfg.GetBool(toolsconfig.RedactSecrets) {
		value = shield(value)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	text, err := block(value)
	if err != nil {
		return nil, err
	}
	return &configv1.ValueResponse{Found: true, Json: string(encoded), Yaml: text, Note: note}, nil
}

// Removes every copy of a variable kept at the top of a config.yaml under its name in any case, so the .env holds the only one; whether
// there was one. A table under the name is a section of settings, which stays. The profile's own file holds the copies a read finds, and
// the file every profile shares those of a name kept for every profile
func dropCopies(cfg *config.Config, key string) (bool, error) {
	dropped := false
	for _, global := range []bool{false, true} {
		if global && !cfg.Global(key) {
			continue
		}
		held := cfg.Held(global)
		for _, name := range sortedKeys(held) {
			if _, table := held[name].(map[string]any); table || !strings.EqualFold(name, key) {
				continue
			}
			if err := cfg.Drop(global, config.Escape(name)); err != nil {
				return dropped, err
			}
			dropped = true
		}
	}
	return dropped, nil
}

// Integer of decimal text with an optional sign and single underscores between digits, as YAML writes one
func integer(text string) (any, bool) {
	sign, digits := "", text
	if digits != "" && (digits[0] == '+' || digits[0] == '-') {
		sign, digits = digits[:1], digits[1:]
	}
	if digits == "" || digits[0] == '_' || digits[len(digits)-1] == '_' || strings.Contains(digits, "__") || strings.Trim(digits, "0123456789_") != "" {
		return nil, false
	}
	n, ok := new(big.Int).SetString(sign+strings.ReplaceAll(digits, "_", ""), 10)
	if !ok || !n.IsInt64() || n.Int64() < math.MinInt || n.Int64() > math.MaxInt {
		return nil, false
	}
	return int(n.Int64()), true
}

// Words that stand for yes, no and nothing
var scalars = map[string]any{"true": true, "yes": true, "on": true, "false": false, "no": false, "off": false, "null": nil, "none": nil, "~": nil}

// Whether text looks like a list or a mapping written inline
func structured(text string) bool {
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{")
}

// Value text typed for a setting stands for: text as it is for a setting of text, otherwise yes, no, nothing, a number, or a list or
// mapping written in YAML or JSON. For a list, any other text is the items it splits into by the list's Split, as a file or a variable that
// holds the same text is read, a number among them
func typed(setting config.Setting, known bool, text string) (any, error) {
	if known && (setting.Kind() == config.Text || setting.Kind() == config.Choice) {
		return text, nil
	}
	stripped := strings.TrimSpace(text)
	if value, ok := scalars[strings.ToLower(stripped)]; ok {
		return value, nil
	}
	if known && setting.Kind() == config.List && !structured(text) {
		items, _ := setting.Listed(text)
		return items, nil
	}
	if value, ok := integer(stripped); ok {
		return value, nil
	}
	if f, err := strconv.ParseFloat(stripped, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		return f, nil
	}
	if !structured(text) {
		return text, nil
	}
	var parsed any
	if err := yaml.Unmarshal([]byte(text), &parsed); err != nil {
		detail, _, _ := strings.Cut(strings.TrimPrefix(err.Error(), "yaml: "), "\n")
		return nil, fmt.Errorf("The value for %s can't be read as a list or a set of named values: %s. Nothing was changed, so fix the value, or put "+
			"it in quotes to save it as plain text.", setting.Key, detail)
	}
	switch parsed.(type) {
	case []any, map[string]any:
		return parsed, nil
	}
	return text, nil
}

// One write a put or a set of a setting comes to before it is made: the setting or the part of a table it writes, under its key as the
// settings keep it, the setting whose value that is or is a part of with the path inside it, the value as it came, put back where it is
// the mask of a secret, checked and with its paths written out, and whether there is anything to write
type write struct {
	setting config.Setting
	whole   config.Setting
	inside  string
	// A setting or a declared field of one entry, which takes its value as a settings screen input and checks it
	known                         bool
	sent, value, checked, located any
	changes                       bool
	// The key went to the variable the setting reads, so its copy in the file is gone
	inEnv bool
}

// The write a key names, before its value is known: a setting, or a part of a table setting, a declared part read as the field it is and
// any other part taking any value, and whether text typed for it stays as typed. false for a key that names neither
func target(cfg *config.Config, key string) (write, bool, bool) {
	_, setting, known := cfg.Setting(key)
	if known {
		return write{setting: setting, whole: setting, known: true}, true, true
	}
	table, path, under := cfg.Under(key)
	if !under {
		return write{}, false, false
	}
	w := write{whole: table, inside: path}
	if part, declared := table.Part(path); declared {
		// A part the table declares, the value of an entry or a field of one, is read as the field it is, so text stays as typed; a
		// declared field of one entry is checked as that field too, as a write from the app is, and one emptied keeps its empty text in the
		// entry
		part.Secret = part.Secret || table.Secret
		part.Empty = part.Empty || part.Blank()
		_, w.known = table.EntryField(path)
		w.setting = part
		return w, true, true
	}
	// Any other part of a table setting takes any value, text kept as typed where the table's default holds text
	w.setting = config.Setting{Key: cfg.Key(key), Default: config.Dig(table.DefaultValue(), path), Secret: table.Secret}
	_, verbatim := w.setting.Default.(string)
	return w, verbatim, true
}

// Takes the value for the write: stored like a settings screen input, an empty input storing the setting's empty value when it has one and
// refused for any other setting, null restoring the default; each secret sent as the mask it is listed by put back as it is kept, before
// anything checks the value; then checked
func (w *write) prepare(cfg *config.Config, value any) error {
	if w.known {
		input, err := w.setting.Input(value)
		if err != nil {
			return connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		value = input
	}
	w.sent = value
	w.value, w.changes = cfg.Restored(w.whole, w.inside, value)
	if !w.changes {
		return nil
	}
	return w.check()
}

// Checks the value as its setting checks it and writes out the paths it names
func (w *write) check() error {
	w.checked, w.located = w.value, w.value
	if !w.known {
		return nil
	}
	checked, err := w.setting.Check(w.value)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	located, err := w.setting.Located(checked)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	w.checked, w.located = checked, located
	return nil
}

// What the file of the key's scope holds under the key itself, nil for nothing: no pin, no session's layer and no variable
func heldAt(cfg *config.Config, key string) any {
	return config.Dig(cfg.Held(cfg.Global(key)), key)
}

// Key of the parts as it is typed, a dot inside a part written \.
func joinParts(parts []string) string {
	escaped := make([]string, len(parts))
	for i, part := range parts {
		escaped[i] = config.Escape(part)
	}
	return strings.Join(escaped, ".")
}

// Whether the setting or the part of a table under the parts of a key declares a secret, and whether the registry declares the key at all:
// a registered setting, or a part a table setting declares. Every part of a table that is a secret is one. An item of a list the registry
// declares nothing of is what its list is
func declaredSecret(cfg *config.Config, parts []string) (secret, declared bool) {
	for {
		key := joinParts(parts)
		if _, setting, known := cfg.Setting(key); known {
			return setting.Secret, true
		}
		if table, path, under := cfg.Under(key); under {
			if table.Secret {
				return true, true
			}
			if part, ok := table.Part(path); ok {
				return part.Secret, true
			}
		}
		if len(parts) == 0 || !numbered(parts[len(parts)-1]) {
			return false, false
		}
		parts = parts[:len(parts)-1]
	}
}

// Whether a part of a key is a whole number, which addresses an item of a list
func numbered(part string) bool {
	return part != "" && strings.Trim(part, "0123456789") == ""
}

// Test of the parts of a key for a credential: a registered setting or a part a table declares by its declaration, and with names also by
// its name, as a masked copy of a key is refused wherever either says a key is kept; any other part by its name
func credentialAt(cfg *config.Config, names bool) func(parts []string) bool {
	return func(parts []string) bool {
		secret, declared := declaredSecret(cfg, parts)
		if !declared {
			return credential.Secret(joinParts(parts))
		}
		return secret || names && credential.Secret(joinParts(parts))
	}
}

// One text for a place of a credential leaf, which no other place shares
func placeOf(where []string) string {
	quoted := make([]string, len(where))
	for i, at := range where {
		quoted[i] = strconv.Quote(at)
	}
	return strings.Join(quoted, ".")
}

// Part of a value of tables and lists under the parts inside it, an item of a list by its place, and whether the value holds one there
func dug(value any, parts []string) (any, bool) {
	for _, part := range parts {
		switch v := value.(type) {
		case map[string]any:
			item, ok := v[part]
			if !ok {
				return nil, false
			}
			value = item
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(v) {
				return nil, false
			}
			value = v[i]
		default:
			return nil, false
		}
	}
	return value, true
}

// Value with the part under the parts inside it replaced, every table and list on the way copied, so the value given stays as it was
func replacedAt(value any, parts []string, with any) any {
	if len(parts) == 0 {
		return with
	}
	switch v := value.(type) {
	case map[string]any:
		out := maps.Clone(v)
		out[parts[0]] = replacedAt(v[parts[0]], parts[1:], with)
		return out
	case []any:
		i, err := strconv.Atoi(parts[0])
		if err != nil || i < 0 || i >= len(v) {
			return value
		}
		out := slices.Clone(v)
		out[i] = replacedAt(v[i], parts[1:], with)
		return out
	}
	return value
}

// Text of a key a write sends to be kept in a .env: text that is not blank, not the listing mask and holds no reference, as a .env reads
// none, or a number written as its digits. false for any other value
func literalOf(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, strings.TrimFunc(v, strs.Space) != "" && v != config.Hidden && !config.Referencing(v)
	case int:
		return strconv.Itoa(v), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case uint64:
		return strconv.FormatUint(v, 10), true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	}
	return "", false
}

// Settings of the named profile, these settings themselves for their own profile, so what a session laid over them counts
func profileOf(cfg *config.Config, profile string) *config.Config {
	if profile == cfg.Profile() {
		return cfg
	}
	return cfg.In(profile)
}

// Profiles whose .env keeps the variable of a key: the profile of the settings, or every profile for a key they share
func profilesOf(cfg *config.Config, key string) []string {
	if cfg.Global(key) {
		return cfg.Profiles()
	}
	return []string{cfg.Profile()}
}

// A key a write kept in a .env through Hold: the key, where it went, and what each .env it may have gone to held before, by profile and
// variable, so a write refused after it puts every .env back
type holding struct {
	key    string
	held   config.Held
	before map[string]map[string]string
}

// Keeps a key written for the key out of the settings file, in the .env of the profile or of every profile for a key they share
func hold(cfg *config.Config, key, text string) (holding, error) {
	before := map[string]map[string]string{}
	for _, profile := range profilesOf(cfg, key) {
		before[profile] = maps.Clone(profileOf(cfg, profile).Dotenv())
	}
	held, err := cfg.Hold(key, text)
	return holding{key: key, held: held, before: before}, err
}

// Puts each .env the keys went to back as it was, the latest first, with the error of the write that was refused and of every .env that
// could not be put back
func undo(cfg *config.Config, holdings []holding, err error) error {
	failed := []error{err}
	for _, h := range slices.Backward(holdings) {
		for _, profile := range h.held.Profiles {
			was, had := h.before[profile][h.held.Variable]
			if put := profileOf(cfg, profile).RestoreEnv(h.held.Variable, was, had); put != nil {
				failed = append(failed, put)
			}
		}
	}
	if len(failed) == 1 {
		return err
	}
	return errors.Join(failed...)
}

// What a write says of a key it kept in a .env: where the key is and how the setting reads it, and for a key Remote Config keeps that the
// plane holds only the reference
func heldNote(cfg *config.Config, h holding) string {
	where := "the keys file of every profile"
	if len(h.held.Profiles) == 1 {
		where = filepath.Clean(profileOf(cfg, h.held.Profiles[0]).EnvPath())
	}
	note := fmt.Sprintf("The key is in %s as %s, which %s reads.", where, h.held.Variable, h.key)
	if h.held.Kept != nil {
		note = fmt.Sprintf("The key is in %s as %s, and %s reads it as ${%s}.", where, h.held.Variable, h.key, h.held.Variable)
		if _, own := cfg.Files(); own == "" && !cfg.Global(h.key) {
			note += fmt.Sprintf(" Remote Config keeps only the reference, so set %s on every other computer that uses these settings.",
				h.held.Variable)
		}
	}
	if h.held.Warning != "" {
		note += " " + strings.Join(strings.Fields(h.held.Warning), " ")
	}
	return note
}

// Keeps each key the write sends as new text out of the settings file through Hold, and puts what the setting keeps in its place: a key
// at a part the registry declares a secret, or at any other part whose name is that of a key, that the file does not hold at that place
// already. A key sent back as the listing shows it is no new key, and nothing the file holds is moved
func (w *write) route(cfg *config.Config) ([]holding, error) {
	prefix := config.Parts(w.setting.Key)
	at := credentialAt(cfg, false)
	held := map[string][]any{}
	for _, leaf := range credential.Leaves(heldAt(cfg, w.setting.Key), prefix, at) {
		held[placeOf(leaf.Where)] = append(held[placeOf(leaf.Where)], leaf.Value)
	}
	var holdings []holding
	for _, leaf := range credential.Leaves(w.value, prefix, at) {
		inner := config.Parts(leaf.Path)
		if len(inner) < len(prefix) {
			continue
		}
		inner = inner[len(prefix):]
		sent, there := dug(w.sent, inner)
		text, literal := literalOf(sent)
		if !there || !literal || slices.ContainsFunc(held[placeOf(leaf.Where)], func(kept any) bool { return config.Equal(kept, leaf.Value) }) {
			continue
		}
		h, err := hold(cfg, leaf.Path, text)
		if err != nil {
			return holdings, err
		}
		holdings = append(holdings, h)
		w.sent, w.value = replacedAt(w.sent, inner, h.held.Kept), replacedAt(w.value, inner, h.held.Kept)
		w.inEnv = w.inEnv || h.held.Kept == nil && len(inner) == 0
	}
	return holdings, nil
}

// Makes the writes as one change through the settings given, which hear the notes of the owners of the keys: every masked copy of a key
// refused first, then every new key kept in a .env, then every write checked again and made, one alone as Keep makes it and several as
// KeepAll does, so a refusal of one leaves every setting and every .env as it was. What the writes said of the keys kept in a .env
func writeAll(cfg *config.Config, writes []*write) ([]string, error) {
	var live []*write
	for _, w := range writes {
		if !w.changes {
			continue
		}
		err := credential.Refuse(w.value, func() any { return heldAt(cfg, w.setting.Key) }, config.Parts(w.setting.Key), credentialAt(cfg, true))
		if err != nil {
			return nil, refusal(err, connect.CodeInvalidArgument)
		}
		live = append(live, w)
	}
	var holdings []holding
	for _, w := range live {
		routed, err := w.route(cfg)
		holdings = append(holdings, routed...)
		if err != nil {
			return nil, refusal(undo(cfg, holdings, err), connect.CodeInvalidArgument)
		}
		if len(routed) == 0 {
			continue
		}
		if err := w.check(); err != nil {
			return nil, refusal(undo(cfg, holdings, err), connect.CodeInvalidArgument)
		}
	}
	plans := make([]*config.Plan, len(live))
	for i, w := range live {
		plans[i] = cfg.Plan(w.whole, w.inside, w.setting.Key, w.sent, w.checked, w.located)
	}
	var err error
	switch len(plans) {
	case 0:
	case 1:
		err = plans[0].Keep()
	default:
		err = config.KeepAll(plans...)
	}
	if err != nil {
		return nil, refusal(undo(cfg, holdings, err), connect.CodeFailedPrecondition)
	}
	notes := make([]string, len(holdings))
	for i, h := range holdings {
		notes[i] = heldNote(cfg, h)
	}
	return notes, nil
}

// The writes a mapping sent for the section under the key comes to: one for each name, a setting of the section or of a section under it,
// or a part of a table one of them names, and a mapping under the name of a section under it walked into that section. A name that is
// none of those refuses the whole write, and so does a setting the mapping names twice. A name the mapping leaves out keeps its value, and
// null puts a setting's default back
func (s *service) sectionWrites(cfg *config.Config, key string, sent map[string]any) ([]*write, error) {
	var writes []*write
	seen := map[string]bool{}
	var walk func(key string, sent map[string]any) error
	walk = func(key string, sent map[string]any) error {
		for _, name := range sortedKeys(sent) {
			at, item := key+"."+name, sent[name]
			w, _, ok := target(cfg, at)
			if !ok {
				section, isSection := cfg.Section(at)
				if !isSection {
					return s.unknown(cfg, at, true)
				}
				inner, mapping := item.(map[string]any)
				if !mapping {
					return sectionRefusal(cfg, section, at)
				}
				if err := walk(section.Key, inner); err != nil {
					return err
				}
				continue
			}
			if seen[strings.ToLower(w.setting.Key)] {
				return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("The value names %s twice. Nothing was changed, so name it once.",
					w.setting.Key))
			}
			seen[strings.ToLower(w.setting.Key)] = true
			if err := w.prepare(cfg, item); err != nil {
				return err
			}
			writes = append(writes, &w)
		}
		return nil
	}
	if err := walk(key, sent); err != nil {
		return nil, err
	}
	return writes, nil
}

// Saves a variable of the profile's .env typed for config set: a masked copy of a key refused, the value cleaned as the .env keeps it, the
// copies of it at the top of the settings file taken out, and for a credential what else holds it told
func (s *service) putEnv(cfg *config.Config, key, text string) (*configv1.PutResponse, error) {
	name := strings.ToUpper(key)
	declared := s.providerKey(name) || settingSecret(cfg, name)
	old := cfg.Dotenv()[name]
	if err := credential.EnvRefusal(name, text, declared, old, cfg.Getenv(name)); err != nil {
		return nil, refusal(err, connect.CodeInvalidArgument)
	}
	// The copies at the top of the settings file go after the .env is written, so a file a write would replace that does not read or
	// parse refuses the write before the .env changes
	if err := cfg.Writable(key); err != nil {
		return nil, refusal(err, connect.CodeFailedPrecondition)
	}
	value, warning := credential.EnvValue(name, text, declared)
	if err := cfg.SaveEnv(name, value); err != nil {
		return nil, refusal(err, connect.CodeInvalidArgument)
	}
	if _, err := dropCopies(cfg, key); err != nil {
		return nil, refusal(err, connect.CodeFailedPrecondition)
	}
	shown := name
	if s.credentialKey(key) {
		if err := s.credentials.Saved(cfg, name, old, value); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		shown = key
	}
	return &configv1.PutResponse{Key: shown, Destination: cfg.EnvPath(), Env: true, Warning: warning}, nil
}

func (s *service) Put(ctx context.Context, request *configv1.PutRequest) (*configv1.PutResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key, text := request.GetKey(), request.GetValue()
	if system := cfg.ManagedSystem(); system != "" {
		return nil, refusal(&config.LockedError{By: config.ByPackageManager, Source: system}, connect.CodePermissionDenied)
	}
	if err := spelling(key); err != nil {
		return nil, err
	}
	if locked := cfg.Lock(key); locked != nil {
		return nil, refusal(locked, connect.CodePermissionDenied)
	}
	if s.envKey(cfg, key) {
		return s.putEnv(cfg, key, text)
	}
	// What the owners of the keys say of the writes they make, which the answer carries as its warning
	var notes []string
	noted := cfg.Noting(func(note string) { notes = append(notes, note) })
	w, verbatim, ok := target(cfg, key)
	if !ok {
		section, isSection := cfg.Section(key)
		if !isSection {
			return nil, s.unknown(cfg, key, true)
		}
		return s.putSection(noted, &notes, section, key, text)
	}
	value, err := typed(w.setting, verbatim, text)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	if err := w.prepare(cfg, value); err != nil {
		return nil, err
	}
	held, err := writeAll(noted, []*write{&w})
	if err != nil {
		return nil, err
	}
	saved := cfg.Stored(w.setting.Key)
	if saved == nil && w.inEnv {
		saved = cfg.Written(w.setting.Key)
	}
	words, err := shownWords(shielded(w.setting, saved, credential.Secret(w.setting.Key)))
	if err != nil {
		return nil, err
	}
	destination, err := cfg.Destination(w.setting.Key)
	if err != nil {
		return nil, err
	}
	return &configv1.PutResponse{Key: w.setting.Key, Shown: words, Destination: destination, Note: strings.Join(held, " "),
		Warning: strings.Join(notes, " ")}, nil
}

// Saves a mapping typed for a section as one write of the settings it names, refusing any other value: the section as the command then
// shows it, masked
func (s *service) putSection(cfg *config.Config, notes *[]string, section config.Section, key, text string) (*configv1.PutResponse, error) {
	value, err := typed(config.Setting{Key: section.Key}, false, text)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	sent, mapping := value.(map[string]any)
	if !mapping {
		return nil, sectionRefusal(cfg, section, key)
	}
	writes, err := s.sectionWrites(cfg, section.Key, sent)
	if err != nil {
		return nil, err
	}
	held, err := writeAll(cfg, writes)
	if err != nil {
		return nil, err
	}
	words, err := shownWords(sectionShielded(cfg, section.Key, cfg.Stored(section.Key)))
	if err != nil {
		return nil, err
	}
	destination, err := cfg.Destination(section.Key)
	if err != nil {
		return nil, err
	}
	return &configv1.PutResponse{Key: section.Key, Shown: words, Destination: destination, Note: strings.Join(held, " "),
		Warning: strings.Join(*notes, " ")}, nil
}

// Value as the command says it saved it, null for nothing
func shownWords(shown any) (string, error) {
	if shown == nil {
		return "null", nil
	}
	return encode(shown)
}

// A variable of the .env a value kept a key in, found before the value is removed: its name, the key that read it, the profiles whose
// .env holds it, and whether the setting reads it as its own variable rather than by a reference
type routedVariable struct {
	name, key string
	profiles  []string
	own       bool
	// Key the unset removes, every setting under which goes with it
	gone string
}

// Whether the variable is one of the names Hold keeps the key of a part in, the part's own name being given: that name, or that name with
// _2, _3 or a later number after it
func derived(own, name string) bool {
	if name == own {
		return true
	}
	number, ok := strings.CutPrefix(name, own+"_")
	n, err := strconv.Atoi(number)
	return ok && err == nil && n >= 2 && strconv.Itoa(n) == number
}

// The variables of the .env the value under the key kept keys in, as Hold kept them: each part that reads one whole reference to the
// variable Hold names for its key, and a setting that is a secret and reads its own variable, which the profile's .env holds
func routedVariables(cfg *config.Config, key string, setting config.Setting, known bool) []routedVariable {
	var out []routedVariable
	every := func([]string) bool { return true }
	for _, leaf := range credential.Leaves(heldAt(cfg, key), config.Parts(key), every) {
		text, ok := leaf.Value.(string)
		if !ok || !config.Reference(text) {
			continue
		}
		name := text[2 : len(text)-1]
		if derived(credential.Variable(cfg.Key(leaf.Path)), name) {
			out = append(out, routedVariable{name: name, key: leaf.Path, profiles: profilesOf(cfg, leaf.Path)})
		}
	}
	// The settings the value is of: the setting, or every setting of the section or the part under the key
	owned := []config.Setting{setting}
	if !known {
		owned = nil
		below := strings.ToLower(key) + "."
		for _, section := range cfg.Sections() {
			for _, each := range section.Settings {
				if strings.HasPrefix(strings.ToLower(each.Key), below) {
					owned = append(owned, each)
				}
			}
		}
	}
	for _, each := range owned {
		if !each.Secret || len(each.Env) == 0 || !config.EnvName(each.Env[0]) {
			continue
		}
		name := each.Env[0]
		value, kept := cfg.Dotenv()[name]
		if !kept || slices.ContainsFunc(out, func(r routedVariable) bool { return r.name == name }) {
			continue
		}
		// Hold wrote the key into this profile's .env and into those of the other profiles that read the setting from the file they share; a
		// profile whose .env holds another value under the variable set it itself
		var profiles []string
		for _, profile := range profilesOf(cfg, each.Key) {
			if held, ok := profileOf(cfg, profile).Dotenv()[name]; profile == cfg.Profile() || ok && held == value {
				profiles = append(profiles, profile)
			}
		}
		out = append(out, routedVariable{name: name, key: each.Key, profiles: profiles, own: true, gone: key})
	}
	return out
}

// Takes out of each .env the variables the removed value kept keys in that nothing else reads, and says what it did: a variable another key
// refers to, or another setting reads as its own, stays
func release(cfg *config.Config, routed []routedVariable) []string {
	var said []string
	for _, r := range routed {
		var readers []string
		for _, profile := range r.profiles {
			readers = append(readers, profileOf(cfg, profile).Readers(r.name)...)
		}
		if r.own {
			for _, section := range cfg.Sections() {
				for _, setting := range section.Settings {
					removed := setting.Key == r.key || strings.HasPrefix(strings.ToLower(setting.Key), strings.ToLower(r.gone)+".")
					if !removed && slices.Contains(setting.Env, r.name) {
						readers = append(readers, setting.Key)
					}
				}
			}
		}
		slices.Sort(readers)
		readers = slices.Compact(readers)
		where := "the keys file of every profile"
		if len(r.profiles) == 1 {
			where = filepath.Clean(profileOf(cfg, r.profiles[0]).EnvPath())
		}
		if len(readers) > 0 {
			verb := "reads"
			if len(readers) > 1 {
				verb = "read"
			}
			said = append(said, fmt.Sprintf("%s stays in %s, because %s still %s it.", r.name, where, strs.And(readers), verb))
			continue
		}
		var failed []string
		for _, profile := range r.profiles {
			if _, err := profileOf(cfg, profile).RemoveEnv(r.name); err != nil {
				failed = append(failed, sentence(err.Error()))
			}
		}
		if len(failed) > 0 {
			said = append(said, fmt.Sprintf("%s, which held the key of %s, could not be taken out of %s: %s", r.name, r.key, where,
				strings.Join(failed, " ")))
			continue
		}
		said = append(said, fmt.Sprintf("%s, which held the key of %s, was taken out of %s, as nothing else reads it.", r.name, r.key, where))
	}
	return said
}

// Text as a sentence ends, with a period after it unless it ends in one, a question mark or an exclamation mark
func sentence(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || strings.ContainsAny(text[len(text)-1:], ".?!") {
		return text
	}
	return text + "."
}

func (s *service) Unset(ctx context.Context, request *configv1.UnsetRequest) (*configv1.UnsetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetKey()
	if system := cfg.ManagedSystem(); system != "" {
		return nil, refusal(&config.LockedError{By: config.ByPackageManager, Source: system}, connect.CodePermissionDenied)
	}
	if locked := cfg.Lock(key); locked != nil {
		return nil, refusal(locked, connect.CodePermissionDenied)
	}
	if s.envKey(cfg, key) {
		name := strings.ToUpper(key)
		old := cfg.Dotenv()[name]
		// A settings file whose copies of the variable would go too, that does not read or parse, refuses before the .env changes
		if err := cfg.Writable(key); err != nil {
			return nil, refusal(err, connect.CodeFailedPrecondition)
		}
		removed, err := cfg.RemoveEnv(name)
		if err != nil {
			return nil, refusal(err, connect.CodeInvalidArgument)
		}
		dropped, err := dropCopies(cfg, key)
		if err != nil {
			return nil, refusal(err, connect.CodeFailedPrecondition)
		}
		scrubbed := false
		if s.credentialKey(key) {
			if scrubbed, err = s.credentials.Removed(cfg, name, old); err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
			}
		}
		// The keys whose references name the variable stand for nothing once nothing sets it
		note := ""
		if readers := cfg.Readers(name); len(readers) > 0 && strings.TrimSpace(cfg.Getenv(name)) == "" {
			if len(readers) == 1 {
				note = fmt.Sprintf("%s still reads %s and takes its default until it is set again.", readers[0], name)
			} else {
				note = fmt.Sprintf("%s still read %s and take their defaults until it is set again.", strs.And(readers), name)
			}
		}
		return &configv1.UnsetResponse{Found: removed || dropped || scrubbed, Destination: cfg.EnvPath(), Note: note}, nil
	}
	_, setting, known := cfg.Setting(key)
	if known {
		key = setting.Key
	} else {
		_, _, under := cfg.Under(key)
		_, section := cfg.Section(key)
		if !under && !section && cfg.Stored(key) == nil {
			return nil, s.unknown(cfg, key, true)
		}
		key = cfg.Key(key)
	}
	destination, err := cfg.Destination(key)
	if err != nil {
		return nil, err
	}
	// A config.yaml that does not read or parse is refused before anything else is said of the key, as removing it would replace the file
	if err := cfg.Writable(key); err != nil {
		return nil, refusal(err, connect.CodeFailedPrecondition)
	}
	// The variables the value kept its keys in are found before it goes, and those nothing else reads go with it
	routed := routedVariables(cfg, key, setting, known)
	holds := cfg.Holds(key)
	if !holds && len(routed) == 0 {
		return &configv1.UnsetResponse{Destination: destination}, nil
	}
	if holds {
		if err := cfg.Change(key, nil); err != nil {
			return nil, refusal(err, connect.CodeFailedPrecondition)
		}
	}
	return &configv1.UnsetResponse{Found: true, Destination: destination, Note: strings.Join(release(cfg, routed), " ")}, nil
}

func (s *service) Files(ctx context.Context, request *configv1.FilesRequest) (*configv1.FilesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	shared, own := cfg.Files()
	host, _ := os.Hostname()
	response := &configv1.FilesResponse{Shared: shared, Own: own, Env: cfg.EnvPath(), Profile: cfg.Profile(), ManagedDir: config.ManagedDir(),
		ManagedKeys: cfg.ManagedKeys(), ManagedSystem: cfg.ManagedSystem(), Remote: cfg.RemoteState(), Host: host}
	if own != "" {
		response.Backups, response.OwnExists = config.BackupsDir(own), fsx.Exists(own)
	}
	response.EnvExists, response.SharedExists = fsx.Exists(response.Env), fsx.Exists(shared)
	for name := range cfg.ManagedEnv() {
		response.ManagedEnv = append(response.ManagedEnv, name)
	}
	slices.Sort(response.ManagedEnv)
	return response, nil
}

// Path of one of the profile's config files, refused for any other
func (s *service) file(cfg *config.Config, path string) (string, error) {
	shared, own := cfg.Files()
	if path != shared && (own == "" || path != own) {
		return "", connect.NewError(connect.CodePermissionDenied, path+" is not one of this profile's settings files.")
	}
	return path, nil
}

func (s *service) Read(ctx context.Context, request *configv1.ReadRequest) (*configv1.ReadResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	path, err := s.file(cfg, request.GetPath())
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &configv1.ReadResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	return &configv1.ReadResponse{Text: string(data), Exists: true}, nil
}

// Settings a config file holds as YAML reads them, nil for a file that is not there or does not parse
func parsedFile(path string) any {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var tree any
	if yaml.Unmarshal(data, &tree) != nil {
		return nil
	}
	return tree
}

// Saves an edited config file and reads the settings again, saying what is wrong with it when it does not parse. A text that parses and
// puts a masked copy of a key where a key is kept, which the file on disk does not hold there, is refused and nothing is written
func (s *service) Write(ctx context.Context, request *configv1.WriteRequest) (*configv1.WriteResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if locked := cfg.EditLock(); locked != nil {
		return nil, refusal(locked, connect.CodePermissionDenied)
	}
	if cfg.Ignored() {
		return nil, refusal(&config.IgnoredError{}, connect.CodeFailedPrecondition)
	}
	path, err := s.file(cfg, request.GetPath())
	if err != nil {
		return nil, err
	}
	text := []byte(request.GetText())
	var tree any
	if yaml.Unmarshal(text, &tree) == nil {
		if err := credential.Refuse(tree, func() any { return parsedFile(path) }, nil, credentialAt(cfg, true)); err != nil {
			return nil, refusal(err, connect.CodeInvalidArgument)
		}
	}
	shared, _ := cfg.Files()
	if _, err := cfg.Rewrite(path == shared, text, false); err != nil {
		return nil, refusal(err, connect.CodeFailedPrecondition)
	}
	return &configv1.WriteResponse{Problem: problem(text)}, nil
}

// Makes a config file of the profile that is not there yet from the example of its scope. An install a package manager keeps is refused,
// and so is a run that leaves the settings files out
func (s *service) Seed(ctx context.Context, request *configv1.SeedRequest) (*configv1.SeedResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if locked := cfg.EditLock(); locked != nil {
		return nil, refusal(locked, connect.CodePermissionDenied)
	}
	if cfg.Ignored() {
		return nil, refusal(&config.IgnoredError{}, connect.CodeFailedPrecondition)
	}
	path, err := s.file(cfg, request.GetPath())
	if err != nil {
		return nil, err
	}
	if fsx.Exists(path) {
		return &configv1.SeedResponse{}, nil
	}
	shared, _ := cfg.Files()
	text, err := cfg.Example(path == shared)
	if err != nil {
		return nil, err
	}
	seeded, err := cfg.Rewrite(path == shared, text, true)
	if err != nil {
		return nil, refusal(err, connect.CodeFailedPrecondition)
	}
	return &configv1.SeedResponse{Seeded: seeded}, nil
}

// What is wrong with the text of an edited config file, empty when it parses to a mapping of settings. The settings themselves are read
// again at their next read, as the version of the file changed
func problem(text []byte) string {
	if err := config.Problem(text); err != nil {
		return strings.TrimPrefix(err.Error(), "yaml: ")
	}
	return ""
}

func (s *service) Check(ctx context.Context, request *configv1.CheckRequest) (*configv1.CheckResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &configv1.CheckResponse{}
	index := map[string]*configv1.Variable{}
	// The variables the kinds of provider that sign in with a key declare, then those the settings read, each once
	for _, declared := range s.providers.Variables() {
		variable := &configv1.Variable{Name: declared.Name, Set: cfg.Getenv(declared.Name) != "", Secret: declared.Secret, About: declared.About,
			Prompt: declared.Prompt, SignupUrl: declared.SignupURL, Advanced: true, Kind: declared.Kind}
		index[declared.Name] = variable
		response.Optional = append(response.Optional, variable)
	}
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if setting.Internal {
				continue
			}
			for _, name := range setting.Env {
				variable := index[name]
				if variable == nil {
					variable = &configv1.Variable{Name: name, Set: cfg.Getenv(name) != ""}
					index[name] = variable
					response.Optional = append(response.Optional, variable)
				}
				variable.Settings = append(variable.Settings, setting.Key)
				variable.Secret = variable.Secret || setting.Secret
			}
		}
	}
	// A config file that does not parse is said first, as everything it holds is left out until it is fixed
	shared, own := cfg.Files()
	for _, path := range []string{shared, own} {
		data, err := os.ReadFile(path)
		if path == "" || errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			response.Diagnostics = append(response.Diagnostics, fmt.Sprintf("%s can't be read: %v.", path, err))
		} else if trouble := problem(data); trouble != "" {
			response.Diagnostics = append(response.Diagnostics, fmt.Sprintf("%s has a formatting error: %s. Until it is fixed, icebath uses the last "+
				"settings that worked.", path, trouble))
		}
	}
	// Every key the files hold is looked up in the sections as they stand now, those that come and go made once for all of them
	reading := cfg.Reading()
	inactive, strays := s.inactive(reading)
	response.Diagnostics, response.Strays = append(response.Diagnostics, inactive...), strays
	// What the tools of the places come to as saved, and the chat apps that could connect but are turned off
	response.Diagnostics = append(response.Diagnostics, s.places.Problems(reading)...)
	if idle, ok := s.apps.(Idle); ok {
		idle.Idle(reading, func(title string) {
			response.Diagnostics = append(response.Diagnostics, fmt.Sprintf("%s has what it needs to connect, but it is turned off. Turn it on in "+
				"/gateway if you want it to connect.", title))
		})
	}
	return response, nil
}

// Non-provider tool credentials config show lists by the variable holding each
var shownKeys = [][2]string{{"VOICE_TOOLS_OPENAI_KEY", "OpenAI speech"}, {"EXA_API_KEY", "Exa"},
	{"PARALLEL_API_KEY", "Parallel"}, {"FIRECRAWL_API_KEY", "Firecrawl"}, {"TAVILY_API_KEY", "Tavily"}, {"PERPLEXITY_API_KEY", "Perplexity"},
	{"BROWSERBASE_API_KEY", "Browserbase"}, {"BROWSER_USE_API_KEY", "Browser Use"}, {"FAL_KEY", "FAL"}}

func (s *service) Show(ctx context.Context, request *configv1.ShowRequest) (*configv1.ShowResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &configv1.ShowResponse{}
	if exe, err := os.Executable(); err == nil {
		response.Install = filepath.Dir(fsx.Resolved(exe))
	}
	key := func(label, value string) *configv1.Shown {
		return &configv1.Shown{Label: label, Value: redact.Short(value), Set: value != ""}
	}
	seenEnv := map[string]bool{}
	for _, spec := range s.providers.Specs() {
		if spec.Hidden || len(spec.KeyEnvNames()) == 0 {
			continue
		}
		found := ""
		for _, name := range spec.KeyEnvNames() {
			if value := cfg.Getenv(name); value != "" {
				found = value
				break
			}
		}
		if found == "" {
			continue
		}
		label := cmp.Or(spec.DisplayName, spec.Name)
		if !seenEnv[label] {
			seenEnv[label] = true
			response.Keys = append(response.Keys, key(label, found))
		}
	}
	for _, row := range shownKeys {
		response.Keys = append(response.Keys, key(row[1], cfg.Getenv(row[0])))
	}
	// Every chat app of the profile, set up once the profile has it turned on and holds what the app needs to connect
	s.apps.Apps(cfg, func(title string, set bool) {
		response.Platforms = append(response.Platforms, &configv1.Shown{Label: title, Set: set})
	})
	if section, ok := cfg.Section(skillsconfig.Values); ok {
		for _, setting := range section.Settings {
			// Each value as it is written, a secret masked as the listing masks it, never the variable a reference names
			shown := &configv1.Shown{Label: setting.Title, Owner: setting.Skill}
			if value := cfg.Written(setting.Key); config.Truthy(value) {
				shown.Value, shown.Set = fmt.Sprint(config.Masked(setting, value)), true
			}
			response.Skills = append(response.Skills, shown)
		}
	}
	return response, nil
}

// What the saved settings leave inactive: keys of no setting, keys in the file of the other scope, values their setting refuses or reads
// otherwise than they are written, entries of a table nothing reads, and values an environment variable or the administrator decide
// instead. Then the keys of no setting Remote Config holds for the profile, which have no file to take them out of. Then every variable
// that decides a setting with a value the setting does not take
func (s *service) inactive(cfg *config.Config) (out, strays []string) {
	shared, own := cfg.Files()
	inFile := [2]string{"Remove it in Settings files in /settings.", "Remove them in Settings files in /settings."}
	ownPlace, ownEdit := own, inFile
	if ownPlace == "" {
		ownPlace, ownEdit = "The remote settings", [2]string{"Check in Settings files in /settings removes it.",
			"Check in Settings files in /settings removes them."}
	}
	for _, scope := range []struct {
		global bool
		place  string
		// What takes away one key no setting reads, and several
		edit [2]string
	}{{true, shared, inFile}, {false, ownPlace, ownEdit}} {
		held := cfg.Held(scope.global)
		var walk func(m map[string]any, prefix string)
		walk = func(m map[string]any, prefix string) {
			for _, name := range sortedKeys(m) {
				key, value := prefix+name, m[name]
				_, setting, known := cfg.Setting(key)
				child, table := value.(map[string]any)
				switch {
				case known:
					out = append(out, s.misfit(cfg, scope.place, setting, value, scope.global)...)
				case table && s.registered(cfg, key):
					walk(child, key+".")
				default:
					found := leaves(key, value)
					out = append(out, stray(scope.place, scope.edit, found))
					if !scope.global && own == "" {
						strays = append(strays, found...)
					}
				}
			}
		}
		walk(held, "")
	}
	return append(out, variableLines(cfg)...), strays
}

// Line for each setting a variable decides with a value the setting does not take whole, or its owner refuses, as the reader reads it
func variableLines(cfg *config.Config) []string {
	var out []string
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			source, variable := cfg.Source(setting)
			if source != config.FromEnvironment {
				continue
			}
			detail := ""
			if cfg.Invalid(setting) {
				detail = cfg.Unusable(setting)
			} else {
				// What the reader takes, as the setting checks it and then its owner, as the doctor asks it
				taken, _, _ := setting.Taken(cfg.Getenv(variable))
				checked, err := setting.Check(taken)
				if err == nil {
					err = cfg.Refused(setting.Key, checked)
				}
				if err != nil {
					detail = err.Error()
				}
			}
			if detail == "" {
				continue
			}
			out = append(out, fmt.Sprintf("%s sets %s to a value it does not take. %s Change %s in %s or in the environment icebath starts in, or "+
				"remove it.", variable, setting.Key, sentence(detail), variable, filepath.Clean(cfg.EnvPath())))
		}
	}
	return out
}

// Line naming the keys of a file that no setting declares, which nothing reads, and what takes one of them away and what takes several
func stray(place string, edit [2]string, keys []string) string {
	if len(keys) == 1 {
		return fmt.Sprintf("%s contains %s, which is not a setting and is ignored. %s", place, keys[0], edit[0])
	}
	return fmt.Sprintf("%s holds keys that are not settings, so nothing reads them: %s. %s", place, strings.Join(keys, ", "), edit[1])
}

// Full keys of the values a value of tables holds at its ends, the key itself for a value that is no table
func leaves(key string, value any) []string {
	table, ok := value.(map[string]any)
	if !ok || len(table) == 0 {
		return []string{key}
	}
	var keys []string
	for _, name := range sortedKeys(table) {
		keys = append(keys, leaves(key+"."+name, table[name])...)
	}
	return keys
}

// Whether a section is registered under the key at the top
func (s *service) registered(cfg *config.Config, key string) bool {
	_, ok := cfg.Section(key)
	return ok
}

// What leaves one stored value of a setting inactive, or makes it read otherwise than it is written: the file of the other scope, what the
// reader makes of the value, the entries of a table nothing reads or reads as empty, a reference in it that stands for nothing, and a pin
// or a variable that decides the setting instead
func (s *service) misfit(cfg *config.Config, place string, setting config.Setting, value any, global bool) []string {
	if shared := cfg.Global(setting.Key); shared != global {
		where := "the profile's own settings file"
		if shared {
			where = "the settings file every profile shares"
		}
		return []string{fmt.Sprintf("%s contains %s, which only takes effect in %s.", place, setting.Key, where)}
	}
	out := judged(cfg, place, setting.Key, setting, value)
	if setting.Kind() == config.Table && setting.Entry != nil {
		out = append(out, entryLines(cfg, place, setting, value)...)
	}
	switch source, variable := cfg.Source(setting); source {
	case config.FromManaged:
		where := filepath.Join(config.ManagedDir(), "config.yaml")
		if declarer, ok := cfg.Declarer(); ok {
			where = strs.Filled(declarer.Settings, where)
		}
		out = append(out, fmt.Sprintf("%s sets %s, but %s sets it in %s. The value here has no effect.", place, setting.Key,
			strs.Lower(cfg.Pinner()), where))
	case config.FromEnvironment:
		out = append(out, fmt.Sprintf("%s sets %s, but the environment variable %s wins. The value here has no effect.", place, setting.Key, variable))
	}
	return out
}

// What a stored value comes to for the setting or declared field under the key: the reader's verdict on it, unless a reference in it
// stands for nothing, which counts as not set so the default applies in its place
func judged(cfg *config.Config, place, key string, setting config.Setting, value any) []string {
	missing := cfg.Unresolved(setting, value)
	if len(missing) == 0 {
		return misread(cfg, place, key, setting, value)
	}
	return []string{fmt.Sprintf("%s sets %s with a reference that stands for nothing, so the default applies. %s", place, key,
		cfg.Note(setting, missing))}
}

// The kind of value a list or a table setting holds, as a line says it
func containerName(setting config.Setting) string {
	if setting.Kind() == config.Table {
		return "set of named values"
	}
	return "list"
}

// What the reader makes of a value the setting holds, said where it is not what the file says: a list or a table written as one text the
// reader takes, which works, text in the shape of a list or a table the reader can't take, so the default applies, a value the setting
// can't take, and a value its owner refuses
func misread(cfg *config.Config, place, key string, setting config.Setting, value any) []string {
	text, isText := value.(string)
	container := setting.Kind() == config.List || setting.Kind() == config.Table
	taken, set, whole := setting.Taken(cfg.Expanded(value))
	if set && whole {
		var out []string
		if isText && container {
			counted := ""
			switch items := taken.(type) {
			case []any:
				counted = strs.Count(len(items), "item")
			case map[string]any:
				counted = strs.Count(len(items), "entry")
			}
			out = append(out, fmt.Sprintf("%s writes %s as one text, which icebath reads as %s. Writing it as a %s in the file keeps it plain to "+
				"read.", place, key, counted, containerName(setting)))
		}
		// The owner of the key judges what the reader reads, as the doctor asks it
		checked, _ := setting.Check(taken)
		if err := cfg.Refused(key, checked); err != nil {
			out = append(out, fmt.Sprintf("%s sets %s to %v, which can't be used. %s", place, key, shownValue(setting, value), err.Error()))
		}
		return out
	}
	if isText && container && structured(text) {
		var parsed any
		if yaml.Unmarshal([]byte(text), &parsed) == nil && fits(setting, parsed) {
			if _, err := setting.Check(parsed); err == nil {
				return []string{fmt.Sprintf("%s sets %s to the text %s, which icebath can't read as a %s, so it uses the default. Write it as a %s "+
					"in the file, without the quotes.", place, key, strconv.Quote(text), containerName(setting), containerName(setting))}
			}
		}
	}
	reason := ""
	if _, err := setting.Check(value); err != nil {
		reason = err.Error()
	} else if takes := setting.Takes(); takes != "" {
		reason = sentence(cmp.Or(setting.Title, key) + " takes " + takes)
	} else {
		reason = "icebath can't read it whole."
	}
	return []string{fmt.Sprintf("%s sets %s to %v, which can't be used. %s", place, key, shownValue(setting, value), reason)}
}

// Whether a parsed value is of the kind of value a list or a table setting holds
func fits(setting config.Setting, value any) bool {
	switch value.(type) {
	case []any:
		return setting.Kind() == config.List
	case map[string]any:
		return setting.Kind() == config.Table
	}
	return false
}

// The kind of a value as a line says it
func kindWord(value any) string {
	switch value.(type) {
	case string:
		return "text"
	case bool:
		return "a switch"
	case []any:
		return "a list"
	case map[string]any:
		return "a set of named values"
	}
	return "a number"
}

// What the entries of a table leave unread: an entry under a name that is none of those the table takes, an entry that is not the set of
// named values its fields are kept in, and each value of an entry its field can't take, an entry of one value judged as that value
func entryLines(cfg *config.Config, place string, table config.Setting, value any) []string {
	held, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	entry := table.Entry
	noun := strs.Plural(cmp.Or(entry.Noun, "entry"))
	var names []config.Option
	if entry.Names != nil {
		names = entry.Names()
	}
	var fields []string
	for _, field := range entry.Fields {
		if field.Key != "" {
			fields = append(fields, field.Key)
		}
	}
	var out []string
	for _, name := range sortedKeys(held) {
		item, at := held[name], table.Key+"."+config.Escape(name)
		if entry.Names != nil && !slices.ContainsFunc(names, func(option config.Option) bool {
			return option.Value == name || entry.IgnoreCase && strings.EqualFold(option.Value, name)
		}) {
			titles := make([]string, len(names))
			for i, option := range names {
				titles[i] = cmp.Or(option.Title, option.Value)
			}
			line := fmt.Sprintf("%s sets %s, which is not one of the %s, so nothing reads it.", place, at, noun)
			if len(titles) > 0 {
				line += fmt.Sprintf(" The %s are %s.", noun, someOf(titles))
			}
			out = append(out, line)
			continue
		}
		if field, single := one(table); single {
			field.Key = at
			out = append(out, judged(cfg, place, at, field, item)...)
			continue
		}
		if len(fields) == 0 || item == nil {
			continue
		}
		group, isGroup := item.(map[string]any)
		if !isGroup {
			out = append(out, fmt.Sprintf("%s sets %s to %s, and a %s is a set of named values such as %s, so icebath reads it as empty.", place,
				at, kindWord(item), cmp.Or(entry.Noun, "entry"), someOf(fields)))
			continue
		}
		out = append(out, fieldLines(cfg, place, table, config.Escape(name), entry, group)...)
	}
	return out
}

// What each declared field of one entry, or of a group of its fields, holds that the field can't take, found under the path of the entry
// inside the table
func fieldLines(cfg *config.Config, place string, table config.Setting, path string, entry *config.Entry, group map[string]any) []string {
	var out []string
	for _, name := range sortedKeys(group) {
		item := group[name]
		part, grouped, declared := entry.Declared(name)
		if !declared {
			continue
		}
		at := path + "." + config.Escape(name)
		if grouped {
			if inner, ok := item.(map[string]any); ok && part.Entry != nil {
				out = append(out, fieldLines(cfg, place, table, at, part.Entry, inner)...)
			}
			continue
		}
		field, ok := table.EntryField(at)
		if !ok {
			continue
		}
		out = append(out, judged(cfg, place, field.Key, field, item)...)
	}
	return out
}

// Value a diagnostic says a setting is set to, as written, with the credentials inside it masked as the commands mask them: a secret, and
// in a table or a list of records each part its setting declares a secret or names as a credential
func shownValue(setting config.Setting, value any) any {
	return shielded(setting, value, credential.Secret(setting.Key))
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
