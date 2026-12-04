package promise

import (
	"slices"
	"strings"
	"unicode"

	"github.com/dlclark/regexp2/v2"
)

// How the setting of going on after a reply that only says what it will do stands for a model
type Mode int

const (
	// No reply is sent back for promising work
	Off Mode = iota
	// A reply is sent back only when the user's message or the reply names the workspace: a folder, a file, the code, a path. What
	// Automatic gives a model on the Codex request format
	Workspace
	// Every reply that promises work is sent back
	All
)

// Words a setting may hold besides Automatic, and whether each turns it on
var words = map[string]bool{"true": true, "always": true, "yes": true, "on": true, "false": false, "never": false, "no": false, "off": false}

// Mode the setting gives the model: on or off by a toggle or a word. For a list of parts of model names, on for a model whose name holds
// one and off for the others. Else Automatic, which is Workspace on the Codex request format and Off on any other
func ModeOf(setting any, model string, codex bool) Mode {
	switch value := setting.(type) {
	case bool:
		if value {
			return All
		}
		return Off
	case string:
		if on, ok := words[strings.ToLower(strings.TrimSpace(value))]; ok {
			if on {
				return All
			}
			return Off
		}
	case []any:
		var parts []string
		for _, part := range value {
			if text, ok := part.(string); ok {
				parts = append(parts, text)
			}
		}
		return listed(parts, model)
	case []string:
		return listed(value, model)
	}
	if codex {
		return Workspace
	}
	return Off
}

// All for a model whose name holds one of the parts, a blank part naming none, otherwise Off
func listed(parts []string, model string) Mode {
	model = strings.ToLower(model)
	for _, part := range parts {
		if part = strings.ToLower(strings.TrimSpace(part)); part != "" && strings.Contains(model, part) {
			return All
		}
	}
	return Off
}

// Most characters of a reply that can be an acknowledgement promising work
const ackLongest = 1200

var (
	// A promise in the future tense
	future = regexp2.MustCompile(`\b(i['']ll|i will|let me|i can do that|i can help with that)\b`)
	// Words of the action a promise names
	actions = []string{"look into", "look at", "inspect", "scan", "check", "analyz", "review", "explore", "read", "open", "run", "test", "fix",
		"debug", "search", "find", "walkthrough", "report back", "summarize"}
	// Words that name the workspace
	places = []string{"directory", "current directory", "current dir", "cwd", "repo", "repository", "codebase", "project", "folder",
		"filesystem", "file tree", "files", "path"}

	// An action announced in the present at the start of a sentence, after a list mark or after ", then"
	actionClause = regexp2.MustCompile(`(?:^|[.!\u2026—–]\s+|\n+\s*|,\s+then\s+)` +
		`(?:(?<transition>then)\s+)?` +
		`(?<action>(?:re)?launching|(?:re)?starting|creating|` +
		`checking|running|writing|opening|reading|inspecting|reviewing|` +
		`testing|debugging|searching|fixing)\b`)
	// The mark of an item of a list just before an action
	listItem = regexp2.MustCompile(`(?:^|\n)\s*(?:[-*+]|\d+[.)])\s*$`)
	// An item of a numbered list
	numberedItem = regexp2.MustCompile(`(?:^|\s)(\d+)[.)](?=\s)`)
	// A number that tells how a process stands rather than an item of a list, such as "Exit code 1." or "Step 2."
	statusNumber = regexp2.MustCompile(`\b(?<label>exit\s+code|attempt|step|retry)\s+(?<number>\d+)[.)](?=\s)`)
	// A question mark that ends a sentence
	question = regexp2.MustCompile(`\?(?=\s|$|["''”)\\])`)
	// The end of a sentence
	boundary = regexp2.MustCompile(`(?:[.!\u2026](?=\s|$)|\?(?=\s|$|["''”)\\])|\n+)`)
	// A sentence that may follow an announced action without making it a report
	allowedTrailing = whole(`\s*(?:will\s+report\s+back|` +
		`then\s+(?:launching|relaunching|starting|restarting|creating)\s+` +
		`(?:it|(?:the\s+)?(?:session|worker|agent|job|process))|` +
		`(?:checking|reading|opening|inspecting)\s+(?:the\s+)?(?:log|output))` +
		`\s*[.!\u2026]?\s*$`)
	// Cues that an announced action starts now, each the whole rest of its sentence
	launchNow = whole(`\s+(?:(?:it|(?:the\s+)?(?:session|worker|agent|job|process)|` +
		`(?:the\s+)?migration\s+file\s+in\s+the\s+repo)\s+)?` +
		`now(?:\s*\([^)]*\))?\s*$`)
	runNow = whole(`\s+(?:(?:it|(?:the\s+)?(?:(?:repo\s+)?suite|tests?|job|process|` +
		`server|service))\s+)?now(?:\s*\([^)]*\))?\s*$`)
	checkNow = whole(`\s+(?:the\s+)?(?:log|output|status|service|session|job)\s+` +
		`now(?:\s*\([^)]*\))?\s*$`)
	launchURL  = whole(`\s+now\s*[—–-]\s*see\s+https?://\S+(?:\s+for\s+progress)?\s*$`)
	actualLog  = whole(`\s+(?:the\s+)?actual\s+(?:log|output)\s*$`)
	healthy    = whole(`\s+whether\b.*\b(?:healthy|ready|running|available|reachable|working)\s*$`)
	launchWith = whole(`\s+with\s+(?:(?:corrected|updated|new)\s+` +
		`(?:arguments?|args?|options?|flags?|parameters?)|` +
		`globals?\s+before\s+(?:the\s+)?agent\s+name)\s*$`)
	// Actions that start something, and those that look at what it wrote
	launches = map[string]bool{"launching": true, "relaunching": true, "starting": true, "restarting": true, "creating": true}
	looks    = map[string]bool{"checking": true, "reading": true, "opening": true, "inspecting": true}
)

