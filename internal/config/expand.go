package config

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Reference to a variable inside a value of config.yaml: ${NAME}, or ${env:NAME}
var reference = regexp.MustCompile(`\$\{([^}]+)\}`)

// Start of a reference to a secret store rather than the environment, such as ${bitwarden:item}, which config.yaml can't resolve
var sourced = regexp.MustCompile(`^[a-z][a-z0-9_-]*:`)

// A value that is exactly one reference to a variable, the way a secret is held by reference
var whole = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)

// Whether the text is exactly one reference to a variable
func Reference(text string) bool {
	return whole.MatchString(text)
}

// Whether the text holds a reference to a variable or to a secret store anywhere in it, which a read puts the value of in its place
func Referencing(text string) bool {
	return strings.Contains(text, "${") && reference.MatchString(text)
}

// Whether a value holds a reference anywhere in its text, in text, lists and tables alike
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

// A reference in a value as written that stands for nothing where the value is read, so the read keeps its text in its place: one to a
// variable that is set nowhere it is looked for, one to a secret store, or an empty ${env:} with no variable name
type Unresolved struct {
	// The reference as written, such as ${GITHUB_TOKEN}
	Reference string
	// The variable it names, empty for one to a secret store or ${env:}
	Name string
	// The secret store it names, empty for one to a variable or ${env:}
	Store string
}

// Values a setting's text may name as ${NAME} beyond the variables of the profile, for a setting whose reader puts in values of its own,
// such as the MCP servers, which read the values kept for them and the folders of the session they work for
type Supply struct {
	// Whether the name has a value there for the profile of the settings
	Has func(values *Config, name string) bool
	// Where is the screen or file for setting these values, phrased to follow "in" in a sentence, such as "Values in /mcp"
	Where string
}

// References in a value of the setting as written that stand for nothing where it is read, each once in the order the text holds them: a
// variable the profile does not set and the setting's reader does not supply, or a secret store. A reading looks each variable up once
func (c *Config) Unresolved(setting Setting, value any) []Unresolved {
	var out []Unresolved
	seen := map[string]bool{}
	var walk func(value any)
	walk = func(value any) {
		switch v := value.(type) {
		case string:
			if !strings.Contains(v, "${") {
				return
			}
			for _, raw := range reference.FindAllString(v, -1) {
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
					// A blank variable stands for nothing either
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

// What a user reads of the references in a value of the setting that stand for nothing, empty when there are none: which variables are
// not set and where they are looked for, and which secret stores config.yaml can't read. It never says the value of a variable that is set
func (c *Config) Unset(setting Setting, value any) string {
	return c.Note(setting, c.Unresolved(setting, value))
}

// Note returns what the user reads about a setting value's references that Unresolved found unset, in the words Unset uses, for a caller
// that already found them.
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
			where = []string{"the administrator's .env", "the environment icebath started in", "the .env beside icebath"}
		} else {
			where = []string{filepath.Clean(c.EnvPath()), "the environment icebath started in"}
			// Where the profile's secret stores fill in variables, a variable is looked for in them too
			if c.layer() != nil {
				where = append(where, "the secret stores the profile reads in /secrets")
			}
		}
		if setting.Supplies != nil && setting.Supplies.Where != "" {
			where = append(where, setting.Supplies.Where)
		}
		said = append(said, fmt.Sprintf("%s %s not set or blank.", strs.And(names), verb),
			"icebath looks for it in "+strs.And(where)+".")
	}
	if len(stores) > 0 {
		said = append(said, fmt.Sprintf("config.yaml can't read the secret store in %s.", strs.And(stores)),
			"Write the variable the store sets as ${env:NAME} instead.")
	}
	if len(empty) > 0 {
		if len(empty) == 1 {
			said = append(said, fmt.Sprintf("%s names no variable.", empty[0]))
		} else {
			said = append(said, fmt.Sprintf("%s name no variable.", strs.And(empty)))
		}
	}
	return strings.Join(said, " ")
}

// Whether a reference body is env: with no variable name after it
func nameless(body string) bool {
	name, ok := strings.CutPrefix(strings.TrimSpace(body), "env:")
	return ok && strings.TrimSpace(name) == ""
}

// Variable a reference reads, empty for one to a secret store
func referenced(body string) string {
	body = strings.TrimSpace(body)
	if name, ok := strings.CutPrefix(body, "env:"); ok {
		return strings.TrimSpace(name)
	}
	if strings.Contains(body, ":") && sourced.MatchString(body) {
		return ""
	}
	return body
}

// Value with every reference in its text replaced by the variable it names, a reference to a variable that isn't set kept as written. One
// written ${env:NAME}, which names the environment alone, is told once with where the variable is looked for. A bare ${NAME} is not, as
// the reader of a setting may put in a value of its own for it (Supply)
func (c *core) expand(value any, lookup func(name string) (string, bool), where func() string) any {
	switch v := value.(type) {
	case string:
		if !strings.Contains(v, "${") {
			return v
		}
		return reference.ReplaceAllStringFunc(v, func(raw string) string {
			inner := strings.TrimSpace(raw[2 : len(raw)-1])
			if nameless(inner) {
				return raw
			}
			name := referenced(inner)
			if name == "" {
				if c.once("reference", raw) {
					log.Warn().Msgf("Config ref %q uses source %q, which config.yaml can't resolve. External secret sources set their "+
						"variables as icebath starts, so refer to the variable as ${env:NAME} instead", raw,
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
