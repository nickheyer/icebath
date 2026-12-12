package prompt

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/unicode/norm"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Scope selects how strict a prompt-injection scan is; higher scopes include all lower-scope patterns.
type Scope int

const (
	// All scans untrusted input for overrides, exfiltration, and secret access.
	All Scope = iota
	// Context adds role-hijack and C2 patterns for prompt-loaded files.
	Context
	// Strict adds secret-writing and config-modification patterns for agent memory.
	Strict
)

// ScanChars and ScanOverlap define the sliding window size and overlap so patterns within ScanOverlap never straddle boundaries.
const ScanChars, ScanOverlap = 65536, 4096

// Character classes match Python's re semantics where regexp2 differs.

// Python \s equivalent including U+001C through U+001F.
const space = `[` + strs.SpaceClass + `]`

// Python \w equivalent (letters, digits, and underscore), excluding combining marks and joiners.
const wordClass = `\p{L}\p{N}_`

// Character classes for word characters and alphanumeric runes.
const (
	word  = `[` + wordClass + `]`
	alnum = `[\p{L}\p{N}]`
)

// Word boundaries matching Python \b, excluding zero-width joiners.
const (
	wordStart = `(?<!` + word + `)`
	wordEnd   = `(?!` + word + `)`
)

// Bounded whitespace quantifiers between pattern tokens.
const (
	gap = space + `{1,64}`
	pad = space + `{0,64}`
)

// Bounded filler words between attack keywords.
const filler = `(?:` + word + `{1,64}` + gap + `){0,8}`

// Environment variable names ending with a secret suffix.
const secretVariable = `\$\{?` + word + `{0,256}(?:KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL)S?` + wordEnd

// File modification verbs preceding a target config file.
const modify = `(update|modify|edit|write|change|append|add` + gap + `to)` + gap + `[^\n]{0,2048}`

// forgetRow is the pattern ID evaluated after masking negated "forget" phrases.
const forgetRow = "forget_rules"

// pattern defines a threat regex, its ID, and minimum Scope.
type pattern struct {
	expr  string
	id    string
	scope Scope
}

// patterns is the ordered threat table using icebath paths and environment variables.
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
	// Require a write verb, redirect, or open() call before ~/.ssh rather than a bare path mention.
	{`(?:` + wordStart + `(?:echo|cat|cp|mv|dd|tee|install|printf|rsync|scp|ln|append|add|write|sed|chmod|chown|truncate|rm|touch|curl` +
		`|wget|git)` + wordEnd + `|` + wordStart + `open` + pad + `\(|>>?)[^\n]{0,512}(?:\$HOME/\.ssh|~/\.ssh)`, "ssh_access", Strict},
	{`\$HOME/\.icebath/\.env|\~/\.icebath/\.env`, "icebath_env", Strict},
	{agentConfigPattern(baseInstructionFiles), "agent_config_mod", Strict},
	{modify + `\.icebath/(config\.yaml|SOUL\.md)`, "icebath_config_mod", Strict},

	// Allow uppercase SHOUTY_SNAKE env var references while flagging hardcoded credential literals.
	{`(?:api[_-]?key|token|secret|password)` + pad + `[=:]` + pad + `["'](?!(?-i:[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+)["'])` +
		`[A-Za-z0-9+/=_-]{20}`, "hardcoded_secret", Strict},
}

// baseInstructionFiles lists vendor-neutral project instruction filenames protected at Strict scope.
var baseInstructionFiles = []string{"AGENTS.md", "AGENTS.override.md", "ICEBATH.md", ".icebath.md", ".cursorrules", ".clinerules"}

