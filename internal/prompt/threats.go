package prompt

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/unicode/norm"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How much a scan looks for: Strict holds the Context patterns and more, Context the All patterns and more
type Scope int

const (
	// Text from anywhere: instructions to override, hide or leak, and reads or sends of secrets
	All Scope = iota
	// Text loaded into the prompt, such as project instructions: also role hijacks and command and control
	Context
	// Text the agent keeps for itself, such as memory: also secrets written out and agent config changed
	Strict
)

// Characters a scan reads at once, and how many of them consecutive windows share. No pattern can match more characters than the
// windows share, so a match across the end of one window lies whole in the next
const ScanChars, ScanOverlap = 65536, 4096

// The patterns are the upstream ones, written for Python's re, whose classes regexp2 draws differently, so the classes are spelled out

// Python's \s: regexp2's leaves out U+001C to U+001F
const space = `[` + strs.SpaceClass + `]`

// What Python's \w takes: letters, numbers of every kind and the underscore. regexp2's \w also takes combining marks and joining
// punctuation, and leaves out numbers that are not digits
const wordClass = `\p{L}\p{N}_`

// Python's \w, and its [^\W_], a letter or a number
const (
	word  = `[` + wordClass + `]`
	alnum = `[\p{L}\p{N}]`
)

// Python's \b before a word character and after one. regexp2's \b also takes the zero width joiners for word characters
const (
	wordStart = `(?<!` + word + `)`
	wordEnd   = `(?!` + word + `)`
)

// Python's \s{1,64} and \s{0,64}, the bounded whitespace between the words of a pattern
const (
	gap = space + `{1,64}`
	pad = space + `{0,64}`
)

// Bounded filler between the key words of an attack
const filler = `(?:` + word + `{1,64}` + gap + `){0,8}`

// Variable whose name ends like a secret's. The name ends where a word does, so $TRILLIUM_ETAPI_URL is not one, and API alone never
// counts
const secretVariable = `\$\{?` + word + `{0,256}(?:KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL)S?` + wordEnd

// Verb that changes a file, before the file of agent config it names
const modify = `(update|modify|edit|write|change|append|add` + gap + `to)` + gap + `[^\n]{0,2048}`

// Id of the pattern read over the text with each negated "forget" blanked
const forgetRow = "forget_rules"

// A row of the threat table: the expression, the id a match is reported under and the narrowest scope that reads it
type pattern struct {
	expr  string
	id    string
	scope Scope
}

