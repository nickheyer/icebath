package promise

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/dlclark/regexp2/v2"
)

// Mode controls when replies that only promise future work trigger a continuation nudge.
type Mode int

const (
	// Never nudge replies that promise work.
	Off Mode = iota
	// Nudge only when the prompt or reply references the workspace (directory, file, code, or path). Default for Automatic on Codex.
	Workspace
	// Nudge any reply that promises work.
	All
)

// String values accepted alongside "auto" and whether they enable nudging.
var words = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"true": true, "always": true, "yes": true, "on": true, "false": false, "never": false, "no": false, "off": false}
})

// ModeOf returns the promise-nudge mode for setting and model. Booleans, word toggles, and model ID lists resolve to All or Off.
// Otherwise Automatic resolves to Workspace for Codex and Off for other formats.
func ModeOf(setting any, model string, codex bool) Mode {
	switch value := setting.(type) {
	case bool:
		if value {
			return All
		}
		return Off
	case string:
		if on, ok := words()[strings.ToLower(strings.TrimSpace(value))]; ok {
			if on {
				return All
			}
			return Off
		}
	case []any:
		var ids []string
		for _, id := range value {
			if text, ok := id.(string); ok {
				ids = append(ids, text)
			}
		}
		return listed(ids, model)
	case []string:
		return listed(value, model)
	}
	if codex {
		return Workspace
	}
	return Off
}

// Returns All if model matches any entry in ids (case-insensitive), or Off otherwise.
func listed(ids []string, model string) Mode {
	if model = strings.TrimSpace(model); model == "" {
		return Off
	}
	for _, id := range ids {
		if strings.EqualFold(strings.TrimSpace(id), model) {
			return All
		}
	}
	return Off
}

// Maximum character length for a reply to be treated as an acknowledgment.
const ackLongest = 1200

var (
	// Future-tense commitment phrases, with a straight or curly apostrophe.
	future = compiled(`\b(i['\x{2019}]ll|i will|let me|i can do that|i can help with that)\b`)
	// Action verbs associated with promised work.
	actions = []string{"look into", "look at", "inspect", "scan", "check", "analyz", "review", "explore", "read", "open", "run", "test", "fix",
		"debug", "search", "find", "walkthrough", "report back", "summarize"}
	// Keywords indicating a workspace context.
	places = []string{"directory", "current directory", "current dir", "cwd", "repo", "repository", "codebase", "project", "folder",
		"filesystem", "file tree", "files", "path"}

	// Present-tense action announcements at sentence boundaries, list items, or ", then" clauses.
	actionClause = compiled(`(?:^|[.!\u2026—–]\s+|\n+\s*|,\s+then\s+)` +
		`(?:(?<transition>then)\s+)?` +
		`(?<action>(?:re)?launching|(?:re)?starting|creating|` +
		`checking|running|writing|opening|reading|inspecting|reviewing|` +
		`testing|debugging|searching|fixing)\b`)
	// List item prefix immediately preceding an action verb.
	listItem = compiled(`(?:^|\n)\s*(?:[-*+]|\d+[.)])\s*$`)
	// Numbered list item prefix.
	numberedItem = compiled(`(?:^|\s)(\d+)[.)](?=\s)`)
	// Status numbers such as "Exit code 1." or "Step 2." that are not list items.
	statusNumber = compiled(`\b(?<label>exit\s+code|attempt|step|retry)\s+(?<number>\d+)[.)](?=\s)`)
	// Sentence-ending question mark, followed by whitespace, the end, a quote mark, a closing parenthesis, or a backslash.
	question = compiled(`\?(?=\s|$|["'\x{2019}”)\\])`)
	// Sentence boundary.
	boundary = compiled(`(?:[.!\u2026](?=\s|$)|\?(?=\s|$|["'\x{2019}”)\\])|\n+)`)
	// Benign trailing sentence allowed after an announced action.
	allowedTrailing = anchored(`\s*(?:will\s+report\s+back|` +
		`then\s+(?:launching|relaunching|starting|restarting|creating)\s+` +
		`(?:it|(?:the\s+)?(?:session|worker|agent|job|process))|` +
		`(?:checking|reading|opening|inspecting)\s+(?:the\s+)?(?:log|output))` +
		`\s*[.!\u2026]?\s*$`)
	// Cues indicating an announced action is starting immediately.
	launchNow = anchored(`\s+(?:(?:it|(?:the\s+)?(?:session|worker|agent|job|process)|` +
		`(?:the\s+)?migration\s+file\s+in\s+the\s+repo)\s+)?` +
		`now(?:\s*\([^)]*\))?\s*$`)
	runNow = anchored(`\s+(?:(?:it|(?:the\s+)?(?:(?:repo\s+)?suite|tests?|job|process|` +
		`server|service))\s+)?now(?:\s*\([^)]*\))?\s*$`)
	checkNow = anchored(`\s+(?:the\s+)?(?:log|output|status|service|session|job)\s+` +
		`now(?:\s*\([^)]*\))?\s*$`)
	launchURL  = anchored(`\s+now\s*[—–-]\s*see\s+https?://\S+(?:\s+for\s+progress)?\s*$`)
	actualLog  = anchored(`\s+(?:the\s+)?actual\s+(?:log|output)\s*$`)
	healthy    = anchored(`\s+whether\b.*\b(?:healthy|ready|running|available|reachable|working)\s*$`)
	launchWith = anchored(`\s+with\s+(?:(?:corrected|updated|new)\s+` +
		`(?:arguments?|args?|options?|flags?|parameters?)|` +
		`globals?\s+before\s+(?:the\s+)?agent\s+name)\s*$`)
	// Action verbs for starting or inspecting tasks.
	launches = sync.OnceValue(func() map[string]bool {
		return map[string]bool{"launching": true, "relaunching": true, "starting": true, "restarting": true, "creating": true}
	})
	looks = sync.OnceValue(func() map[string]bool {
		return map[string]bool{"checking": true, "reading": true, "opening": true, "inspecting": true}
	})
)

