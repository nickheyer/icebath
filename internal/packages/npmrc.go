package packages

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// icebathNpmrc returns icebath's own npmrc in home when it exists, or "". As npm's user configuration it replaces ~/.npmrc for the npm
// icebath runs, and the two never merge.
func icebathNpmrc(home string) string {
	if home == "" {
		return ""
	}
	if path := filepath.Join(home, "npmrc"); fsx.IsFile(path) {
		return path
	}
	return ""
}

// userNpmrc returns the user npmrc the npm icebath runs reads: npm_config_userconfig when set, else icebath's own npmrc, else ~/.npmrc.
func userNpmrc(env httpx.Env, home string) string {
	for _, name := range []string{"npm_config_userconfig", "NPM_CONFIG_USERCONFIG"} {
		if value := strings.TrimSpace(env(name)); value != "" {
			return fsx.ExpandHome(value)
		}
	}
	if own := icebathNpmrc(home); own != "" {
		return own
	}
	if dir, err := os.UserHomeDir(); err == nil {
		return filepath.Join(dir, ".npmrc")
	}
	return ""
}

var (
	// npmrcLines splits an npmrc into lines.
	npmrcLines = lazyRegexp(`[\r\n]+`)
	// npmrcSection matches a section header.
	npmrcSection = lazyRegexp(`^\[[^\]]*\]\s*$`)
	// npmrcLine matches a key with an optional value.
	npmrcLine = lazyRegexp(`^([^=]+)(=(.*))?$`)
	// npmrcComment matches a comment line.
	npmrcComment = lazyRegexp(`^\s*[;#]`)
	// npmrcReference matches ${VAR} and ${VAR?} with any backslashes before them.
	npmrcReference = lazyRegexp(`(\\*)\$\{([^${}?]+)(\?)?\}`)
)

// iniUnsafe decodes one ini key or value the way npm's ini parser does: quoted text is unquoted (with JSON escapes for double quotes),
// anything else ends at the first unescaped ; or #.
func iniUnsafe(raw string) string {
	value := strings.TrimSpace(raw)
	if len(value) >= 2 && value[0] == value[len(value)-1] && (value[0] == '"' || value[0] == '\'') {
		if value[0] == '\'' {
			value = value[1 : len(value)-1]
		}
		var parsed string
		if json.Unmarshal([]byte(value), &parsed) == nil {
			return parsed
		}
		return value
	}
	var b strings.Builder
	escaped := false
	for _, r := range value {
		switch {
		case escaped:
			if r != '\\' && r != ';' && r != '#' {
				b.WriteRune('\\')
			}
			b.WriteRune(r)
			escaped = false
		case r == ';' || r == '#':
			return strings.TrimSpace(b.String())
		case r == '\\':
			escaped = true
		default:
			b.WriteRune(r)
		}
	}
	if escaped {
		b.WriteRune('\\')
	}
	return strings.TrimSpace(b.String())
}

// npmrcExpand expands ${VAR} in text, where ${VAR?} of an unset variable is empty. It reports false when a plain ${VAR} is unset, because npm
// would keep the literal reference, which nothing can use.
func npmrcExpand(text string, env httpx.Env) (string, bool) {
	unset := false
	out := npmrcReference().ReplaceAllStringFunc(text, func(ref string) string {
		m := npmrcReference().FindStringSubmatch(ref)
		escapes, name, optional := m[1], m[2], m[3]
		if len(escapes)%2 == 1 {
			return ref[(len(escapes)+1)/2:]
		}
		value := env(name)
		set := value != ""
		if !set {
			value, set = os.LookupEnv(name)
		}
		if !set {
			unset = unset || optional == ""
			value = ""
		}
		return escapes[:len(escapes)/2] + value
	})
	return out, !unset
}

// readNpmrc returns the top-level settings of an npmrc as npm hands them to scripts: everything under a [section] is ignored, true,
// false, null, and a bare key read as "true", "", "", and "true", and ${VAR} references are expanded. Array lines (key[]=), entries
// naming an unset variable, and entries no child environment can carry are left out. A missing or unreadable file reads as empty.
func readNpmrc(path string, env httpx.Env) map[string]string {
	data, err := os.ReadFile(path)
	if err != nil {
		return map[string]string{}
	}
	text := strings.TrimPrefix(strings.ToValidUTF8(string(data), string(utf8.RuneError)), "\ufeff")
	settings := map[string]string{}
	sectionPattern := npmrcSection()
	linePattern := npmrcLine()
	commentPattern := npmrcComment()
	for _, line := range npmrcLines().Split(text, -1) {
		if strings.TrimSpace(line) == "" || commentPattern.MatchString(line) {
			continue
		}
		if sectionPattern.MatchString(line) {
			// Every later line belongs to a section, which npm never reads as a setting.
			break
		}
		m := linePattern.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		key := iniUnsafe(m[1])
		if len(key) > 2 && strings.HasSuffix(key, "[]") {
			continue
		}
		value := "true"
		if m[2] != "" {
			value = iniUnsafe(m[3])
		}
		if value == "false" || value == "null" {
			value = ""
		}
		key, keyOK := npmrcExpand(key, env)
		value, valueOK := npmrcExpand(value, env)
		if keyOK && valueOK && spawnable(key) && spawnable(value) {
			settings[key] = value
		}
	}
	return settings
}

// spawnable reports whether text can travel in a child's environment: valid UTF-8 without NUL.
func spawnable(text string) bool {
	return utf8.ValidString(text) && !strings.ContainsRune(text, 0) && !strings.ContainsRune(text, utf8.RuneError)
}
