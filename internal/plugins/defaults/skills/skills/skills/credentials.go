package skills

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A balanced (...) group on one line, at most depth levels deep
func closed(depth int) string {
	if depth == 1 {
		return `\([^()\n]*\)`
	}
	return `\((?:[^()\n]|` + closed(depth-1) + `)*\)`
}

// Text inside an open group on one line, which may enter one more group of at most depth-1 levels
func openPrefix(depth int) string {
	if depth == 1 {
		return `[^()\n]*`
	}
	return `(?:[^()\n]|` + closed(depth-1) + `)*(?:\(` + openPrefix(depth-1) + `)?`
}

// Id of the rule that reads a skill's .py lines with their comments blanked and the parentheses of their strings as spaces
const dotenvRule = "icebath_env_dotenv"

// Rules a skill's files get on top of every scanned file's, case sensitive. A skill's scripts run in the terminal or code child,
// which never receives a model provider key, so loading the icebath .env hands them every key of the profile; a plugin runs in the
// agent and reads its own keys, so its folder is scanned without these rules. The icebath name must sit in the load call's own
// arguments, three groups deep at most, and .icebath must be a whole path segment, so .icebath-project.env or a name after the
// call's closing parenthesis does not match. Prose quoting the call matches too: a caution the user confirms, not a block. Its \b is
// Python's
var skillOnly = []threat{{
	re: regexp2.MustCompile(pythonic(`\b(?:load_dotenv|dotenv_values)[`+strs.SpaceClass+`]*\(`+openPrefix(4)+
		`(?:ICEBATH_HOME|[~/\\"']\.icebath(?:[/\\"']|$))`, false), regexp2.None),
	id: dotenvRule, severity: "high", category: "exfiltration", description: "loads the icebath .env, every key of the profile, into the script",
}}

// Rules whose findings read one environment variable, which a provider key name raises
var envReads = map[string]bool{"python_getenv_secret": true, "python_environ_get_secret": true}

// The name a getenv, environ.get or environ[...] call reads: its first argument only, so a provider name in a default value or
// another literal on the line does not raise the read of the skill's own key
var envReadName = regexp.MustCompile(`(?:getenv|environ[` + strs.SpaceClass + `]*\.[` + strs.SpaceClass + `]*get|environ[` + strs.SpaceClass +
	`]*\[)[` + strs.SpaceClass + `]*\(?[` + strs.SpaceClass + `]*["']([A-Za-z_][\p{L}\p{N}_]*)["']`)

// Upper case of a name as Python's str.upper gives it, with the full mappings of letters such as ß
func upperName(name string) string {
	for i := 0; i < len(name); i++ {
		if name[i] >= utf8.RuneSelf {
			return cases.Upper(language.Und).String(name)
		}
	}
	return strings.ToUpper(name)
}

// Turns each read of a provider key a skill's child never receives into provider_key_env_read, high. A read of any other secret
// shaped name stays medium: reading the skill's own key is normal. inText, the text columns of a .py file's code views, keeps only
// reads that sit in code, not in a comment or string text; nil reads the whole line, as for a shell line running python3 -c
func raiseProviderReads(findings []skills.Finding, lines []string, inText [][]bool, keys map[string]bool) {
	if len(keys) == 0 {
		return
	}
	for i := range findings {
		f := &findings[i]
		if !envReads[f.PatternID] || f.Line < 1 || f.Line > len(lines) {
			continue
		}
		line := lines[f.Line-1]
		// The column of the last read looked at, in characters, and its byte offset: each read's column is counted on from the one before,
		// so a line of many reads is read once
		column, counted := 0, 0
		for _, m := range envReadName.FindAllStringSubmatchIndex(line, -1) {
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
			f.Description = "reads the model provider key " + name + ", which skill scripts never receive, and the skill must not fetch it another way"
			break
		}
	}
}