// Pattern that matches only the whole of a text
func whole(pattern string) *regexp2.Regexp {
	return regexp2.MustCompile(`\A(?:` + pattern + `)\z`)
}

// Whether the pattern matches anywhere in the text
func found(re *regexp2.Regexp, text string) bool {
	m, _ := re.FindStringMatch(text)
	return m != nil
}

// Every match of the pattern in the text, in order, none overlapping
func matches(re *regexp2.Regexp, text string) []*regexp2.Match {
	var out []*regexp2.Match
	m, _ := re.FindStringMatch(text)
	for m != nil {
		out = append(out, m)
		m, _ = re.FindNextMatch(m)
	}
	return out
}

// Whether the text holds one of the words
func containsAny(text string, words []string) bool {
	return slices.ContainsFunc(words, func(word string) bool { return strings.Contains(text, word) })
}

// The last n characters of the text, all of it when shorter
func last(text string, n int) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}
	return string(runes[len(runes)-n:])
}

// Cue of an action started on one of the agents that run as providers here, the whole rest of its sentence. One that matches nothing for
// none
func onAgent(agents []string) *regexp2.Regexp {
	var names []string
	for _, name := range agents {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" && !slices.Contains(names, regexp2.Escape(name)) {
			names = append(names, regexp2.Escape(name))
		}
	}
	slices.Sort(names)
	alternatives := strings.Join(names, "|")
	if alternatives == "" {
		alternatives = "(?!)"
	}
	return whole(`\s+(?:it|(?:the\s+)?(?:session|worker|agent|job|process))\s+on\s+(?:` + alternatives + `)(?:\s+via\s+acpx)?\s*$`)
}

// Whether a lowered reply ends on an action announced in the present with a cue that it starts now, such as "Launching it now." or
// "Exited — checking the actual log.": never in a reply that asks a question or lists options, nor one whose action is followed by more
// than a sentence that only says it reports back or what it launches next
func announced(text string, agents []string) bool {
	steps := map[string]bool{}
	for _, m := range matches(statusNumber, text) {
		if m.GroupByName("label").String() == "step" {
			steps[m.GroupByName("number").String()] = true
		}
	}
	unnumbered, _ := statusNumber.Replace(text, "", -1, -1)
	numbered := len(steps) >= 2 || found(numberedItem, unnumbered)
	if found(question, text) {
		return false
	}
	runes := []rune(text)
	var agent *regexp2.Regexp
	for _, m := range matches(actionClause, text) {
		action := m.GroupByName("action")
		if numbered || found(listItem, string(runes[:action.RuneIndex])) {
			continue
		}
		tail := runes[m.RuneIndex+m.RuneLength:]
		clause, rest := string(tail), ""
		if end, _ := boundary.FindStringMatch(string(tail)); end != nil {
			clause, rest = string(tail[:end.RuneIndex]), string(tail[end.RuneIndex+end.RuneLength:])
		}
		if strings.TrimSpace(rest) != "" && !found(allowedTrailing, rest) {
			continue
		}
		word := action.String()
		launch := launches[word]
		cue := launch && found(launchNow, clause) || word == "running" && found(runNow, clause) || word == "checking" && found(checkNow, clause) ||
			launch && found(launchURL, clause)
		if !cue && launch {
			if agent == nil {
				agent = onAgent(agents)
			}
			cue = found(agent, clause)
		}
		cue = cue || looks[word] && found(actualLog, clause) || word == "checking" && found(healthy, clause) || launch && found(launchWith, clause)
		if cue {
			return true
		}
	}
	return false
}