// compiled returns an accessor that compiles expr with options on first use and returns the same regexp on every call.
func compiled(expr string, options ...regexp2.CompileOption) func() *regexp2.Regexp {
	return sync.OnceValue(func() *regexp2.Regexp { return regexp2.MustCompile(expr, options...) })
}

// anchored returns an accessor for pattern anchored to match the entire string, compiled on first use.
func anchored(pattern string) func() *regexp2.Regexp {
	return sync.OnceValue(func() *regexp2.Regexp { return whole(pattern) })
}

// Anchors pattern to match the entire string.
func whole(pattern string) *regexp2.Regexp {
	return regexp2.MustCompile(`\A(?:` + pattern + `)\z`)
}

// regexMeta lists the runes regexp2 reads as syntax outside a character class, the same set regexp2.Escape escapes.
const regexMeta = `\.+*?()|[]{}^$# `

// literal escapes text so a regexp2 pattern matches it exactly. A rune that is not printable is written as \x{hex}, which the parser
// reads back for every code point. regexp2.Escape writes such a rune as \u followed by as many hex digits as the code point needs, and \u
// reads exactly four, so a name holding a rune such as U+061C or U+E0041 fails to compile or matches a different rune.
func literal(text string) string {
	var b strings.Builder
	for _, r := range text {
		switch {
		case !unicode.IsPrint(r):
			b.WriteString(`\x{` + strconv.FormatInt(int64(r), 16) + `}`)
		case strings.ContainsRune(regexMeta, r):
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Reports whether re matches anywhere in text.
func found(re *regexp2.Regexp, text string) bool {
	m, _ := re.FindStringMatch(text)
	return m != nil
}

// Returns all non-overlapping matches of re in text in order.
func matches(re *regexp2.Regexp, text string) []*regexp2.Match {
	var out []*regexp2.Match
	m, _ := re.FindStringMatch(text)
	for m != nil {
		out = append(out, m)
		m, _ = re.FindNextMatch(m)
	}
	return out
}

// Reports whether text contains any substring in words.
func containsAny(text string, words []string) bool {
	return slices.ContainsFunc(words, func(word string) bool { return strings.Contains(text, word) })
}

// Returns up to the last n runes of text.
func last(text string, n int) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}
	return string(runes[len(runes)-n:])
}

// Builds a pattern matching an action launched on one of the configured provider agents, or a non-matching pattern if agents is empty.
// Agent names come from provider settings, so each is escaped with literal and matched as written.
func onAgent(agents []string) *regexp2.Regexp {
	var names []string
	for _, name := range agents {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" && !slices.Contains(names, literal(name)) {
			names = append(names, literal(name))
		}
	}
	slices.Sort(names)
	alternatives := strings.Join(names, "|")
	if alternatives == "" {
		alternatives = "(?!)"
	}
	return whole(`\s+(?:it|(?:the\s+)?(?:session|worker|agent|job|process))\s+on\s+(?:` + alternatives + `)(?:\s+via\s+acpx)?\s*$`)
}

// Reports whether a lowercased reply ends with an immediate present-tense action announcement (without questions, option lists, or substantial follow-up text).
func announced(text string, agents []string) bool {
	steps := map[string]bool{}
	for _, m := range matches(statusNumber(), text) {
		if m.GroupByName("label").String() == "step" {
			steps[m.GroupByName("number").String()] = true
		}
	}
	unnumbered, _ := statusNumber().Replace(text, "", -1, -1)
	numbered := len(steps) >= 2 || found(numberedItem(), unnumbered)
	if found(question(), text) {
		return false
	}
	runes := []rune(text)
	var agent *regexp2.Regexp
	for _, m := range matches(actionClause(), text) {
		action := m.GroupByName("action")
		if numbered || found(listItem(), string(runes[:action.RuneIndex])) {
			continue
		}
		tail := runes[m.RuneIndex+m.RuneLength:]
		clause, rest := string(tail), ""
		if end, _ := boundary().FindStringMatch(string(tail)); end != nil {
			clause, rest = string(tail[:end.RuneIndex]), string(tail[end.RuneIndex+end.RuneLength:])
		}
		if strings.TrimSpace(rest) != "" && !found(allowedTrailing(), rest) {
			continue
		}
		word := action.String()
		launch := launches()[word]
		cue := launch && found(launchNow(), clause) || word == "running" && found(runNow(), clause) ||
			word == "checking" && found(checkNow(), clause) || launch && found(launchURL(), clause)
		if !cue && launch {
			if agent == nil {
				agent = onAgent(agents)
			}
			cue = found(agent, clause)
		}
		cue = cue || looks()[word] && found(actualLog(), clause) || word == "checking" && found(healthy(), clause) ||
			launch && found(launchWith(), clause)
		if cue {
			return true
		}
	}
	return false
}