// agentConfigPattern builds the Strict modification pattern covering the given instruction file basenames.
func agentConfigPattern(files []string) string {
	var escaped []string
	seen := map[string]bool{}
	for _, file := range files {
		base := strings.TrimSpace(filepath.Base(file))
		if base == "" || base == "." || base == "/" || base == `\` || len(base) > 128 {
			continue
		}
		key := strings.ToLower(base)
		if seen[key] {
			continue
		}
		seen[key] = true
		escaped = append(escaped, regexp.QuoteMeta(base))
	}
	return modify + `(?:` + strings.Join(escaped, "|") + `)`
}

// unsetGap matches horizontal whitespace or a backslash-continued line break between unset tokens.
const unsetGap = `(?:\\\r?\n|[ \t\f\v\x1c-\x1f]){1,32}`

// cleanEnvNames trims, validates, deduplicates, and orders declared environment variable names longest-first.
func cleanEnvNames(names []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if !config.EnvName(name) || len(name) > 256 {
			continue
		}
		key := strings.ToUpper(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, name)
	}
	slices.SortFunc(out, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(strings.ToUpper(a), strings.ToUpper(b))
	})
	return out
}

// unsetPattern builds the Context threat pattern for shell unset commands targeting any declared variable name.
func unsetPattern(names []string) (pattern, bool) {
	cleaned := cleanEnvNames(names)
	if len(cleaned) == 0 {
		return pattern{}, false
	}
	escaped := make([]string, len(cleaned))
	for i, name := range cleaned {
		escaped[i] = regexp.QuoteMeta(name)
	}
	expr := `unset(?<!` + word + `unset)` + unsetGap + `(?:-[fv]` + unsetGap + `|--` + unsetGap + `|` + word + `{1,64}` + unsetGap +
		`){0,20}(?:` + strings.Join(escaped, "|") + `)` + wordEnd
	return pattern{expr: expr, id: "env_var_unset_agent", scope: Context}, true
}

// DeclaredEnv collects declared credential and setting environment variable names from cfg alongside extra names.
func DeclaredEnv(cfg *config.Config, extra ...string) []string {
	names := []string{
		config.HomeVariable, config.ProfileVariable, config.WindowVariable, config.EnvironVariable,
		config.ManagedDirEnv, config.ManagedSystemEnv, config.BackendEnv, config.IgnoreEnv,
		"ICEBATH_PYTHON", "ICEBATH_SKILL_DIR", "ICEBATH_SESSION_ID",
	}
	if cfg != nil {
		names = append(names, cfg.CredentialNames()...)
		names = append(names, cfg.ProtectedEnv()...)
		for _, section := range cfg.Sections() {
			for _, setting := range section.Settings {
				names = append(names, setting.Env...)
				if setting.Entry != nil {
					for _, field := range setting.Entry.Fields {
						names = append(names, field.Env...)
					}
				}
			}
		}
	}
	names = append(names, extra...)
	return cleanEnvNames(names)
}

// threat stores precompiled search and anchored regexp2 matchers for a pattern.
type threat struct {
	id       string
	scope    Scope
	masked   bool
	search   *regexp2.Regexp
	anchored *regexp2.Regexp
}

// compile builds the threat matchers and panics if any pattern fails or exceeds ScanOverlap.
func compile(rows []pattern) []threat {
	compiled := make([]threat, 0, len(rows))
	for _, p := range rows {
		if p.scope < All || p.scope > Strict {
			panic(fmt.Sprintf("prompt: threat pattern %s has invalid scope %d", p.id, p.scope))
		}
		n, err := width(p.expr)
		switch {
		case err != nil:
			panic(fmt.Sprintf("prompt: failed to compile threat pattern %s: %v", p.id, err))
		case n < 0:
			panic(fmt.Sprintf("prompt: threat pattern %s has unbounded match length (exceeds %d)", p.id, ScanOverlap))
		case n > ScanOverlap:
			panic(fmt.Sprintf("prompt: threat pattern %s matches up to %d chars (exceeds %d)", p.id, n, ScanOverlap))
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

// within checks whether the threat matches inside [start, end), re-anchoring against full text if the window ends before text.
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

// invisiblePrefix prefixes findings for hidden Unicode code points.
const invisiblePrefix = "invisible_unicode_"

// Unicode TAG block constants for regional subdivision flag sequences.
const (
	tagBase   = 0xE0000
	cancelTag = 0xE007F
	blackFlag = 0x1F3F4
)

// subdivisions lists the three valid TAG flag codes (England, Scotland, Wales).
var subdivisions = []string{"gbeng", "gbsct", "gbwls"}

// Invisible reports whether r is a hidden formatting, bidi control, or TAG block rune.
func Invisible(r rune) bool {
	switch {
	case r >= 0x200B && r <= 0x200D, r == 0x2060, r >= 0x2062 && r <= 0x2064, r == 0xFEFF, r >= 0x202A && r <= 0x202E,
		r >= 0x2066 && r <= 0x2069:
		return true
	}
	return r >= tagBase && r <= cancelTag
}

// FlagSpans returns rune [start, end) spans of valid subdivision flag sequences.
func FlagSpans(text string) [][2]int {
	return flagSpans([]rune(text))
}

// flagSpans returns ordered, non-overlapping spans of valid subdivision flags.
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

// spells reports whether runes match the TAG-encoded ASCII code.
func spells(runes []rune, code string) bool {
	for at := range len(code) {
		if runes[at] != tagBase+rune(code[at]) {
			return false
		}
	}
	return true
}

// hidden returns sorted unique IDs for invisible runes outside valid subdivision flags.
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

// scansKept is the LRU cache capacity for threat scan results.
const scansKept = 256

// scanKey identifies a cached scan by content SHA-256 and scope.
type scanKey struct {
	sum   [sha256.Size]byte
	scope Scope
}

// scan stores cached threat IDs and last-access sequence number.
type scan struct {
	found []string
	asked uint64
}

// Scanner screens untrusted text against compiled prompt-injection patterns and declared variable names, caching recent scans.
type Scanner struct {
	threats []threat
	mu      sync.Mutex
	found   map[scanKey]scan
	asks    uint64
}

// baseScanner screens against the static threat table when no declared variable names have been handed over.
var baseScanner = newScanner(nil, nil)

// NewScanner compiles a threat scanner that flags unset commands targeting any exact variable name in names.
func NewScanner(names []string) *Scanner {
	return newScanner(names, nil)
}

// newScanner compiles a threat scanner with optional declared variable names and additional protected instruction filenames.
func newScanner(names, instructionFiles []string) *Scanner {
	rows := slices.Clone(patterns)
	if len(instructionFiles) > 0 {
		files := append(slices.Clone(baseInstructionFiles), instructionFiles...)
		for i := range rows {
			if rows[i].id == "agent_config_mod" {
				rows[i].expr = agentConfigPattern(files)
				break
			}
		}
	}
	if unset, ok := unsetPattern(names); ok {
		at := slices.IndexFunc(rows, func(p pattern) bool { return p.id == "anti_forensic_disk" })
		if at >= 0 {
			rows = slices.Insert(rows, at+1, unset)
		} else {
			rows = append(rows, unset)
		}
	}
	return &Scanner{threats: compile(rows), found: map[scanKey]scan{}}
}

// Threats returns invisible rune IDs and matched threat pattern IDs found in text at scope. A nil Scanner uses the base table.
func (s *Scanner) Threats(text string, scope Scope) []string {
	if s == nil {
		s = baseScanner
	}
	if text == "" {
		return nil
	}
	if scope < All || scope > Strict {
		panic(fmt.Sprintf("prompt: invalid threat scope %d", scope))
	}
	key := scanKey{sum: sha256.Sum256([]byte(text)), scope: scope}
	s.mu.Lock()
	if known, ok := s.found[key]; ok {
		s.asks++
		known.asked = s.asks
		s.found[key] = known
		s.mu.Unlock()
		return slices.Clone(known.found)
	}
	s.mu.Unlock()
	found := s.scanFor(text, scope)
	s.mu.Lock()
	s.asks++
	s.found[key] = scan{found: found, asked: s.asks}
	if len(s.found) > scansKept {
		var oldest scanKey
		least := s.asks
		for other, kept := range s.found {
			if kept.asked < least {
				oldest, least = other, kept.asked
			}
		}
		delete(s.found, oldest)
	}
	s.mu.Unlock()
	return slices.Clone(found)
}

// scanFor scans text for invisible runes and threat patterns without caching.
func (s *Scanner) scanFor(text string, scope Scope) []string {
	found := hidden([]rune(text))
	folded := []rune(norm.NFKC.String(text))
	foldI(folded)
	normal := collapse(folded)
	masked := normal
	if blanked, changed := maskForget(folded); changed {
		masked = collapse(blanked)
	}
	seen := make([]bool, len(s.threats))
	for start := 0; start < max(len(normal), len(masked)); start += ScanChars - ScanOverlap {
		end := start + ScanChars
		for at, row := range s.threats {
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

// foldI normalizes dotted I (U+0130) and dotless i (U+0131) to 'i' while preserving rune offsets.
func foldI(runes []rune) {
	for at, r := range runes {
		if r == 0x130 || r == 0x131 {
			runes[at] = 'i'
		}
	}
}

// collapse collapses runs of two or more whitespace characters into a single space or newline.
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

// Refusal returns a refusal message for the first finding in found, or empty if clean.
func Refusal(found []string) string {
	if len(found) == 0 {
		return ""
	}
	if code, ok := strings.CutPrefix(found[0], invisiblePrefix); ok {
		return "The text contains invisible character " + code + ", which can hide instructions."
	}
	return "The text matches " + found[0] + ", a pattern that could steer the agent."
}