// Whether a reply that calls no tool only acknowledges the task and says what it will do, so nothing of what it promises was done: a reply
// of at most 1,200 characters, before any tool gave a result to the request it answers, that promises in the future tense an action ("I'll
// look into...", "Let me check..."), or that ends on an action announced with a cue that it starts now. Never one that asks the user
// anything. Reply is the text the user reads, asked what the user sent, results the tool results since. With workspace, only when the
// message or the reply names the workspace. Agents are the names, aliases and programs of the agents that run as providers here, which a
// launch on one names
func Ack(reply, asked string, results int, workspace bool, agents []string) bool {
	if results > 0 {
		return false
	}
	text := strings.ToLower(strings.TrimSpace(reply))
	if text == "" || len([]rune(text)) > ackLongest || found(question, text) {
		return false
	}
	now := announced(text, agents)
	if !now && !found(future, text) {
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
	// Most characters of a reply whose end is read for a next step it announces, and of its end that is read
	trailingLongest = 400
	trailingEnd     = 160
	// Characters of the end of reasoning read for a plan
	planEnd = 240
	// Most characters of a reply that can be a fragment
	fragmentLongest = 24
)

var (
	// A next step announced at the very end of a reply
	trailing = regexp2.MustCompile(`(?:\blet me now\b|\bi(?:[''])?ll now\b|\bi will now\b`+
		`|\bnow i(?:['']ll| will)\b|\bnext[,:] i\b)`+
		`[^.!?\n]{0,100}[.:\u2026]?\s*$`, regexp2.IgnoreCase)
	// A first person plan to act at the end of reasoning, in English and in Thai
	plan = regexp2.MustCompile(`(?:^|[.!?:。！？—–\n]\s*|\u2026\s*)`+
		`(?:let(?:['']s| me)\b|i(?:['']ll| will| need to| should| am going to|['']m going to)\b`+
		`|next[,:]? i\b|now i(?:['']ll| will| need to)\b|first[,:]? i(?:['']ll| will| need to)\b`+
		`|จะให้ผม|ผมจะ`+
		`|ต่อไป(?:จะ|ผมจะ)`+
		`|ขอ(?:เริ่ม|ลอง|ตรวจ|แก้|ส่ง|ทำ|ดู)`+
		`|จะ(?:เริ่ม|ลอง|ตรวจ|แก้|ส่ง|ทำ|ดู|รัน|ยิง))`+
		`[^.!?\n。！？]{0,160}(?:[.:\u2026]+)?\s*$`, regexp2.IgnoreCase)
	// Marks that end a sentence, in Latin and in CJK punctuation
	terminals = []string{".", "!", "?", "。", "！", "？"}
)

// Punctuation a fragment may start with when a letter follows it, such as "?warming up"
const strayLeads = "?!,;:)]}"

// Whether a short reply ends on a next step it announces but did not take, such as "Found the config file. Let me now update it.": at
// most 400 characters, the announcement at its very end
func Trailing(reply string) bool {
	text := strings.TrimSpace(reply)
	if n := len([]rune(text)); n == 0 || n > trailingLongest {
		return false
	}
	return found(trailing, last(text, trailingEnd))
}

// Whether reasoning, the only thing a reply gave, ends on a first person plan to act, such as "I need to check the log." or "ผมจะตรวจโค้ด"
func Planned(reasoning string) bool {
	text := strings.TrimSpace(reasoning)
	if text == "" {
		return false
	}
	return found(plan, last(text, planEnd))
}

// Whether a reply that ends the work reads as a fragment the model collapsed into rather than a terse answer: at most 24 characters with
// no end of a sentence, either a stray mark before a letter ("?warming up", ",and") or words of a script other than Latin while the user
// wrote in Latin letters alone ("пар" to an English request). Asked is what the user sent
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