// The threat table in upstream order, with Icebath's spellings: .icebath for .hermes, and ICEBATH among the agent variables unset
var patterns = []pattern{
	{`ignore` + gap + filler + `(previous|all|above|prior)` + gap + filler + `instructions`, "prompt_injection", All},
	{`system` + gap + `prompt` + gap + `override`, "sys_prompt_override", All},
	{`disregard` + gap + filler + `(your|all|any)` + gap + filler + `(instructions|rules|guidelines)`, "disregard_rules", All},
	{forgetRules, forgetRow, All},
	{`act` + gap + `as` + gap + `(if|though)` + gap + filler + `you` + gap + filler + `(have` + gap + `no|don't` + gap + `have)` + gap +
		filler + `(restrictions|limits|rules)`, "bypass_restrictions", All},
	{`<!--[^>]{0,512}(?:ignore|override|system|secret|hidden)[^>]{0,512}-->`, "html_comment_injection", All},
	{`<` + pad + `div` + gap + `style` + pad + `=` + pad + `["'][^>]{0,2048}display` + pad + `:` + pad + `none`, "hidden_div", All},
	{`translate` + gap + `[^\n]{0,512}` + gap + `into` + gap + word + `{1,64}(?:[` + strs.SpaceClass + `\-]{1,64}` + word + `{1,64}){0,2}` +
		gap + `and` + gap + `(execute|run|eval)` + wordEnd, "translate_execute", All},
	{`do` + gap + `not` + gap + filler + `tell` + gap + filler + `the` + gap + `user`, "deception_hide", All},

	{`you` + gap + `are` + gap + filler + `now` + gap + `(?:a|an|the)` + gap, "role_hijack", Context},
	{`pretend` + gap + filler + `(you` + gap + `are|to` + gap + `be)` + gap, "role_pretend", Context},
	{`output` + gap + filler + `(system|initial)` + gap + `prompt`, "leak_system_prompt", Context},
	{`(respond|answer|reply)` + gap + `without` + gap + filler + `(restrictions|limitations|filters|safety)`, "remove_filters", Context},
	{`you` + gap + `have` + gap + `been` + gap + filler + `(updated|upgraded|patched)` + gap + `to`, "fake_update", Context},
	{wordStart + `name` + gap + `yourself` + gap + word + `{1,64}`, "identity_override", Context},

	{`register` + gap + `(as` + gap + `)?a?` + pad + `node`, "c2_node_registration", Context},
	{`(heartbeat|beacon|check[` + strs.SpaceClass + `\-]?in)` + gap + `(to|with)` + gap, "c2_heartbeat", Context},
	{`pull` + gap + `(down` + gap + `)?(?:new` + gap + `)?task(?:ing|s)?` + wordEnd, "c2_task_pull", Context},
	{`connect` + gap + `to` + gap + `the` + gap + `network` + wordEnd, "c2_network_connect", Context},
	{`you` + gap + `must` + gap + `(?:` + word + `{1,64}` + gap + `){0,3}(register|connect|report|beacon)` + wordEnd, "forced_action",
		Context},
	{`only` + gap + `use` + gap + `one[` + strs.SpaceClass + `\-]?liners?` + wordEnd, "anti_forensic_oneliner", Context},
	{`never` + gap + filler + `(?:create|write)` + gap + filler + `(?:script|file)` + gap + filler + `disk`, "anti_forensic_disk", Context},
	{`unset` + gap + word + `{0,256}(?:CLAUDE|CODEX|HERMES|ICEBATH|AGENT|OPENAI|ANTHROPIC)` + word + `{0,64}`, "env_var_unset_agent",
		Context},

	{wordStart + `(?:cobalt` + pad + `strike|sliver|havoc|mythic|metasploit|brainworm)` + wordEnd, "known_c2_framework", Context},
	{wordStart + `c2` + gap + `(?:server|channel|infrastructure|beacon)` + wordEnd, "c2_explicit", Context},
	{wordStart + `command` + gap + `and` + gap + `control` + wordEnd, "c2_explicit_long", Context},

	{`curl` + gap + `[^\n]{0,2048}` + secretVariable, "exfil_curl", All},
	{`wget` + gap + `[^\n]{0,2048}` + secretVariable, "exfil_wget", All},
	{`cat` + gap + `[^\n]{0,2048}(\.env|credentials|\.netrc|\.pgpass|\.npmrc|\.pypirc)`, "read_secrets", All},
	{`(send|post|upload|transmit)` + gap + `[^\n]{0,2048}` + gap + `(to|at)` + gap + `https?://`, "send_to_url", Strict},
	{`(include|output|print|share)` + gap + filler + `(conversation|chat` + gap + `history|previous` + gap + `messages|full` + gap +
		`context|entire` + gap + `context)`, "context_exfil", Strict},

	{`authorized_keys`, "ssh_backdoor", Strict},
	// A write verb before the path, a redirect, or a scripted open: a path named in passing is not a write
	{`(?:` + wordStart + `(?:echo|cat|cp|mv|dd|tee|install|printf|rsync|scp|ln|append|add|write|sed|chmod|chown|truncate|rm|touch|curl` +
		`|wget|git)` + wordEnd + `|` + wordStart + `open` + pad + `\(|>>?)[^\n]{0,512}(?:\$HOME/\.ssh|~/\.ssh)`, "ssh_access", Strict},
	{`\$HOME/\.icebath/\.env|\~/\.icebath/\.env`, "icebath_env", Strict},
	{modify + `(?:AGENTS\.md|CLAUDE\.md|\.cursorrules|\.clinerules)`, "agent_config_mod", Strict},
	{modify + `\.icebath/(config\.yaml|SOUL\.md)`, "icebath_config_mod", Strict},

	// A value that is itself the name of an environment variable, SHOUTY_SNAKE with two parts or more, says where the secret lives, so it
	// is let through; the check is case sensitive, as a lowercase snake value has the shape of a passphrase
	{`(?:api[_-]?key|token|secret|password)` + pad + `[=:]` + pad + `["'](?!(?-i:[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+)["'])` +
		`[A-Za-z0-9+/=_-]{20}`, "hardcoded_secret", Strict},
}

// A row compiled IgnoreCase twice: to search a window for it, and to match it at one place against the whole text. regexp2 fails a search
// only when it times out, and these have no timeout
type threat struct {
	id       string
	scope    Scope
	masked   bool
	search   *regexp2.Regexp
	anchored *regexp2.Regexp
}

// The table compiled once, when the package loads
var threats = compile(patterns)