// Ack reports whether a tool-less reply merely acknowledges the request and promises future work. Requires zero tool results, at most 1,200 chars, no questions, and either a future-tense promise or an immediate action announcement. When workspace is true, the prompt or reply must reference the workspace.
func Ack(reply, asked string, results int, workspace bool, agents []string) bool {
	if results > 0 {
		return false
	}
	text := strings.ToLower(strings.TrimSpace(reply))
	if text == "" || len([]rune(text)) > ackLongest || found(question(), text) {
		return false
	}
	now := announced(text, agents)
	if !now && !found(future(), text) {
		return false
	}
	if !now && !containsAny(text, actions) {
		return false
	}
	if !workspace {
		return true
	}
	asked = strings.ToLower(strings.TrimSpace(asked))
	return containsAny(asked, places) || strings.Contains(asked, "~/") || strings.Contains(asked, "/") || containsAny(text, places)
}

const (
	// Maximum reply length and trailing window examined for announced next steps.
	trailingLongest = 400
	trailingEnd     = 160
	// Trailing window of reasoning text checked for an unfinished plan.
	planEnd = 240
	// Maximum length of a collapsed single-fragment reply.
	fragmentLongest = 24
)

var (
	// Next-step announcement at the very end of a reply.
	trailing = compiled(`(?:\blet me now\b|\bi(?:['\x{2019}])?ll now\b|\bi will now\b`+
		`|\bnow i(?:['\x{2019}]ll| will)\b|\bnext[,:] i\b)`+
		`[^.!?\n]{0,100}[.:\u2026]?\s*$`, regexp2.IgnoreCase)
	// First-person action plan at the end of reasoning text (English and Thai).
	plan = compiled(`(?:^|[.!?:。！？—–\n]\s*|\u2026\s*)`+
		`(?:let(?:['\x{2019}]s| me)\b|i(?:['\x{2019}]ll| will| need to| should| am going to|['\x{2019}]m going to)\b`+
		`|next[,:]? i\b|now i(?:['\x{2019}]ll| will| need to)\b|first[,:]? i(?:['\x{2019}]ll| will| need to)\b`+
		`|จะให้ผม|ผมจะ`+
		`|ต่อไป(?:จะ|ผมจะ)`+
		`|ขอ(?:เริ่ม|ลอง|ตรวจ|แก้|ส่ง|ทำ|ดู)`+
		`|จะ(?:เริ่ม|ลอง|ตรวจ|แก้|ส่ง|ทำ|ดู|รัน|ยิง))`+
		`[^.!?\n。！？]{0,160}(?:[.:\u2026]+)?\s*$`, regexp2.IgnoreCase)
	// Sentence-ending punctuation in Latin and CJK scripts.
	terminals = []string{".", "!", "?", "。", "！", "？"}
)

// Punctuation that indicates a fragment when followed by a letter (e.g., "?warming up").
const strayLeads = "?!,;:)]}"

// Trailing reports whether a short reply (<= 400 chars) ends by announcing an immediate next step without executing it.
func Trailing(reply string) bool {
	text := strings.TrimSpace(reply)
	if n := len([]rune(text)); n == 0 || n > trailingLongest {
		return false
	}
	return found(trailing(), last(text, trailingEnd))
}

// Planned reports whether reasoning-only output ends with a first-person plan to act.
func Planned(reasoning string) bool {
	text := strings.TrimSpace(reasoning)
	if text == "" {
		return false
	}
	return found(plan(), last(text, planEnd))
}

// Fragment reports whether a short reply (<= 24 chars, no terminal punctuation) looks like a collapsed fragment rather than a terse answer.
func Fragment(reply, asked string) bool {
	text := strings.TrimSpace(reply)
	runes := []rune(text)
	if len(runes) == 0 || len(runes) > fragmentLongest {
		return false
	}
	for _, end := range terminals {
		if strings.HasSuffix(text, end) {
			return false
		}
	}
	if strings.ContainsRune(strayLeads, runes[0]) && len(runes) > 1 && unicode.IsLetter(runes[1]) {
		return true
	}
	letters, latin := false, false
	for _, r := range runes {
		letters = letters || unicode.IsLetter(r)
		latin = latin || r <= unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsNumber(r))
	}
	if !letters || latin {
		return false
	}
	for _, r := range asked {
		if unicode.IsLetter(r) && r > unicode.MaxASCII {
			return false
		}
	}
	return true
}
