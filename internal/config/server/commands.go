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
	"sync"
	"unicode"

	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/server"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// envShape matches the uppercase variable names Put and Set accept as variables of the profile .env file.
var envShape = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`) })

// namesShown caps how many setting names are listed before summarizing the remainder.
const namesShown = 8

// credentialKey reports whether a dot-free key is a credential .env variable, one a plugin declares, or a provider API key.
func (s *service) credentialKey(cfg *config.Config, key string) bool {
	return credential.EnvKey(key, cfg.CredentialNames()...) || !strings.Contains(key, ".") && s.providerKey(strings.ToUpper(key))
}

// providerKey reports whether name is declared as a secret key variable by a provider.
func (s *service) providerKey(name string) bool {
	variable, ok := s.providers.Declared(name)
	return ok && variable.Secret
}

// settingSecret reports whether any registered secret setting or table field reads env variable name.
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

// secretVariable reports whether a .env variable stores a secret by name, provider declaration, or secret setting binding.
func (s *service) secretVariable(cfg *config.Config, name string) bool {
	return credential.Secret(name, cfg.CredentialNames()...) || s.providerKey(name) || settingSecret(cfg, name)
}

// envKey reports whether key targets a .env variable rather than a YAML config setting.
func (s *service) envKey(cfg *config.Config, key string) bool {
	if strings.Contains(key, ".") || !config.EnvName(key) {
		return false
	}
	upper := strings.ToUpper(key)
	if envShape().MatchString(key) || credential.EnvKey(key, cfg.CredentialNames()...) {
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

// redacted returns value with credential scalars masked while preserving variable references.
// Strings and numbers under a credential path are masked, booleans remain unmasked, and list items inherit secret status.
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

// shield masks credentials in displayed setting values using declared entry/record/group schemas and common credential key names,
// abbreviating secret text while preserving variable references.
type shield struct{}

var told shield

// filled reports whether value is non-empty (non-empty string, non-empty slice or map, or any non-nil scalar).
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

// shielded returns value with credentials masked according to setting's schema or key name, including table entries and list records.
func shielded(setting config.Setting, value any, secret bool) any {
	return told.value(setting, value, secret)
}

// value masks credentials within setting's value, inspecting table entries and list records by entry schema and masking scalars directly.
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

// one returns the unnamed single-value field of table, or false if the table uses named fields or has no fields.
func one(table config.Setting) (config.Setting, bool) {
	if table.Entry == nil || len(table.Entry.Fields) != 1 || table.Entry.Fields[0].Key != "" {
		return config.Setting{}, false
	}
	return table.Entry.Fields[0], true
}

// entry masks credentials within a table entry, list record, or field group according to declared field schemas and key names.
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

// partShielded masks credentials in a nested value at path inside table using the table and field schema declarations.
func partShielded(table config.Setting, path string, value any, secret bool) any {
	name, rest, more := config.Cut(path)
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

// entryShielded masks credentials in a nested value at path inside a single table entry.
func entryShielded(table config.Setting, path string, value any, secret bool) any {
	name, rest, more := config.Cut(path)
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

// sectionShielded masks credentials across all settings and nested subsections under key, falling back to key-name matching for undeclared keys.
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

// holdsSettings reports whether key matches a registered section or is a parent prefix of any registered setting.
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

// block formats lists and maps in YAML and scalar values as plain text.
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

// unknown returns a NotFound error for an unrecognized key, suggesting a close match when available.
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

// nearest returns the closest registered setting key for an unrecognized key, or "".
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

// strayNote explains that an unrecognized config file key is ignored and suggests a close match if any.
func strayNote(cfg *config.Config, key string) string {
	note := key + " is not a recognized setting, so icebath ignores it. The value shown comes from your settings file."
	if near := nearest(cfg, key); near != "" {
		note += " Did you mean " + near + "?"
	}
	return note
}

// sectionSettings lists setting keys under section relative to section.Key, falling back to internal keys if none are user-facing.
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

// someOf formats up to namesShown names, summarizing any remainder.
func someOf(names []string) string {
	if len(names) <= namesShown {
		return strs.And(names)
	}
	return strings.Join(names[:namesShown], ", ") + " and " + strs.Number(float64(len(names)-namesShown)) + " more"
}

// sectionRefusal rejects assigning a scalar or non-map value directly to a section key, listing valid child keys.
func sectionRefusal(cfg *config.Config, section config.Section, key string) error {
	names := sectionSettings(cfg, section)
	if len(names) == 0 {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s is a section and cannot take a single value. Nothing was "+
			"changed.", key))
	}
	return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s is a section of %s and cannot take a single value. Nothing was changed. "+
		"Set one of its settings instead, such as %s. Settings: %s.", key, strs.Count(len(names), "setting"),
		section.Key+"."+names[0], someOf(names)))
}

// spelling validates that key has no surrounding whitespace or empty dot-separated segments.
func spelling(key string) error {
	trimmed := strings.TrimFunc(key, unicode.IsSpace)
	if key != trimmed || trimmed == "" {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%q is not a valid setting key. A key cannot be empty or have surrounding spaces.", key))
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
	// Redact by key name unless a setting schema defines secret fields.
	shield := func(value any) any { return redacted(value, secret) }
	// Return written values (preserving ${VAR} references) unless Raw is requested.
	read, raw := cfg.Written, request.GetRaw()
	if raw {
		read = cfg.Get
	}
	// Setting used to resolve unresolved variable references.
	declared := config.Setting{}
	switch {
	case s.envKey(cfg, key):
		name := strings.ToUpper(key)
		value, found = cfg.LookupEnv(name)
		stale := cfg.Stored(key)
		if _, table := stale.(map[string]any); !found && stale != nil && !table {
			value, found = fmt.Sprint(stale), true
			note = fmt.Sprintf("%s comes from a copy in the settings file rather than the keys file. Setting it moves it into the keys file, and "+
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
		secret = credential.Secret(key, cfg.CredentialNames()...)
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

// dropCopies removes top-level scalar copies of env variable key from config.yaml files while keeping section maps intact.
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

// integer parses a YAML-style signed decimal integer with optional single underscores between digits.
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

// scalarWord returns the Go bool or nil value of a lower-case YAML scalar keyword and reports whether word is one.
func scalarWord(word string) (any, bool) {
	switch word {
	case "true", "yes", "on":
		return true, true
	case "false", "no", "off":
		return false, true
	case "null", "none", "~":
		return nil, true
	}
	return nil, false
}

// structured reports whether text starts with an inline JSON/YAML list or map delimiter.
func structured(text string) bool {
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{")
}

// typed parses Put text input by setting's kind (verbatim for Text/Choice, YAML/Split for List, or YAML scalars/containers).
func typed(setting config.Setting, known bool, text string) (any, error) {
	if known && (setting.Kind() == config.Text || setting.Kind() == config.Choice) {
		return text, nil
	}
	stripped := strings.TrimSpace(text)
	if value, ok := scalarWord(strings.ToLower(stripped)); ok {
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
		return nil, fmt.Errorf("Cannot parse value for %s as a list or map: %s. Nothing was changed. Fix the syntax, or quote the value "+
			"to save it as plain text.", setting.Key, detail)
	}
	switch parsed.(type) {
	case []any, map[string]any:
		return parsed, nil
	}
	return text, nil
}

// write stages a single setting or table-entry mutation through input normalization, mask restoration, and validation.
type write struct {
	setting config.Setting
	whole   config.Setting
	inside  string
	// section is the section whole sits in, which its domain and the domains of its fields resolve against
	section config.Section
	// known indicates a registered setting, or a declared field or value of a table entry, whose input is normalized and checked
	known                         bool
	sent, value, checked, located any
	changes                       bool
	// inEnv reports whether the secret moved to a dedicated .env variable and was removed from the config file.
	inEnv bool
}

// target resolves key to a write descriptor and reports whether string input should be preserved verbatim.
func target(cfg *config.Config, key string) (write, bool, bool) {
	section, setting, known := cfg.Setting(key)
	if known {
		return write{setting: setting, whole: setting, known: true, section: section}, true, true
	}
	table, path, under := cfg.Under(key)
	if !under {
		return write{}, false, false
	}
	section, _, _ = cfg.Setting(table.Key)
	w := write{whole: table, inside: path, section: section}
	if part, declared := table.Part(path); declared {
		// A declared entry value or field takes the schema the table declares for it, and its input is normalized and checked.
		part.Secret = part.Secret || table.Secret
		part.Empty = part.Empty || part.Blank()
		w.setting, w.known = part, true
		return w, true, true
	}
	// Undeclared table keys accept arbitrary values, keeping string input verbatim when the default is a string.
	w.setting = config.Setting{Key: cfg.Key(key), Default: config.Dig(table.DefaultValue(), path), Secret: table.Secret}
	_, verbatim := w.setting.Default.(string)
	return w, verbatim, true
}

// check validates w.value against setting rules and resolves path values.
func (w *write) check() error {
	w.checked, w.located = w.value, w.value
	if !w.known {
		return nil
	}
	checked, err := w.setting.Check(w.value)
	if err != nil {
		return invalid(err)
	}
	located, err := w.setting.Located(checked)
	if err != nil {
		return invalid(err)
	}
	w.checked, w.located = checked, located
	return nil
}

// invalid turns the reason a value is refused into an InvalidArgument error said as a whole sentence.
func invalid(err error) error {
	return connect.NewError(connect.CodeInvalidArgument, sentence(err.Error()))
}

// heldAt returns the raw value stored in the target scope's config file under key, or nil.
func heldAt(cfg *config.Config, key string) any {
	return config.Dig(cfg.Held(cfg.Global(key)), key)
}

// joinParts escapes literal dots in parts and joins them with '.'.
func joinParts(parts []string) string {
	escaped := make([]string, len(parts))
	for i, part := range parts {
		escaped[i] = config.Escape(part)
	}
	return strings.Join(escaped, ".")
}

// declaredSecret reports whether parts resolves to a secret setting or table field and whether it is schema-declared.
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

// numbered reports whether part consists only of ASCII digits.
func numbered(part string) bool {
	return part != "" && strings.Trim(part, "0123456789") == ""
}

// credentialAt returns a predicate checking whether a path is a credential by schema declaration (and optionally by key name).
func credentialAt(cfg *config.Config, names bool) func(parts []string) bool {
	return func(parts []string) bool {
		secret, declared := declaredSecret(cfg, parts)
		if !declared {
			return credential.Secret(joinParts(parts))
		}
		return secret || names && credential.Secret(joinParts(parts))
	}
}

// placeOf encodes a credential leaf location into a unique comparable key.
func placeOf(where []string) string {
	quoted := make([]string, len(where))
	for i, at := range where {
		quoted[i] = strconv.Quote(at)
	}
	return strings.Join(quoted, ".")
}

// dug traverses maps and slices inside value along parts, returning the element and whether it existed.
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

// replacedAt returns a shallow-copied value with the node at parts replaced by with.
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

// literalOf converts a non-blank, non-masked, non-reference scalar into a string for .env storage.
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

// profileOf returns cfg if profile matches it, or the named profile's Config otherwise.
func profileOf(cfg *config.Config, profile string) *config.Config {
	if profile == cfg.Profile() {
		return cfg
	}
	return cfg.In(profile)
}

// profilesOf returns the profiles that store the variable for key in .env (all profiles for shared keys).
func profilesOf(cfg *config.Config, key string) []string {
	if cfg.Global(key) {
		return cfg.Profiles()
	}
	return []string{cfg.Profile()}
}

// holding snapshots prior .env values before a Hold write so they can be rolled back if a subsequent write fails.
type holding struct {
	key    string
	held   config.Held
	before map[string]map[string]string
}

// hold extracts a literal secret into the affected profile .env files and snapshots prior values for rollback.
func hold(cfg *config.Config, key, text string) (holding, error) {
	before := map[string]map[string]string{}
	for _, profile := range profilesOf(cfg, key) {
		before[profile] = maps.Clone(profileOf(cfg, profile).Dotenv())
	}
	held, err := cfg.Hold(key, text)
	return holding{key: key, held: held, before: before}, err
}

// undo puts the .env variables holdings changed back as they were before, in reverse order, after refused, a Connect error, stopped the
// write, and returns refused, saying as well any variable it could not put back.
func undo(cfg *config.Config, holdings []holding, refused error) error {
	var failed []string
	for _, h := range slices.Backward(holdings) {
		for _, profile := range h.held.Profiles {
			was, had := h.before[profile][h.held.Variable]
			if put := profileOf(cfg, profile).RestoreEnv(h.held.Variable, was, had); put != nil {
				failed = append(failed, sentence(put.Error()))
			}
		}
	}
	return unrestored(refused, failed)
}

// heldNote formats a note describing where an extracted secret was stored and any sanitization warnings.
func heldNote(cfg *config.Config, h holding) string {
	where := "the keys file for every profile"
	if len(h.held.Profiles) == 1 {
		where = filepath.Clean(profileOf(cfg, h.held.Profiles[0]).EnvPath())
	}
	note := fmt.Sprintf("Saved key in %s as %s (used by %s).", where, h.held.Variable, h.key)
	if h.held.Kept != nil {
		note = fmt.Sprintf("Saved key in %s as %s, and %s references ${%s} in its place.", where, h.held.Variable, h.key, h.held.Variable)
		if _, own := cfg.Files(); own == "" && !cfg.Global(h.key) {
			note += fmt.Sprintf(" Remote Config stores only the reference, so set %s on every other machine using these settings.",
				h.held.Variable)
		}
	}
	if h.held.Warning != "" {
		note += " " + strings.Join(strings.Fields(h.held.Warning), " ")
	}
	return note
}

// route extracts newly provided secret literals into .env via Hold and substitutes variable references in w.
// Already-stored literals and masked placeholders are left unchanged.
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

// writeAll atomically applies all pending writes after rejecting masks, routing new secrets to .env, and re-validating.
// On any error, all .env extractions are rolled back.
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
			return nil, undo(cfg, holdings, refusal(err, connect.CodeInvalidArgument))
		}
		if len(routed) == 0 {
			continue
		}
		if err := w.check(); err != nil {
			return nil, undo(cfg, holdings, refusal(err, connect.CodeInvalidArgument))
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
		return nil, undo(cfg, holdings, refusal(err, connect.CodeFailedPrecondition))
	}
	notes := make([]string, len(holdings))
	for i, h := range holdings {
		notes[i] = heldNote(cfg, h)
	}
	return notes, nil
}

// sectionWrites expands a map update for section key into validated leaf writes, rejecting unknown or duplicate keys. A unit tag names
// the unit of one setting, so the leaves of a section take none.
func (g *writing) sectionWrites(key string, sent map[string]any) ([]*write, error) {
	leaf := *g
	leaf.tag = ""
	cfg := g.cfg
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
					return g.s.unknown(cfg, at, true)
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
				return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s is given twice. Nothing was changed. Give each key once.",
					w.setting.Key))
			}
			seen[strings.ToLower(w.setting.Key)] = true
			if err := leaf.prepare(&w, item); err != nil {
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

// envChange is a value for a variable of the profile .env file, checked as putEnv saves it and not saved yet.
type envChange struct {
	// key is the key as the request named it, name the variable it names
	key, name string
	// value is the text saved, old the text the file held, had whether it held the variable at all
	value, old string
	had        bool
	// warning says which characters the value lost because a key cannot hold them, or is empty
	warning string
}

// envChecked checks text as the new value of the .env variable key and returns what saving it writes, without writing anything: a
// variable an administrator or a package manager holds, a masked copy of a key, a variable that controls how icebath starts, and
// settings files that do not parse are refused.
func (s *service) envChecked(cfg *config.Config, key, text string) (envChange, error) {
	name := strings.ToUpper(key)
	if locked := cfg.EnvLock(name); locked != nil {
		return envChange{}, refusal(locked, connect.CodePermissionDenied)
	}
	declared := s.providerKey(name) || settingSecret(cfg, name)
	old, had := cfg.Dotenv()[name]
	if err := credential.EnvRefusal(name, text, declared, old, cfg.Getenv(name)); err != nil {
		return envChange{}, refusal(err, connect.CodeInvalidArgument)
	}
	if err := cfg.EnvWritable(name); err != nil {
		return envChange{}, refusal(err, connect.CodeInvalidArgument)
	}
	// Verify config files are writable before mutating .env so broken YAML blocks the operation atomically.
	if err := cfg.Writable(key); err != nil {
		return envChange{}, refusal(err, connect.CodeFailedPrecondition)
	}
	value, warning := credential.EnvValue(name, text, declared)
	return envChange{key: key, name: name, value: value, old: old, had: had, warning: warning}, nil
}

// settled finishes a saved .env change: it drops the copies of the variable the settings files still hold and hands the new value to
// the settings and provider state that read it.
func (s *service) settled(cfg *config.Config, change envChange) error {
	if _, err := dropCopies(cfg, change.key); err != nil {
		return refusal(err, connect.CodeFailedPrecondition)
	}
	if s.credentialKey(cfg, change.key) {
		if err := s.credentials.Saved(cfg, change.name, change.old, change.value); err != nil {
			return connect.NewError(connect.CodeInvalidArgument, sentence(err.Error()))
		}
	}
	return nil
}

// putEnv saves a .env variable after mask validation, sanitizes the value, drops stale config file copies, and notifies credential hooks.
func (s *service) putEnv(cfg *config.Config, key, text string) (*configv1.PutResponse, error) {
	change, err := s.envChecked(cfg, key, text)
	if err != nil {
		return nil, err
	}
	if err := cfg.SaveEnv(change.name, change.value); err != nil {
		return nil, refusal(err, connect.CodeInvalidArgument)
	}
	if err := s.settled(cfg, change); err != nil {
		return nil, err
	}
	shown := change.name
	if s.credentialKey(cfg, key) {
		shown = key
	}
	return &configv1.PutResponse{Key: shown, Destination: cfg.EnvPath(), Env: true, Warning: change.warning}, nil
}

// Put saves typed text to a setting, an entry, a field of one, a section or a variable of the profile .env file, parsing it by the
// setting's kind and checking it by every rule Set applies.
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
	// Collect warnings emitted by key owners during the write.
	var notes []string
	noted := cfg.Noting(func(note string) { notes = append(notes, note) })
	g := s.writes(ctx, cfg, request.GetTag(), request.GetConsented())
	w, verbatim, ok := target(cfg, key)
	if !ok {
		section, isSection := cfg.Section(key)
		if !isSection {
			return nil, s.unknown(cfg, key, true)
		}
		return g.putSection(noted, &notes, section, key, text)
	}
	value, err := typed(w.setting, verbatim, text)
	if err != nil {
		return nil, invalid(err)
	}
	if err := g.prepare(&w, value); err != nil {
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

// putSection parses and applies a YAML/JSON map update to a section and returns the masked section state. cfg is the profile with the
// notes of the features that own the keys collected.
func (g *writing) putSection(cfg *config.Config, notes *[]string, section config.Section, key, text string) (*configv1.PutResponse, error) {
	value, err := typed(config.Setting{Key: section.Key}, false, text)
	if err != nil {
		return nil, invalid(err)
	}
	sent, mapping := value.(map[string]any)
	if !mapping {
		return nil, sectionRefusal(cfg, section, key)
	}
	writes, err := g.sectionWrites(section.Key, sent)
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

// shownWords formats a saved setting value for display, returning "null" for nil.
func shownWords(shown any) (string, error) {
	if shown == nil {
		return "null", nil
	}
	return encode(shown)
}

// routedVariable tracks a .env variable storing a secret referenced by a config setting before removal.
type routedVariable struct {
	name, key string
	profiles  []string
	own       bool
	// gone is the parent key being unset so descendant settings are excluded when checking remaining readers.
	gone string
}

// derived reports whether name matches own or an indexed collision suffix (own_2, own_3, ...).
func derived(own, name string) bool {
	if name == own {
		return true
	}
	number, ok := strings.CutPrefix(name, own+"_")
	n, err := strconv.Atoi(number)
	return ok && err == nil && n >= 2 && strconv.Itoa(n) == number
}

// routedVariables finds .env variables storing extracted secrets under key so unreferenced variables can be cleaned up on Unset.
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
	// Collect settings under key to check their dedicated .env bindings as well.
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
		// Only clean up other profiles' .env files if they store the same propagated value.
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

// release removes unreferenced extracted .env variables after an Unset and returns status messages for each.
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
		where := "the keys file for every profile"
		if len(r.profiles) == 1 {
			where = filepath.Clean(profileOf(cfg, r.profiles[0]).EnvPath())
		}
		if len(readers) > 0 {
			verb := "reads"
			if len(readers) > 1 {
				verb = "read"
			}
			said = append(said, fmt.Sprintf("%s remains in %s because %s still %s it.", r.name, where, strs.And(readers), verb))
			continue
		}
		var failed []string
		for _, profile := range r.profiles {
			if _, err := profileOf(cfg, profile).RemoveEnv(r.name); err != nil {
				failed = append(failed, sentence(err.Error()))
			}
		}
		if len(failed) > 0 {
			said = append(said, fmt.Sprintf("Failed to remove %s, which %s used, from %s: %s", r.name, r.key, where,
				strings.Join(failed, " ")))
			continue
		}
		said = append(said, fmt.Sprintf("Removed %s, which %s used, from %s because nothing else reads it.", r.name, r.key, where))
	}
	return said
}

// sentence appends a trailing period to text unless it already ends with sentence punctuation.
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
	return s.unset.Once(ctx, requested(cfg.Profile(), request), request.GetRequestId(), func() (*configv1.UnsetResponse, error) {
		return s.unsetting(cfg, request.GetKey())
	})
}

// unsetting removes key, a setting value or a variable of the profile .env file, from cfg's profile and says what it removed.
func (s *service) unsetting(cfg *config.Config, key string) (*configv1.UnsetResponse, error) {
	if system := cfg.ManagedSystem(); system != "" {
		return nil, refusal(&config.LockedError{By: config.ByPackageManager, Source: system}, connect.CodePermissionDenied)
	}
	if locked := cfg.Lock(key); locked != nil {
		return nil, refusal(locked, connect.CodePermissionDenied)
	}
	if s.envKey(cfg, key) {
		name := strings.ToUpper(key)
		old := cfg.Dotenv()[name]
		// Verify config files are writable before mutating .env so broken YAML blocks the operation atomically.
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
		if s.credentialKey(cfg, key) {
			if scrubbed, err = s.credentials.Removed(cfg, name, old); err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
			}
		}
		// Warn about any settings still referencing the removed variable.
		note := ""
		if readers := cfg.Readers(name); len(readers) > 0 && strings.TrimSpace(cfg.Getenv(name)) == "" {
			if len(readers) == 1 {
				note = fmt.Sprintf("%s still references %s and falls back to its default until set again.", readers[0], name)
			} else {
				note = fmt.Sprintf("%s still reference %s and fall back to their defaults until set again.", strs.And(readers), name)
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
	// Reject unparseable config files before inspecting or removing keys.
	if err := cfg.Writable(key); err != nil {
		return nil, refusal(err, connect.CodeFailedPrecondition)
	}
	// Find extracted secret variables before removing the key so unused variables can be released.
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

// file verifies that path is one of the files Files names for the profile: the shared or own settings file, or the profile .env file,
// and reports whether it is the .env file.
func (s *service) file(cfg *config.Config, path string) (string, bool, error) {
	shared, own := cfg.Files()
	if env := cfg.EnvPath(); env != "" && path == env {
		return path, true, nil
	}
	if path != shared && (own == "" || path != own) {
		return "", false, connect.NewError(connect.CodePermissionDenied, path+" is not one of this profile's settings files.")
	}
	return path, false, nil
}

// Read returns the text of a settings file, or of the profile .env file with the value of each secret variable masked.
func (s *service) Read(ctx context.Context, request *configv1.ReadRequest) (*configv1.ReadResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	path, env, err := s.file(cfg, request.GetPath())
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &configv1.ReadResponse{}, nil
	}
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, fmt.Errorf("Cannot read %s: %v.", path, err))
	}
	if env {
		return &configv1.ReadResponse{Text: s.envMasked(cfg, data), Exists: true}, nil
	}
	return &configv1.ReadResponse{Text: string(data), Exists: true}, nil
}

// parsedFile reads and parses a YAML config file, returning nil on any read or parse failure.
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

// Write saves raw YAML text to a profile config file after rejecting newly introduced masked credentials, or the whole text of the
// profile .env file with each masked secret sent back keeping its stored value.
func (s *service) Write(ctx context.Context, request *configv1.WriteRequest) (*configv1.WriteResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.written.Once(ctx, requested(cfg.Profile(), request), request.GetRequestId(), func() (*configv1.WriteResponse, error) {
		return s.writeFile(cfg, request.GetPath(), []byte(request.GetText()))
	})
}

// writeFile saves text as the whole text of named, a settings file of cfg's profile or its .env file, as Write describes.
func (s *service) writeFile(cfg *config.Config, named string, text []byte) (*configv1.WriteResponse, error) {
	if locked := cfg.EditLock(); locked != nil {
		return nil, refusal(locked, connect.CodePermissionDenied)
	}
	if cfg.Ignored() {
		return nil, refusal(&config.IgnoredError{}, connect.CodeFailedPrecondition)
	}
	path, env, err := s.file(cfg, named)
	if err != nil {
		return nil, err
	}
	if env {
		return s.writeEnv(cfg, text)
	}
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

// Seed creates a missing config file from its example template, or a missing profile .env file empty with mode 0600, unless locked or
// ignored.
func (s *service) Seed(ctx context.Context, request *configv1.SeedRequest) (*configv1.SeedResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.seeded.Once(ctx, requested(cfg.Profile(), request), request.GetRequestId(), func() (*configv1.SeedResponse, error) {
		return s.seedFile(cfg, request.GetPath())
	})
}

// seedFile creates named, a settings file of cfg's profile or its .env file, when it is missing, as Seed describes.
func (s *service) seedFile(cfg *config.Config, named string) (*configv1.SeedResponse, error) {
	if locked := cfg.EditLock(); locked != nil {
		return nil, refusal(locked, connect.CodePermissionDenied)
	}
	if cfg.Ignored() {
		return nil, refusal(&config.IgnoredError{}, connect.CodeFailedPrecondition)
	}
	path, env, err := s.file(cfg, named)
	if err != nil {
		return nil, err
	}
	if env {
		return seedEnv(cfg)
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

// problem returns any YAML parse error message for text with the "yaml: " prefix stripped.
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
	// Collect provider key variables followed by setting-bound variables.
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
	// Report config file read/parse errors first because broken files fall back to older settings.
	shared, own := cfg.Files()
	for _, path := range []string{shared, own} {
		data, err := os.ReadFile(path)
		if path == "" || errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			response.Diagnostics = append(response.Diagnostics, fmt.Sprintf("%s cannot be read: %v.", path, err))
		} else if trouble := problem(data); trouble != "" {
			response.Diagnostics = append(response.Diagnostics, fmt.Sprintf("%s has a syntax error: %s. Until fixed, icebath uses the last "+
				"working settings.", path, trouble))
		}
	}
	// Build dynamic sections once for all config key checks.
	reading := cfg.Reading()
	inactive, strays := s.inactive(reading)
	response.Diagnostics, response.Strays = append(response.Diagnostics, inactive...), strays
	// Include place tool issues and configured-but-disabled chat platforms.
	response.Diagnostics = append(response.Diagnostics, s.places.Problems(reading)...)
	if idle, ok := s.apps.(Idle); ok {
		idle.Idle(reading, func(title string) {
			response.Diagnostics = append(response.Diagnostics, fmt.Sprintf("%s is configured but disabled. Enable it in "+
				"/gateway to connect.", title))
		})
	}
	return response, nil
}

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
	// List the tool keys plugins name for this list, set or not.
	for _, variable := range cfg.CredentialVariables() {
		if variable.Title != "" {
			response.Keys = append(response.Keys, key(variable.Title, cfg.Getenv(variable.Name)))
		}
	}
	// List enabled chat apps that have all required credentials.
	s.apps.Apps(cfg, func(title string, set bool) {
		response.Platforms = append(response.Platforms, &configv1.Shown{Label: title, Set: set})
	})
	if section, ok := cfg.Section(skillsconfig.Values); ok {
		for _, setting := range section.Settings {
			// Show written values with declared secrets masked while preserving variable references, and each address without its
			// credentials or fragment and without the value of a query parameter that names a credential, as /settings says them.
			shown := &configv1.Shown{Label: setting.Title, Owner: setting.Skill}
			if value := cfg.Written(setting.Key); config.Truthy(value) {
				shown.Value, shown.Set = security.Said(setting, config.Masked(setting, value)), true
			}
			response.Skills = append(response.Skills, shown)
		}
	}
	return response, nil
}

// inactive collects diagnostics for unknown keys, misplaced scopes, invalid or overridden settings, and invalid env overrides.
// It also returns unknown remote config leaf keys in strays for cleanup.
func (s *service) inactive(cfg *config.Config) (out, strays []string) {
	shared, own := cfg.Files()
	inFile := [2]string{"Remove it from the file, or let /doctor remove it.", "Remove them from the file, or let /doctor remove them."}
	ownPlace, ownEdit := own, inFile
	if ownPlace == "" {
		ownPlace, ownEdit = "Remote settings", [2]string{"Let /doctor remove it.", "Let /doctor remove them."}
	}
	for _, scope := range []struct {
		global bool
		place  string
		// edit provides singular/plural remediation hints for unknown keys.
		edit [2]string
	}{{true, shared, inFile}, {false, ownPlace, ownEdit}} {
		held := cfg.Held(scope.global)
		var walk func(m map[string]any, prefix string)
		walk = func(m map[string]any, prefix string) {
			for _, name := range sortedKeys(m) {
				key, value := prefix+config.Escape(name), m[name]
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

// variableLines returns diagnostics for environment variables setting a config option to an invalid value.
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
				// Validate the environment value through setting.Check and owner refusal hooks.
				taken, _, _ := setting.EnvTaken(variable, cfg.Getenv(variable))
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
			out = append(out, fmt.Sprintf("%s sets %s to an invalid value. %s Update %s in %s or the process environment, or "+
				"remove it.", variable, setting.Key, sentence(detail), variable, filepath.Clean(cfg.EnvPath())))
		}
	}
	return out
}

// stray formats a diagnostic for one or more unrecognized config keys.
func stray(place string, edit [2]string, keys []string) string {
	if len(keys) == 1 {
		return fmt.Sprintf("%s contains unknown key %s, which is ignored. %s", place, keys[0], edit[0])
	}
	return fmt.Sprintf("%s contains unknown keys that are ignored: %s. %s", place, strings.Join(keys, ", "), edit[1])
}

// leaves returns all leaf dot-paths under key.
func leaves(key string, value any) []string {
	table, ok := value.(map[string]any)
	if !ok || len(table) == 0 {
		return []string{key}
	}
	var keys []string
	for _, name := range sortedKeys(table) {
		keys = append(keys, leaves(key+"."+config.Escape(name), table[name])...)
	}
	return keys
}

// registered reports whether key matches a registered section.
func (s *service) registered(cfg *config.Config, key string) bool {
	_, ok := cfg.Section(key)
	return ok
}

// misfit diagnoses scope mismatches, invalid values, table entry errors, and overrides for a stored setting.
func (s *service) misfit(cfg *config.Config, place string, setting config.Setting, value any, global bool) []string {
	if shared := cfg.Global(setting.Key); shared != global {
		where := "the profile config file"
		if shared {
			where = "the shared config file"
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
		out = append(out, fmt.Sprintf("%s sets %s, but %s sets it in %s. This value has no effect.", place, setting.Key,
			strs.Lower(cfg.Pinner()), where))
	case config.FromEnvironment:
		out = append(out, fmt.Sprintf("%s sets %s, but environment variable %s overrides it. This value has no effect.", place, setting.Key, variable))
	}
	return out
}

// judged checks for unresolved variable references and falls back to misread validation when all references resolve.
func judged(cfg *config.Config, place, key string, setting config.Setting, value any) []string {
	missing := cfg.Unresolved(setting, value)
	if len(missing) == 0 {
		return misread(cfg, place, key, setting, value)
	}
	return []string{fmt.Sprintf("%s sets %s with an unresolved variable reference, so the default applies. %s", place, key,
		cfg.Note(setting, missing))}
}

// containerName returns the human-readable container type name ("map" or "list") for setting.
func containerName(setting config.Setting) string {
	if setting.Kind() == config.Table {
		return "map"
	}
	return "list"
}

// misread diagnoses string-encoded containers, unparseable containers, invalid values, and owner refusals.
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
			out = append(out, fmt.Sprintf("%s writes %s as a string, which icebath parses as %s. Writing it as a native %s is clearer.",
				place, key, counted, containerName(setting)))
		}
		// Validate the parsed value against owner refusal hooks.
		checked, _ := setting.Check(taken)
		if err := cfg.Refused(key, checked); err != nil {
			out = append(out, fmt.Sprintf("%s sets %s to %v, which is invalid. %s", place, key, shownValue(setting, value), err.Error()))
		}
		return out
	}
	if isText && container && structured(text) {
		var parsed any
		if yaml.Unmarshal([]byte(text), &parsed) == nil && fits(setting, parsed) {
			if _, err := setting.Check(parsed); err == nil {
				return []string{fmt.Sprintf("%s sets %s to the string %s, which cannot be parsed as a %s, so the default applies. Write it as an unquoted %s "+
					"in the file.", place, key, strconv.Quote(text), containerName(setting), containerName(setting))}
			}
		}
	}
	reason := ""
	if _, err := setting.Check(value); err != nil {
		reason = err.Error()
	} else if takes := setting.Takes(); takes != "" {
		reason = sentence(cmp.Or(setting.Title, key) + " accepts " + takes)
	} else {
		reason = "icebath cannot parse the value."
	}
	return []string{fmt.Sprintf("%s sets %s to %v, which is invalid. %s", place, key, shownValue(setting, value), reason)}
}

// fits reports whether parsed matches the expected Go type for a List or Table setting.
func fits(setting config.Setting, value any) bool {
	switch value.(type) {
	case []any:
		return setting.Kind() == config.List
	case map[string]any:
		return setting.Kind() == config.Table
	}
	return false
}

// kindWord returns a human-readable type label for value.
func kindWord(value any) string {
	switch value.(type) {
	case string:
		return "a string"
	case bool:
		return "a boolean"
	case []any:
		return "a list"
	case map[string]any:
		return "a map"
	}
	return "a number"
}

// entryLines validates table entries against allowed entry names, expected map shape, and field schemas.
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
			line := fmt.Sprintf("%s sets %s, which is not one of the %s, so it is ignored.", place, at, noun)
			if len(titles) > 0 {
				line += fmt.Sprintf(" Valid %s: %s.", noun, someOf(titles))
			}
			out = append(out, line)
			continue
		}
		if field, single := one(table); single {
			field.Key = at
			out = append(out, judged(cfg, place, at, field, item)...)
			if item != nil {
				out = append(out, neededLines(place, table, at, item)...)
			}
			continue
		}
		if len(fields) == 0 || item == nil {
			continue
		}
		group, isGroup := item.(map[string]any)
		if !isGroup {
			out = append(out, fmt.Sprintf("%s sets %s to %s instead of a map (with fields such as %s), so it is treated as empty.", place,
				at, kindWord(item), someOf(fields)))
			continue
		}
		out = append(out, fieldLines(cfg, place, table, config.Escape(name), entry, group)...)
		out = append(out, neededLines(place, table, at, group)...)
	}
	return out
}

// neededLines reports each field every entry of table needs that item, the entry at key at, leaves blank.
func neededLines(place string, table config.Setting, at string, item any) []string {
	noun := cmp.Or(table.Entry.Noun, "entry")
	var out []string
	for _, field := range table.Needed(item) {
		set := at
		if field.Key != "" {
			set = at + "." + field.Key
		}
		out = append(out, fmt.Sprintf("%s sets %s without %s, which every %s needs. Set %s, or remove the %s.", place, at,
			cmp.Or(field.Title, field.Key), noun, set, noun))
	}
	return out
}

// fieldLines recursively validates declared fields and nested field groups inside a table entry.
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
		// A field that is a table of its own has entries whose names and fields its schema rules as well.
		if field.Kind() == config.Table && field.Entry != nil {
			out = append(out, entryLines(cfg, place, field, item)...)
		}
	}
	return out
}

// shownValue returns value with secret fields redacted for display in diagnostic messages.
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