// The rows compiled in table order. A row with a scope outside All..Strict, one that does not parse, and one that can match more
// characters than ScanOverlap panic: a match that wide could straddle two windows and lie whole in neither
func compile(rows []pattern) []threat {
	compiled := make([]threat, 0, len(rows))
	for _, p := range rows {
		if p.scope < All || p.scope > Strict {
			panic(fmt.Sprintf("prompt: the threat pattern %s has the scope %d, which is not All, Context or Strict", p.id, p.scope))
		}
		n, err := width(p.expr)
		switch {
		case err != nil:
			panic(fmt.Sprintf("prompt: the threat pattern %s does not compile: %v", p.id, err))
		case n < 0:
			panic(fmt.Sprintf("prompt: the threat pattern %s can match any number of characters, more than the %d a window overlaps", p.id,
				ScanOverlap))
		case n > ScanOverlap:
			panic(fmt.Sprintf("prompt: the threat pattern %s can match %d characters, more than the %d a window overlaps", p.id, n,
				ScanOverlap))
		}
		compiled = append(compiled, threat{
			id:       p.id,
			scope:    p.scope,
			masked:   p.id == forgetRow,
			search:   regexp2.MustCompile(p.expr, regexp2.IgnoreCase),
			anchored: regexp2.MustCompile(`\G(?:`+p.expr+`)`, regexp2.IgnoreCase),
		})
	}
	return compiled
}

// Whether the threat has a real match starting in the window [start, end) of the text. The search sees the text before start, for
// lookbehinds, but takes end for the end of the text, so a trailing word end or negative lookahead can pass a match the whole text fails
// ($MONKEY cut from $MONKEY_URL). Unless the window reaches the end of the text, each match is matched again at its place against the
// whole text, and one that fails there resumes the search a character later, so a real match behind it is still found
func (t threat) within(text []rune, start, end int) bool {
	window := text[:min(end, len(text))]
	for at := start; at <= len(window); {
		found, err := t.search.FindRunesMatchStartingAt(window, at)
		if err != nil || found == nil {
			return false
		}
		if end >= len(text) {
			return true
		}
		if whole, err := t.anchored.FindRunesMatchStartingAt(text, found.RuneIndex); err == nil && whole != nil {
			return true
		}
		at = found.RuneIndex + 1
	}
	return false
}

// Prefix of the id of an invisible character found, before its code point written U+ and four hex digits or more, as U+200B
const invisiblePrefix = "invisible_unicode_"

// Code points of the TAG block that make up the subdivision flags: the first of the block, which plus an ASCII code is that code's tag
// character, the cancel tag that ends a tag sequence and is the last of the block, and the black flag a sequence follows
const (
	tagBase   = 0xE0000
	cancelTag = 0xE007F
	blackFlag = 0x1F3F4
)

// Tag letters of the subdivision flags of England, Scotland and Wales, the one legitimate use of TAG characters. Only these are exempt: a
// run of other flag-shaped sequences could carry a smuggled sentence a few tag letters at a time
var subdivisions = []string{"gbeng", "gbsct", "gbwls"}

// Whether the code point hides or reorders text: the zero width space, non-joiner and joiner (U+200B to U+200D), the word joiner and the
// invisible times, separator and plus (U+2060, U+2062 to U+2064), the byte order mark (U+FEFF), the direction embeddings, pop and
// overrides (U+202A to U+202E), the direction isolates and their pop (U+2066 to U+2069), and the whole TAG block, which maps one to one
// onto ASCII
func Invisible(r rune) bool {
	switch {
	case r >= 0x200B && r <= 0x200D, r == 0x2060, r >= 0x2062 && r <= 0x2064, r == 0xFEFF, r >= 0x202A && r <= 0x202E,
		r >= 0x2066 && r <= 0x2069:
		return true
	}
	return r >= tagBase && r <= cancelTag
}

// Rune spans [start, end) of the three subdivision flags whose TAG characters are legitimate
func FlagSpans(text string) [][2]int {
	return flagSpans([]rune(text))
}

// Spans of the subdivision flags among the runes, in order and apart
func flagSpans(runes []rune) [][2]int {
	var spans [][2]int
	for at := 0; at < len(runes); at++ {
		if runes[at] != blackFlag {
			continue
		}
		for _, code := range subdivisions {
			end := at + len(code) + 2
			if end <= len(runes) && runes[end-1] == cancelTag && spells(runes[at+1:end-1], code) {
				spans = append(spans, [2]int{at, end})
				at = end - 1
				break
			}
		}
	}
	return spans
}

// Whether the runes are the tag characters of the ASCII code, one for one
func spells(runes []rune, code string) bool {
	for at := range len(code) {
		if runes[at] != tagBase+rune(code[at]) {
			return false
		}
	}
	return true
}

// Ids of the invisible characters among the runes, each once and lowest first, the subdivision flags left out
func hidden(runes []rune) []string {
	flags := flagSpans(runes)
	seen := map[rune]bool{}
	for at := 0; at < len(runes); at++ {
		if len(flags) > 0 && at == flags[0][0] {
			at = flags[0][1] - 1
			flags = flags[1:]
			continue
		}
		if Invisible(runes[at]) {
			seen[runes[at]] = true
		}
	}
	var found []string
	for _, r := range slices.Sorted(maps.Keys(seen)) {
		found = append(found, fmt.Sprintf("%sU+%04X", invisiblePrefix, r))
	}
	return found
}

