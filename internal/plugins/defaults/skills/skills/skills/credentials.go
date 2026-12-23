package skills

import (
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// closed builds a single-line balanced (...) pattern nested up to depth levels.
func closed(depth int) string {
	if depth == 1 {
		return `\([^()\n]*\)`
	}
	return `\((?:[^()\n]|` + closed(depth-1) + `)*\)`
}

// openPrefix builds a single-line pattern inside an open (...) group nested up to depth levels.
func openPrefix(depth int) string {
	if depth == 1 {
		return `[^()\n]*`
	}
	return `(?:[^()\n]|` + closed(depth-1) + `)*(?:\(` + openPrefix(depth-1) + `)?`
}

// dotenvRule is the pattern ID evaluated on Python lines with comments and string parentheses masked.
const dotenvRule = "icebath_env_dotenv"

// skillOnly defines extra case-sensitive rules applied only to skills (not plugins).
// Skill scripts run in child environments without model provider keys, so loading
// icebath's .env would expose profile keys.
var skillOnly = sync.OnceValue(func() []threat {
	return []threat{{
		re: regexp2.MustCompile(pythonic(`\b(?:load_dotenv|dotenv_values)[`+strs.SpaceClass+`]*\(`+openPrefix(4)+
			`(?:ICEBATH_HOME|[~/\\"']\.icebath(?:[/\\"']|$))`, false), regexp2.None),
		id: dotenvRule, severity: "high", category: "exfiltration",
		description: "loads the icebath .env file (which contains profile keys) into the script",
	}}
})

// envReads lists pattern IDs that inspect a single environment variable read.
var envReads = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"python_getenv_secret": true, "python_environ_get_secret": true}
})

// envReadName captures the first string-literal key passed to getenv, environ.get, or environ[...].
var envReadName = lazyRegexp(`(?:getenv|environ[` + strs.SpaceClass + `]*\.[` + strs.SpaceClass + `]*get|environ[` + strs.SpaceClass +
	`]*\[)[` + strs.SpaceClass + `]*\(?[` + strs.SpaceClass + `]*["']([A-Za-z_][\p{L}\p{N}_]*)["']`)

// upperName uppercases name with Python str.upper semantics (including multi-character mappings like ß).
func upperName(name string) string {
	for i := 0; i < len(name); i++ {
		if name[i] >= utf8.RuneSelf {
			return cases.Upper(language.Und).String(name)
		}
	}
	return strings.ToUpper(name)
}

// raiseProviderReads upgrades reads of model provider keys to provider_key_env_read (high severity).
// Non-provider secret reads remain medium. When non-nil, inText filters out reads inside comments or string literals.
func raiseProviderReads(findings []skills.Finding, lines []string, inText [][]bool, keys map[string]bool) {
	if len(keys) == 0 {
		return
	}
	for i := range findings {
		f := &findings[i]
		if !envReads()[f.PatternID] || f.Line < 1 || f.Line > len(lines) {
			continue
		}
		line := lines[f.Line-1]
		// Track rune column incrementally so lines with many reads stay linear.
		column, counted := 0, 0
		for _, m := range envReadName().FindAllStringSubmatchIndex(line, -1) {
			name := line[m[2]:m[3]]
			if !keys[upperName(name)] {
				continue
			}
			if inText != nil {
				column += utf8.RuneCountInString(line[counted:m[0]])
				counted = m[0]
				if column < len(inText[f.Line-1]) && inText[f.Line-1][column] {
					continue
				}
			}
			f.PatternID, f.Severity = "provider_key_env_read", "high"
			f.Description = "reads model provider key " + name + ", which skill scripts never receive and must not fetch"
			break
		}
	}
}
