package config

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// reference matches ${NAME} and ${env:NAME} variable references in config.yaml values.
var reference = lazyRegexp(`\$\{([^}]+)\}`)

// sourced matches secret-store prefixes like ${bitwarden:item} that config.yaml cannot resolve directly.
var sourced = lazyRegexp(`^[a-z][a-z0-9_-]*:`)

// whole matches a value containing only a single variable reference.
var whole = lazyRegexp(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)

// Reference reports whether text is a single ${NAME} variable reference.
func Reference(text string) bool {
	return whole().MatchString(text)
}

// Referencing reports whether text contains any ${...} variable or secret-store reference.
func Referencing(text string) bool {
	return strings.Contains(text, "${") && reference().MatchString(text)
}

// referencing reports whether value contains any ${...} reference in strings, lists, or tables.
func referencing(value any) bool {
	switch v := value.(type) {
	case string:
		return Referencing(v)
	case map[string]any:
		for _, item := range v {
			if referencing(item) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if referencing(item) {
				return true
			}
		}
	case []string:
		for _, item := range v {
			if Referencing(item) {
				return true
			}
		}
	}
	return false
}

// Unresolved describes a variable or secret-store reference that could not be expanded.
type Unresolved struct {
	// Raw reference text, such as ${GITHUB_TOKEN}.
	Reference string
	// Referenced variable name, or empty for secret stores and ${env:}.
	Name string
	// Secret store prefix, or empty for environment variables and ${env:}.
	Store string
}

// Supply describes setting-specific values available to ${NAME} expansion beyond profile environment variables.
type Supply struct {
	// Has reports whether name is supplied for the config's profile.
	Has func(values *Config, name string) bool
	// Where identifies the configuration screen or file for these values, phrased to follow "in" (for example, "Values in /mcp").
	Where string
}

// Unresolved returns each unexpanded reference in value for setting, in appearance order.
func (c *Config) Unresolved(setting Setting, value any) []Unresolved {
	var out []Unresolved
	seen := map[string]bool{}
	references := reference()
	var walk func(value any)
	walk = func(value any) {
		switch v := value.(type) {
		case string:
			if !strings.Contains(v, "${") {
				return
			}
			for _, raw := range references.FindAllString(v, -1) {
				if seen[raw] {
					continue
				}
				seen[raw] = true
				inner := strings.TrimSpace(raw[2 : len(raw)-1])
				name := referenced(inner)
				switch {
				case nameless(inner):
					out = append(out, Unresolved{Reference: raw})
				case name == "":
					out = append(out, Unresolved{Reference: raw, Store: strings.TrimSpace(strings.SplitN(inner, ":", 2)[0])})
				case setting.Supplies != nil && setting.Supplies.Has != nil && setting.Supplies.Has(c, name):
				default:
					// Blank variables also count as unset.
					if value, ok := c.envFor(setting.Key)(name); !ok || strings.TrimSpace(value) == "" {
						out = append(out, Unresolved{Reference: raw, Name: name})
					}
				}
			}
		case map[string]any:
			for _, name := range slices.Sorted(maps.Keys(v)) {
				walk(v[name])
			}
		case []any:
			for _, item := range v {
				walk(item)
			}
		case []string:
			for _, item := range v {
				walk(item)
			}
		}
	}
	walk(value)
	return out
}

// Unset formats a user-facing summary of unresolved references in value without revealing resolved variable values.
func (c *Config) Unset(setting Setting, value any) string {
	return c.Note(setting, c.Unresolved(setting, value))
}

// Note formats a user-facing summary for unresolved references returned by Unresolved.
func (c *Config) Note(setting Setting, unresolved []Unresolved) string {
	var names, stores, empty []string
	for _, missing := range unresolved {
		switch {
		case missing.Name != "":
			names = append(names, missing.Name)
		case missing.Store != "":
			stores = append(stores, missing.Reference)
		default:
			empty = append(empty, missing.Reference)
		}
	}
	var said []string
	if len(names) > 0 {
		verb := "is"
		if len(names) > 1 {
			verb = "are"
		}
		var where []string
		if c.Global(setting.Key) {
			where = []string{"the administrator's .env", "the launch environment", "the .env beside icebath"}
		} else {
			where = []string{filepath.Clean(c.EnvPath()), "the launch environment"}
			// Include profile secret stores when an environment provider is active.
			if c.layer() != nil {
				where = append(where, "secret stores configured in /secrets")
			}
		}
		if setting.Supplies != nil && setting.Supplies.Where != "" {
			where = append(where, setting.Supplies.Where)
		}
		said = append(said, fmt.Sprintf("%s %s not set or blank.", strs.And(names), verb),
			"icebath checks "+strs.And(where)+".")
	}
	if len(stores) > 0 {
		said = append(said, fmt.Sprintf("config.yaml cannot read the secret store in %s.", strs.And(stores)),
			"Reference the exported variable as ${env:NAME} instead.")
	}
	if len(empty) > 0 {
		if len(empty) == 1 {
			said = append(said, fmt.Sprintf("%s does not specify a variable.", empty[0]))
		} else {
			said = append(said, fmt.Sprintf("%s do not specify a variable.", strs.And(empty)))
		}
	}
	return strings.Join(said, " ")
}

// nameless reports whether body is "env:" with no variable name.
func nameless(body string) bool {
	name, ok := strings.CutPrefix(strings.TrimSpace(body), "env:")
	return ok && strings.TrimSpace(name) == ""
}

// referenced extracts the variable name from body, or returns "" for a secret-store reference.
func referenced(body string) string {
	body = strings.TrimSpace(body)
	if name, ok := strings.CutPrefix(body, "env:"); ok {
		return strings.TrimSpace(name)
	}
	if strings.Contains(body, ":") && sourced().MatchString(body) {
		return ""
	}
	return body
}

// expand replaces ${...} references in value using lookup, leaving unresolved references intact and logging warnings once.
func (c *core) expand(value any, lookup func(name string) (string, bool), where func() string) any {
	switch v := value.(type) {
	case string:
		if !strings.Contains(v, "${") {
			return v
		}
		return reference().ReplaceAllStringFunc(v, func(raw string) string {
			inner := strings.TrimSpace(raw[2 : len(raw)-1])
			if nameless(inner) {
				return raw
			}
			name := referenced(inner)
			if name == "" {
				if c.once("reference", raw) {
					log.Warn().Msgf("Config ref %q uses secret source %q, which config.yaml cannot resolve directly. Export the variable at "+
						"startup and reference it as ${env:NAME} instead", raw,
						strings.SplitN(inner, ":", 2)[0])
				}
				return raw
			}
			if found, ok := lookup(name); ok {
				return found
			}
			if strings.HasPrefix(inner, "env:") {
				if place := where(); c.once("unset", raw, place) {
					log.Warn().Msgf("Config ref %q: %s is not set (check %s), keeping the reference as written", raw, name, place)
				}
			}
			return raw
		})
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = c.expand(item, lookup, where)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = c.expand(item, lookup, where)
		}
		return out
	}
	return value
}