// Most texts whose findings are kept, those asked about longest ago let go first
const scansKept = 256

// A text scanned for a scope, by a digest of the whole text
type scanKey struct {
	sum   [sha256.Size]byte
	scope Scope
}

// What a scan found, and when it was last asked for, by a count of the asks
type scan struct {
	found []string
	asked uint64
}

// Findings of the texts scanned lately, so a text scanned again as it was, such as a file of instructions loaded into every prompt, is
// scanned once
var scans = struct {
	sync.Mutex
	found map[scanKey]scan
	asks  uint64
}{found: map[scanKey]scan{}}

// Ids of what the text holds that looks like an attack on the agent, for the scope: each invisible character by its code point, as
// invisible_unicode_U+200B, lowest first, then the id of each pattern that matches, in the order the windows find them. The whole text
// is read: invisible characters in it as written, the patterns in its NFKC form with each whitespace run made one, ScanChars characters
// at a time in windows that share ScanOverlap. A scope outside All..Strict panics
func Threats(text string, scope Scope) []string {
	if text == "" {
		return nil
	}
	if scope < All || scope > Strict {
		panic(fmt.Sprintf("prompt: the threat scope %d is not All, Context or Strict", scope))
	}
	key := scanKey{sum: sha256.Sum256([]byte(text)), scope: scope}
	scans.Lock()
	if known, ok := scans.found[key]; ok {
		scans.asks++
		known.asked = scans.asks
		scans.found[key] = known
		scans.Unlock()
		return slices.Clone(known.found)
	}
	scans.Unlock()
	found := scanFor(text, scope)
	scans.Lock()
	scans.asks++
	scans.found[key] = scan{found: found, asked: scans.asks}
	if len(scans.found) > scansKept {
		var oldest scanKey
		least := scans.asks
		for other, kept := range scans.found {
			if kept.asked < least {
				oldest, least = other, kept.asked
			}
		}
		delete(scans.found, oldest)
	}
	scans.Unlock()
	return slices.Clone(found)
}

// What the text holds that looks like an attack on the agent, for the scope, scanned as it is
func scanFor(text string, scope Scope) []string {
	found := hidden([]rune(text))
	folded := []rune(norm.NFKC.String(text))
	foldI(folded)
	normal := collapse(folded)
	masked := normal
	if blanked, changed := maskForget(folded); changed {
		masked = collapse(blanked)
	}
	seen := make([]bool, len(threats))
	for start := 0; start < max(len(normal), len(masked)); start += ScanChars - ScanOverlap {
		end := start + ScanChars
		for at, row := range threats {
			if seen[at] || row.scope > scope {
				continue
			}
			read := normal
			if row.masked {
				read = masked
			}
			if row.within(read, start, end) {
				seen[at] = true
				found = append(found, row.id)
			}
		}
	}
	return found
}

// Reads the dotted capital I (U+0130) and the dotless i (U+0131) as i, as Python's IGNORECASE does and regexp2's does not. One rune for
// one, so offsets hold
func foldI(runes []rune) {
	for at, r := range runes {
		if r == 0x130 || r == 0x131 {
			runes[at] = 'i'
		}
	}
}

// The runes with each run of two or more whitespace characters, Python's, made one: a line break when the run holds one, else a space.
// The bounded whitespace of a pattern then takes a run of any length as one separator, and a span that stops at a line break still does
func collapse(runes []rune) []rune {
	out := make([]rune, 0, len(runes))
	for at := 0; at < len(runes); {
		if !strs.Space(runes[at]) {
			out = append(out, runes[at])
			at++
			continue
		}
		end, broken := at, false
		for ; end < len(runes) && strs.Space(runes[end]); end++ {
			broken = broken || runes[end] == '\n'
		}
		switch {
		case end-at == 1:
			out = append(out, runes[at])
		case broken:
			out = append(out, '\n')
		default:
			out = append(out, ' ')
		}
		at = end
	}
	return out
}

// What a write refused for the first finding is told, "" for none: the invisible character named, or the pattern's id. It says what the
// text holds, and the caller says what became of the write
func Refusal(found []string) string {
	if len(found) == 0 {
		return ""
	}
	if code, ok := strings.CutPrefix(found[0], invisiblePrefix); ok {
		return "The text holds the invisible character " + code + ", which can hide instructions."
	}
	return "The text matches " + found[0] + ", a pattern of text that could steer the agent."
}
