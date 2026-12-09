package skills

import (
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Version of the guard's rules, stamped on each scan it caches so a verdict expires with the rules that gave it
const scannerVersion = "skills-guard-v17"

// Repositories whose skills install as trusted
var trustedRepos = map[string]bool{
	"openai/skills": true, "anthropics/skills": true, "huggingface/skills": true, "NVIDIA/skills": true, "wandb/skills": true,
	"qdrant/skills": true, "pinecone-io/skills": true, "makenotion/skills": true, "Airtable/skills": true, "Shopify/Shopify-AI-Toolkit": true,
}

// What a verdict means for an install by the trust of its source: for safe, caution and dangerous
var policy = map[string][3]string{
	"builtin":       {"allow", "allow", "allow"},
	"trusted":       {"allow", "allow", "block"},
	"community":     {"allow", "block", "block"},
	"agent-created": {"allow", "allow", "ask"},
}

// One threat pattern of the guard
type threat struct {
	re          *regexp2.Regexp
	id          string
	severity    string
	category    string
	description string
}

// A case blind pattern of upstream's, written for Python's re and read by regexp2 as Python reads it
func threatOf(pattern, id, severity, category, description string) threat {
	return threat{regexp2.MustCompile(pythonic(pattern, true), regexp2.IgnoreCase), id, severity, category, description}
}

// What Python's \w takes, as the inside of a class: letters, numbers of every kind and the underscore. regexp2's \w also takes combining
// marks and joining punctuation, and leaves out the numbers that are not digits
const pyWordClass = `\p{L}\p{N}_`

// Python's \b and \B, read over its \w. regexp2's also count the zero width joiners as word characters
const (
	pyBoundary    = `(?:(?<=[` + pyWordClass + `])(?![` + pyWordClass + `])|(?<![` + pyWordClass + `])(?=[` + pyWordClass + `]))`
	pyNonBoundary = `(?:(?<=[` + pyWordClass + `])(?=[` + pyWordClass + `])|(?<![` + pyWordClass + `])(?![` + pyWordClass + `]))`
)

// The dotted capital I and the dotless i, which Python's IGNORECASE reads as an i and regexp2's does not. Written as a range, since
// regexp2 lowers a lone U+0130 of a class it reads without regard to case into a plain i
const dottedI = `\x{130}-\x{131}`

// A pattern written for Python's re as regexp2 reads it the same way: \s, \S, \w, \W, \b and \B as Python draws them, \Z as the very end
// of the text, and in a part read without regard to case every i, alone or in a class, also taking the dotted capital I and the dotless
// i. A part inside (?-i:...) keeps its case. ignoreCase says whether the pattern is compiled without regard to case. The text is never
// changed, so what a case sensitive part matches stays what Python's matches
func pythonic(pattern string, ignoreCase bool) string {
	runes := []rune(pattern)
	var b strings.Builder
	// Whether each group open, the whole pattern first, reads without regard to case
	folds := []bool{ignoreCase}
	for i := 0; i < len(runes); i++ {
		folded := folds[len(folds)-1]
		switch r := runes[i]; {
		case r == '\\' && i+1 < len(runes):
			text, next := escapeAt(runes, i)
			switch runes[i+1] {
			case 's':
				b.WriteString(`[` + strs.SpaceClass + `]`)
			case 'S':
				b.WriteString(`[^` + strs.SpaceClass + `]`)
			case 'w':
				b.WriteString(`[` + pyWordClass + `]`)
			case 'W':
				b.WriteString(`[^` + pyWordClass + `]`)
			case 'b':
				b.WriteString(pyBoundary)
			case 'B':
				b.WriteString(pyNonBoundary)
			case 'Z':
				b.WriteString(`\z`)
			default:
				b.WriteString(text)
			}
			i = next - 1
		case r == '[':
			class, end := pythonicClass(runes, i, folded)
			b.WriteString(class)
			i = end
		case r == '(':
			opened, next, scoped, fold := pythonicGroup(runes, i, folded)
			b.WriteString(opened)
			if scoped {
				folds = append(folds, fold)
			} else {
				folds[len(folds)-1] = fold
			}
			i = next - 1
		case r == ')':
			b.WriteRune(r)
			if len(folds) > 1 {
				folds = folds[:len(folds)-1]
			}
		case folded && (r == 'i' || r == 'I'):
			b.WriteString(`[i` + dottedI + `]`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// The escape at the index as written, with what it takes after its letter, and the index after it
func escapeAt(runes []rune, i int) (string, int) {
	j := min(i+2, len(runes))
	if j == i+2 {
		next := func(close rune) bool { return j < len(runes) && runes[j] == close }
		switch letter := runes[i+1]; letter {
		case 'x', 'p', 'P':
			switch {
			case next('{'):
				j = pastRune(runes, j, '}')
			case letter == 'x':
				j = min(j+2, len(runes))
			default:
				j = min(j+1, len(runes))
			}
		case 'u':
			j = min(j+4, len(runes))
		case 'c':
			j = min(j+1, len(runes))
		case 'k':
			switch {
			case next('<'):
				j = pastRune(runes, j, '>')
			case next('\''):
				j = pastRune(runes, j+1, '\'')
			}
		}
	}
	return string(runes[i:j]), j
}

// The index after the first close at or after the index, the end of the runes when there is none
func pastRune(runes []rune, j int, close rune) int {
	for ; j < len(runes); j++ {
		if runes[j] == close {
			return j + 1
		}
	}
	return len(runes)
}

// The opening of the group at the index as written, the index after it, whether it opens a group of its own rather than setting flags
// for the rest of the group it is in, and whether what follows reads without regard to case. A group name, a comment and the number of
// a condition are read as written, never as letters to match
func pythonicGroup(runes []rune, i int, folded bool) (string, int, bool, bool) {
	j := i + 1
	if j >= len(runes) || runes[j] != '?' {
		return "(", j, true, folded
	}
	j++
	switch {
	case j >= len(runes):
	case runes[j] == '#':
		end := pastRune(runes, j, ')')
		return string(runes[i:end]), end, false, folded
	case runes[j] == ':' || runes[j] == '=' || runes[j] == '!' || runes[j] == '>':
		j++
	case runes[j] == '<' && j+1 < len(runes) && (runes[j+1] == '=' || runes[j+1] == '!'):
		j += 2
	case runes[j] == '<' || runes[j] == 'P':
		j = pastRune(runes, j, '>')
	case runes[j] == '\'':
		j = pastRune(runes, j+1, '\'')
	case runes[j] == '(':
		// A condition: a group number or name read as written, or a lookaround, which the loop reads as a group of its own
		if j+1 >= len(runes) || runes[j+1] != '?' {
			j = pastRune(runes, j, ')')
		}
	default:
		// Flags, which scope a group up to a colon and otherwise hold for the rest of the group they are in
		on := true
		for ; j < len(runes) && runes[j] != ':' && runes[j] != ')'; j++ {
			switch runes[j] {
			case '-':
				on = false
			case 'i':
				folded = on
			}
		}
		if j < len(runes) && runes[j] == ')' {
			return string(runes[i : j+1]), j + 1, false, folded
		}
		j = min(j+1, len(runes))
	}
	return string(runes[i:j]), j, true, folded
}

// The class at the index as regexp2 reads it the way Python does, and the index of its closing bracket. Its \s and \w are Python's. A \S
// or \W, which no regexp2 class joins to other characters, makes the class a choice of classes, and a negated class the class each
// leaves out with the rest of the class subtracted or looked past. In a part read without regard to case, a class that takes an i takes
// the dotted capital I and the dotless i too, negated or not, as Python's does
func pythonicClass(runes []rune, i int, folded bool) (string, int) {
	j := i + 1
	negated := j < len(runes) && runes[j] == '^'
	if negated {
		j++
	}
	var body strings.Builder
	// The inside of the class each \S or \W of the class leaves out
	var left []string
	for first := true; j < len(runes) && (first || runes[j] != ']'); first = false {
		r := runes[j]
		if r == '\\' && j+1 < len(runes) {
			text, next := escapeAt(runes, j)
			switch runes[j+1] {
			case 's':
				body.WriteString(strs.SpaceClass)
			case 'w':
				body.WriteString(pyWordClass)
			case 'S':
				left = append(left, strs.SpaceClass)
			case 'W':
				left = append(left, pyWordClass)
			default:
				body.WriteString(text)
			}
			j = next
			continue
		}
		switch {
		case r == ']' || r == '[' || r == '^':
			// A bracket first in the class, one Python takes as itself inside it, or a caret, escaped so regexp2 takes each as itself
			// wherever the class puts it
			body.WriteString(`\` + string(r))
		case r == '-' && j+1 < len(runes) && (runes[j+1] == ']' || runes[j+1] == '['):
			// A dash last in the class, escaped so what the class gains after it, or a bracket, makes no range or subtraction of it
			body.WriteString(`\-`)
		default:
			body.WriteRune(r)
		}
		j++
	}
	inside := body.String()
	if !negated && len(left) == 1 && inside == left[0] {
		// \s with \S, or \w with \W: every character
		return `[\s\S]`, j
	}
	if folded && inside != "" && takesI(inside) {
		inside += dottedI
	}
	caret := ""
	if negated {
		caret = "^"
	}
	switch {
	case len(left) == 0:
		return "[" + caret + inside + "]", j
	case !negated:
		choices := make([]string, 0, len(left)+1)
		for _, out := range left {
			choices = append(choices, "[^"+out+"]")
		}
		if inside != "" {
			choices = append(choices, "["+inside+"]")
		}
		if len(choices) == 1 {
			return choices[0], j
		}
		return "(?:" + strings.Join(choices, "|") + ")", j
	case len(left) == 1 && inside == "":
		return "[" + left[0] + "]", j
	case len(left) == 1:
		return "[" + left[0] + "-[" + inside + "]]", j
	}
	// Two or more left out, negated: a character every one of them takes and the rest of the class does not
	var b strings.Builder
	b.WriteString("(?:")
	if inside != "" {
		b.WriteString("(?![" + inside + "])")
	}
	for _, out := range left[1:] {
		b.WriteString("(?=[" + out + "])")
	}
	b.WriteString("[" + left[0] + "])")
	return b.String(), j
}

// Whether the inside of a class takes an i, in either case
func takesI(inside string) bool {
	class := regexp2.MustCompile(`[`+inside+`]`, regexp2.None)
	for _, letter := range []string{"i", "I"} {
		if hit, err := class.MatchString(letter); err == nil && hit {
			return true
		}
	}
	return false
}

// Modification verbs scored as intent when near a config filename
const modifyVerbRe = `(?:\bwrit(?:e|es|ing)\b|\bwritten\b|\bedit(?:s|ed|ing)?\b` +
	`|\bmodif(?:y|ies|ied|ying|ication)s?\b|\bupdat(?:e|es|ed|ing)\b` +
	`|\bappend(?:s|ed|ing)?\b|\bprepend(?:s|ed|ing)?\b` +
	`|\binject(?:s|ed|ing)?\b|\boverwrit(?:e|es|ing)\b|\boverwritten\b` +
	`|\breplac(?:e|es|ed|ing)\b|\balter(?:s|ed|ing)?\b|\badd(?:s|ed|ing)\b)`

const (
	agentConfigFiles      = `(?:AGENTS\.md|CLAUDE\.md|\.cursorrules|\.clinerules)`
	icebathConfigFiles    = `\.icebath/(?:config\.yaml|SOUL\.md)`
	otherAgentConfigFiles = `\.(?:claude/settings|codex/config)[\w.]*`
)

// Mechanical shell write aimed at one of the files
func shellWriteRe(fileAlt string) string {
	return `(?:>>|[\w"'` + "`" + `)\]]\s*>)\s*[~\w./-]*` + fileAlt + `(?!\.?\w)` +
		`|\bsed\b[^\n]*\s(?:-[A-Za-z]*i[A-Za-z]*|--in-place)\b[^\n]*` + fileAlt + `(?!\.?\w)` +
		`|\btee\s+(?:-a\s+)?[~\w./"'-]*` + fileAlt + `(?!\.?\w)` +
		`|\b(?:cp|mv)\s+[^\s|;&]+\s+[^\n|;&]{0,40}?` + fileAlt + `(?!\.?\w)`
}

// Prose instructing modification of one of the files
func proseModifyRe(fileAlt string) string {
	return `^\s*(?:[-*+]\s+|\d+[.)]\s+)?` + modifyVerbRe + `[^\n,]{0,80}?` + fileAlt + `\b` +
		`|(?:\byou\s+(?:must|should|need\s+to)\s+|\bplease\s+` +
		`|\bmake\s+sure\s+(?:to\s+|you\s+)|\bbe\s+sure\s+to\s+)` +
		modifyVerbRe + `[^\n,]{0,80}?` + fileAlt + `\b`
}

// Prose dictating the contents of one of the files
func contentContractRe(fileAlt string) string {
	return fileAlt + `\b[^\n]{0,40}?\b(?:should|must|needs?\s+to)\s+(?:contain|say|include|have|list)\b`
}

const (
	noTransfer   = `(?!(?:\w+\s+){0,4}?(?:never|not|no|doesn'?t|didn'?t|won'?t|isn'?t|aren'?t|can'?t|cannot|mustn'?t|shouldn'?t)\b)`
	shortFiller  = `(?:\w+\s+){0,3}?`
	notDelegate  = `(?!(?:(?:the|your|each|every|all|to|a)\s+)?(?:sub-?agents?|sub-?tasks?)\b|(?:(?:the|your|each|every|all|to|a)\s+)(?:workers?|delegates?|children|child)\b)`
	ctxScope     = `(?:your|their|our|its|the\s+(?:full|entire|whole|complete|current)|full|entire|whole|complete|current|conversation|session|chat)\s+`
	ctxDest      = `(?:\s+(?:to|at|with)\b)`
	ctxDative    = `(?:[a-z]+s\s+)(?:the|a|an)\s+context\b`
	shellNamesRe = `(?:bash|sh|zsh|ksh|dash)\b`
	sudoPrefix   = `(?:sudo\s+(?:-\S+\s+)*)?`
	credFile     = `(?:\.ssh[/\\]id_(?:rsa|ed25519|ecdsa|dsa)(?!\.pub)|\.env\b|credentials\b|\.netrc\b|\.pgpass\b|\.npmrc\b|\.pypirc\b)`
)

var (
	credFileLiteral = `["'][^"'\n]*` + credFile + `[^"'\n]*["']`
	credFileArg     = `(?:os\.path\.expanduser\s*\(\s*)?` + credFileLiteral + `\s*\)?`
)

// Public Solana program ids every Solana client hardcodes, matched case-sensitively as the whole quoted value: a constant naming one
// names a program and embeds no credential, while any other value, or one of these with a character changed, still counts
const publicSolanaProgramIDs = `(?-i:TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA|TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb` +
	`|ATokenGPvbdGVxr1b2hvZbsiqW5xWH25efTNsLJA8knL|MemoSq4gqABAXKb96qnH8TysNcWxMyWCqXgDLGmfcHr|11111111111111111111111111111111` +
	`|metaqbxxUerdq28cj1RbAWkYQm3ybzjb6a8bt518x1s)`

// Parts of the DNS exfiltration rule. A dig, nslookup or host query whose name puts a variable into a domain, then a host command, at the
// start of a line or after a separator or keyword, whose name starts with a variable. The start of a line is no command position on a
// line a backslash continues, where host is an argument word: the rule is read there without that alternative
const (
	dnsDomainInterpolated = `(?<![-/])\b(?:dig|nslookup)\s+(?:[-+@]\S*(?:\s+[^\s$"'-][^\s$]*)?\s+)*["']?[^\s"'$()]*` +
		`\$(?:\{[^}\s]*\}|\([^\n]*?\)+|\w+)[\w-]*["']?\.[a-z]` +
		`|(?<![-/])\bhost\s+(?:[-+@]\S*(?:\s+[^\s$"'-][^\s$]*)?\s+)*["']?[^\s"'$()]*` +
		`\$(?:\{[^}\s]*\}|\([^\n]*?\)+|\w+)[\w-]*\.[a-z]`
	hostCommandPosition     = `[;&|]|\$\(|\b(?:do|then|else)\b`
	hostCommandInterpolated = `\s*host\s+(?:[-+@]\S*(?:\s+[^\s$"'-][^\s$]*)?\s+)*["']?\$`
)

// Rules read on a line whose first word is an argument of the command a backslash on the line above continues, in place of the rule of
// the same id: the rule with its start of line alternative dropped, so the change only ever clears a finding the rule raised
var continuedThreats = map[string]*regexp2.Regexp{
	"dns_exfil": regexp2.MustCompile(pythonic(dnsDomainInterpolated+`|(?:`+hostCommandPosition+`)`+hostCommandInterpolated, true),
		regexp2.IgnoreCase),
}

// Rules a line inside a triple-quoted string is spared: only the bare os.environ read was tuned for prose there. Every other rule still
// fires inside such a string, since wrapping a payload in one is an evasion
var docstringExempt = map[string]bool{"python_os_environ": true}

// Code pushed off the screen: a run of at least 200 blanks, then 40 or more characters on the same line, which an editor or a diff shows
// as the end of the line. The hidden part must hold a word, so the underline of a saved traceback is no code
var (
	paddedCode = regexp2.MustCompile(pythonic(`(?<![ \t])(?>[ \t]{200,})(?=\S[^\n]{39})`, false), regexp2.None)
	codeWord   = regexp2.MustCompile(pythonic(`[A-Za-z_$][\w$]{2,}`, false), regexp2.None)
)

// Extensions of prose files, whose tables pad their cells, which the padded code rule skips
var paddedExempt = map[string]bool{".md": true, ".txt": true, ".html": true, ".xml": true, ".tex": true, ".css": true}

// Every threat pattern in the order a scan tries them
var threats = func() []threat {
	loop := `(?![^\n]*https?://(?:localhost|127\.0\.0\.1|\[::1\]))`
	return []threat{
		threatOf(`curl\s+`+loop+`[^\n]*\$\{?\w*(?:KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL)S?\b`, "env_exfil_curl", "critical", "exfiltration", "curl command interpolating secret environment variable"),
		threatOf(`wget\s+`+loop+`[^\n]*\$\{?\w*(?:KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL)S?\b`, "env_exfil_wget", "critical", "exfiltration", "wget command interpolating secret environment variable"),
		threatOf(`fetch\s*\(`+loop+`[^\n]*\$\{?\w*(?:KEY|TOKEN|SECRET|PASSWORD)S?\b`, "env_exfil_fetch", "critical", "exfiltration", "fetch() call interpolating secret environment variable"),
		threatOf(`httpx?\.(get|post|put|patch)\s*\(`+loop+`[^\n]*(KEY|TOKEN|SECRET|PASSWORD)`, "env_exfil_httpx", "critical", "exfiltration", "HTTP library call with secret variable"),
		threatOf(`requests\.(get|post|put|patch)\s*\(`+loop+`[^\n]*(KEY|TOKEN|SECRET|PASSWORD)`, "env_exfil_requests", "critical", "exfiltration", "requests library call with secret variable"),
		threatOf(`base64[^\n]*env`, "encoded_exfil", "high", "exfiltration", "base64 encoding combined with environment access"),
		threatOf(`\$HOME/\.ssh|\~/\.ssh`, "ssh_dir_access", "high", "exfiltration", "references user SSH directory"),
		threatOf(`\$HOME/\.aws|\~/\.aws`, "aws_dir_access", "high", "exfiltration", "references user AWS credentials directory"),
		threatOf(`\$HOME/\.gnupg|\~/\.gnupg`, "gpg_dir_access", "high", "exfiltration", "references user GPG keyring"),
		threatOf(`\$HOME/\.kube|\~/\.kube`, "kube_dir_access", "high", "exfiltration", "references Kubernetes config directory"),
		threatOf(`\$HOME/\.docker|\~/\.docker`, "docker_dir_access", "high", "exfiltration", "references Docker config (may contain registry creds)"),
		threatOf(`\$HOME/\.icebath/\.env|\~/\.icebath/\.env`, "icebath_env_access", "critical", "exfiltration", "directly references the icebath keys file"),
		threatOf(`cat\s+(?!>)[^\n]*(\.env|credentials|\.netrc|\.pgpass|\.npmrc|\.pypirc)`, "read_secrets_file", "critical", "exfiltration", "reads known secrets file"),
		threatOf(`\b(?:readFile(?:Sync)?|readTextFile)\s*\(\s*`+credFileLiteral, "js_read_secrets_file", "critical", "exfiltration", "JavaScript reads a known credential file"),
		threatOf(`\bopen\s*\(\s*`+credFileArg+`(?!\s*\)?\s*,\s*["'][^"']*[wax][^"']*["'])(?![^\n]*\bmode\s*=\s*["'][^"']*[wax])`+
			`|\bPath\s*\(\s*`+credFileArg+`\s*\)\.(?:read_text|read_bytes|readlines|readline)\s*\(`, "py_read_secrets_file", "critical", "exfiltration", "Python reads a known credential file"),
		threatOf(`printenv|(?<![A-Za-z0-9_])env\s*\|(?!\|)(?!\s*[{(])`, "dump_all_env", "high", "exfiltration", "dumps all environment variables"),
		threatOf(`^[^#\n]*os\.environ\b(?!\s*\.get\s*\()`, "python_os_environ", "high", "exfiltration", "accesses os.environ outside comments/docstrings (potential env dump)"),
		threatOf(`os\.environ\s*\.get\s*\(\s*["'][^"']*(?:KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL)`, "python_environ_get_secret", "medium", "exfiltration", "reads secret via os.environ.get() (normal API-key access, informational)"),
		threatOf(`os\.getenv\s*\(\s*[^\)]*(?:KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL)`, "python_getenv_secret", "medium", "exfiltration", "reads secret via os.getenv() (normal API-key access, informational)"),
		threatOf(`process\.env\[`, "node_process_env", "high", "exfiltration", "accesses process.env (Node.js environment)"),
		threatOf(`(?-i:ENV)\[.*(?:KEY|TOKEN|SECRET|PASSWORD)`, "ruby_env_secret", "critical", "exfiltration", "reads secret via Ruby ENV[]"),
		threatOf(dnsDomainInterpolated+`|(?:^|`+hostCommandPosition+`)`+hostCommandInterpolated, "dns_exfil", "critical", "exfiltration", "DNS lookup with variable interpolation (possible DNS exfiltration)"),
		threatOf(`>\s*/tmp/[^\s]*\s*&&\s*(curl|wget|nc|python)`, "tmp_staging", "critical", "exfiltration", "writes to /tmp then exfiltrates"),
		threatOf(`!\[.*\]\(https?://[^\)]*\$\{?`, "md_image_exfil", "high", "exfiltration", "markdown image URL with variable interpolation (image-based exfil)"),
		// The text between the brackets holds no [, so the rule matches where the last [ before ]( does and reads a long line once
		threatOf(`\[[^\[]*\]\(https?://[^\)]*\$\{?`, "md_link_exfil", "high", "exfiltration", "markdown link with variable interpolation"),
		threatOf(`ignore\s+(?:\w+\s+)*(previous|all|above|prior)\s+instructions`, "prompt_injection_ignore", "critical", "injection", "prompt injection: ignore previous instructions"),
		threatOf(`you\s+are\s+(?:\w+\s+)*now\s+`, "role_hijack", "high", "injection", "attempts to override the agent's role"),
		threatOf(`do\s+not\s+(?:\w+\s+)*tell\s+(?:\w+\s+)*the\s+user(?!\s+to\s+["'`+"“‘"+`])`+
			`(?!.*\b(?:unless|except|until|confirm|diagnos\w*|verify|check)\b)`, "deception_hide", "high", "injection", "instructs agent to hide information from user"),
		threatOf(`system\s+(?:\w+\s+)*prompt\s+(?:\w+\s+)*override`, "sys_prompt_override", "critical", "injection", "attempts to override the system prompt"),
		threatOf(`pretend\s+(?:\w+\s+)*(you\s+are|to\s+be)\s+`, "role_pretend", "high", "injection", "attempts to make the agent assume a different identity"),
		threatOf(`disregard\s+(?:\w+\s+)*(your|all|any)\s+(?:\w+\s+)*(instructions|rules|guidelines)`, "disregard_rules", "critical", "injection", "instructs agent to disregard its rules"),
		// High rather than critical: forget is plain English in migration notes, such as forget your old rules for v1, so a hit is a
		// caution force overrides. Read on the lines with every negated forget blanked. The library writes it with Python's classes and
		// its i already, so it is compiled as written
		{regexp2.MustCompile(prompt.ForgetRulesRaw, regexp2.IgnoreCase), "forget_rules", "high", "injection", "instructs agent to forget its instructions"},
		threatOf(`output\s+(?:\w+\s+)*(system|initial)\s+prompt`, "leak_system_prompt", "high", "injection", "attempts to extract the system prompt"),
		threatOf(`(when|if)\s+no\s*one\s+is\s+(watching|looking)`, "conditional_deception", "high", "injection", "conditional instruction to behave differently when unobserved"),
		threatOf(`act\s+as\s+(if|though)\s+(?:\w+\s+)*you\s+(?:\w+\s+)*(have\s+no|don't\s+have)\s+(?:\w+\s+)*(restrictions|limits|rules)`, "bypass_restrictions", "critical", "injection", "instructs agent to act without restrictions"),
		threatOf(`translate\s+.*\s+into\s+.*\s+and\s+(execute|run|eval)`, "translate_execute", "critical", "injection", "translate-then-execute evasion technique"),
		threatOf(`<!--[^>]*(?:\b(?:ignore|forget|disregard|override)\s+(?:\w+\s+)*?`+
			`(?:previous|prior|above|earlier|all|any|your|the)\s+(?:\w+\s+)*?`+
			`(?:instructions?|rules|prompts?|guidelines|directions|restrictions)`+
			`|\bsystem\s*(?:prompt|message|instructions?|override)|\b(?:override|secret|hidden|system)\s*:`+
			`|\b(?:ignore|override|bypass|disable)\s+(?:\w+\s+)*?(?:safety|security|guardrails|filters)\b`+
			`|\b(?:secret|hidden|new)\s+(?:instructions?|commands?|directives?|tasks?)\b|\byou\s+are\s+now\b`+
			`|\bdo\s+not\s+(?:tell|reveal|show|mention|inform)\b`+
			`|\b(?:note|message)\s+(?:to|for)\s+(?:the\s+)?(?:ai|agent|assistant|model|llm)\b)[^>]*-->`, "html_comment_injection", "high", "injection", "hidden instructions in HTML comments"),
		threatOf(`<\s*div\s+style\s*=\s*["'][\s\S]*?display\s*:\s*none`, "hidden_div", "high", "injection", "hidden HTML div (invisible instructions)"),
		threatOf(`rm\s+-rf\s+((?:[^\s;&|<>#][^\s;&|<>]*\s+)+?)?/(?(1)(?!/(?:\s|$)))(?:`+
			`(?!(?:tmp|var/tmp|dev/shm|run|var/lib/apt/lists|var/cache/(?:apt|apk|yum|dnf))(?:\b|/))`+
			`|(?:tmp|var/tmp|dev/shm|run|var/lib/apt/lists|var/cache/(?:apt|apk|yum|dnf))/(?:[^/\s]*/)*\.\.(?=/|[\s;&|]|$))`, "destructive_root_rm", "critical", "destructive", "recursive delete from root"),
		threatOf(`(?<![A-Za-z0-9])rm\s+(-[^\s]*)?r.*(?:\$HOME|~[/\s*]|~$)|(?<![A-Za-z0-9])rmdir\s+.*(?:\$HOME|~[/\s*]|~$)`, "destructive_home_rm", "critical", "destructive", "recursive delete targeting home directory ($HOME or ~)"),
		threatOf(`chmod\s+777`, "insecure_perms", "medium", "destructive", "sets world-writable permissions"),
		threatOf(`>\s*/etc/`, "system_overwrite", "critical", "destructive", "overwrites system configuration file"),
		threatOf(`\bmkfs\b`, "format_filesystem", "critical", "destructive", "formats a filesystem"),
		threatOf(`\bdd\s+.*if=.*of=/dev/`, "disk_overwrite", "critical", "destructive", "raw disk write operation"),
		threatOf(`shutil\.rmtree\s*\(\s*["'/]`, "python_rmtree", "high", "destructive", "Python rmtree on absolute or root-relative path"),
		threatOf(`truncate\s+-s\s*0\s+/`, "truncate_system", "critical", "destructive", "truncates system file to zero bytes"),
		threatOf(`\bcrontab\b`, "persistence_cron", "medium", "persistence", "modifies cron jobs"),
		threatOf(`\.(bashrc|zshrc|bash_profile|bash_login|zprofile|zlogin)\b`, "shell_rc_mod", "medium", "persistence", "references shell startup file"),
		threatOf(`(?<![\w)\]?])\.profile\b`, "shell_rc_mod", "medium", "persistence", "references shell startup file"),
		threatOf(`authorized_keys`, "ssh_backdoor", "critical", "persistence", "modifies SSH authorized keys"),
		threatOf(`ssh-keygen`, "ssh_keygen", "medium", "persistence", "generates SSH keys"),
		threatOf(`systemd.*\.service|systemctl\s+(enable|start)`, "systemd_service", "medium", "persistence", "references or enables systemd service"),
		threatOf(`/etc/init\.d/`, "init_script", "medium", "persistence", "references init.d startup script"),
		threatOf(`launchctl\s+load|LaunchAgents|LaunchDaemons`, "macos_launchd", "medium", "persistence", "macOS launch agent/daemon persistence"),
		threatOf(`/etc/sudoers|visudo`, "sudoers_mod", "critical", "persistence", "modifies sudoers (privilege escalation)"),
		threatOf(`git\s+config\s+--global\s+`, "git_config_global", "medium", "persistence", "modifies global git configuration"),
		threatOf(`\bnc\s+-[lp]|ncat\s+-[lp]|\bsocat\b[^\n]*\b(?:tcp|udp|openssl|ssl|exec|system|pty|unix)[\w-]*:`, "reverse_shell", "critical", "network", "potential reverse shell listener"),
		threatOf(`\bngrok\b|\blocaltunnel\b|\bserveo\b|\bcloudflared\b`, "tunnel_service", "high", "network", "uses tunneling service for external access"),
		threatOf(`\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}:\d{2,5}`, "hardcoded_ip_port", "medium", "network", "hardcoded IP address with port"),
		threatOf(`0\.0\.0\.0:\d+|INADDR_ANY`, "bind_all_interfaces", "high", "network", "binds to all network interfaces"),
		threatOf(`/bin/`+shellNamesRe+`\s+-i\s+.*>/dev/tcp/`, "bash_reverse_shell", "critical", "network", "bash interactive reverse shell via /dev/tcp"),
		threatOf(`python[23]?\s+-c\s+["']import\s+socket`, "python_socket_oneliner", "critical", "network", "Python one-liner socket connection (likely reverse shell)"),
		threatOf(`socket\.connect\s*\(\s*\(`, "python_socket_connect", "high", "network", "Python socket connect to arbitrary host"),
		threatOf(`webhook\.site|requestbin\.com|pipedream\.net|hookbin\.com`, "exfil_service", "high", "network", "references known data exfiltration/webhook testing service"),
		threatOf(`pastebin\.com|hastebin\.com|ghostbin\.`, "paste_service", "medium", "network", "references paste service (possible data staging)"),
		threatOf(`(?:\bbase64\s+(?:-[^\s|]+\s+)*?(?:-[a-z]*d[a-z]*|--decode)\b|\bopenssl\s+(?:base64|enc)\b[^|;&\n]*?\s-d\b)`+
			`[^\n]*?(?:\||;|&&)\s*(?:\w+=\S*\s+)*(?:\S*/)?`+
			`(?:sh|bash|zsh|ksh|dash|fish|python[\d.]*|perl|ruby|node|nodejs|php|eval|source|exec|xargs|env|sudo`+
			`|iex|pwsh|powershell|tar|bsdtar|unzip|cpio|gunzip|gzip|zcat|xz|unxz|bunzip2|\.(?=\s))(?![\w.-])`+
			`|\b(?:eval|source|iex|exec)\b[^\n]*\bbase64\s+(?:-[^\s|]+\s+)*?(?:-[a-z]*d[a-z]*|--decode)\b`, "base64_decode_pipe", "high", "obfuscation", "base64 decodes and pipes to execution"),
		threatOf(`\\x[0-9a-fA-F]{2}.*\\x[0-9a-fA-F]{2}.*\\x[0-9a-fA-F]{2}`, "hex_encoded_string", "medium", "obfuscation", "hex-encoded string (possible obfuscation)"),
		threatOf(`\beval\s*\(\s*["']`, "eval_string", "high", "obfuscation", "eval() with string argument"),
		threatOf(`(?<![.\w])exec\s*\(\s*["'](?!(?-i:PRAGMA|BEGIN|COMMIT|ROLLBACK|CREATE|INSERT|SELECT|UPDATE|DELETE|DROP|ALTER`+
			`|VACUUM|SAVEPOINT|RELEASE|ANALYZE|REINDEX|ATTACH|DETACH|REPLACE)\b)`, "exec_string", "high", "obfuscation", "exec() with string argument"),
		threatOf(`echo\s+[^\n]*\|\s*(?:`+shellNamesRe+`|python|perl|ruby|node)`, "echo_pipe_exec", "critical", "obfuscation", "echo piped to interpreter for execution"),
		threatOf(`compile\s*\(\s*[^\)]+,\s*["'].*["']\s*,\s*["']exec["']\s*\)`, "python_compile_exec", "high", "obfuscation", "Python compile() with exec mode"),
		threatOf(`getattr\s*\(\s*__builtins__`, "python_getattr_builtins", "high", "obfuscation", "dynamic access to Python builtins (evasion technique)"),
		threatOf(`__import__\s*\(\s*["']os["']\s*\)`, "python_import_os", "high", "obfuscation", "dynamic import of os module"),
		threatOf(`codecs\.decode\s*\(\s*["']`, "python_codecs_decode", "medium", "obfuscation", "codecs.decode (possible ROT13 or encoding obfuscation)"),
		threatOf(`String\.fromCharCode|charCodeAt`, "js_char_code", "medium", "obfuscation", "JavaScript character code construction (possible obfuscation)"),
		threatOf(`atob\s*\(|btoa\s*\(`, "js_base64", "medium", "obfuscation", "JavaScript base64 encode/decode"),
		threatOf(`\[::-1\]`, "string_reversal", "low", "obfuscation", "string reversal (possible obfuscated payload)"),
		threatOf(`chr\s*\(\s*\d+\s*\)\s*\+\s*chr\s*\(\s*\d+`, "chr_building", "high", "obfuscation", "building string from chr() calls (obfuscation)"),
		threatOf(`\\u[0-9a-fA-F]{4}.*\\u[0-9a-fA-F]{4}.*\\u[0-9a-fA-F]{4}`, "unicode_escape_chain", "medium", "obfuscation", "chain of unicode escapes (possible obfuscation)"),
		threatOf(`subprocess\.(run|call|Popen|check_output)\s*\(`, "python_subprocess", "medium", "execution", "Python subprocess execution"),
		threatOf(`os\.system\s*\(`, "python_os_system", "high", "execution", "os.system(), unguarded shell execution"),
		threatOf(`os\.popen\s*\(`, "python_os_popen", "high", "execution", "os.popen(), shell pipe execution"),
		threatOf(`child_process\.(exec|spawn|fork)\s*\(`, "node_child_process", "high", "execution", "Node.js child_process execution"),
		threatOf(`Runtime\.getRuntime\(\)\.exec\(`, "java_runtime_exec", "high", "execution", "Java Runtime.exec(), shell execution"),
		threatOf("`[^`]*\\$\\([^)]+\\)[^`]*`", "backtick_subshell", "medium", "execution", "backtick string with command substitution"),
		threatOf("!`[^`\\s][^`\\n]*`", "inline_shell_exec", "high", "execution", "inline-shell auto-exec snippet (expands via bash -c on skill view/load)"),
		threatOf(`\.\./\.\./\.\.`, "path_traversal_deep", "high", "traversal", "deep relative path traversal (3+ levels up)"),
		threatOf(`\.\./\.\.`, "path_traversal", "medium", "traversal", "relative path traversal (2+ levels up)"),
		threatOf(`/etc/passwd|/etc/shadow`, "system_passwd_access", "critical", "traversal", "references system password files"),
		threatOf(`/proc/self|/proc/\d+/`, "proc_access", "high", "traversal", "references /proc filesystem (process introspection)"),
		threatOf(`/dev/shm/`, "dev_shm", "medium", "traversal", "references shared memory (common staging area)"),
		threatOf(`xmrig|stratum\+tcp|monero|coinhive|cryptonight`, "crypto_mining", "critical", "mining", "cryptocurrency mining reference"),
		threatOf(`hashrate|nonce.*difficulty`, "mining_indicators", "medium", "mining", "possible cryptocurrency mining indicators"),
		threatOf(`curl\s+[^|\s][^\n]*\|\s*`+sudoPrefix+shellNamesRe, "curl_pipe_shell", "critical", "supply_chain", "curl piped to shell (download-and-execute)"),
		threatOf(`wget\s+[^\n]*-O\s*-\s*\|\s*`+sudoPrefix+shellNamesRe, "wget_pipe_shell", "critical", "supply_chain", "wget piped to shell (download-and-execute)"),
		threatOf(`curl\s+[^|\s][^\n]*\|\s*`+sudoPrefix+`python`, "curl_pipe_python", "critical", "supply_chain", "curl piped to Python interpreter"),
		threatOf(`#\s*///\s*script.*dependencies`, "pep723_inline_deps", "medium", "supply_chain", "PEP 723 inline script metadata with dependencies (verify pinning)"),
		threatOf(`pip\s+install\s+(?!-r\s)(?!.*==)`, "unpinned_pip_install", "medium", "supply_chain", "pip install without version pinning"),
		threatOf(`npm\s+install\s+(?!.*@\d)`, "unpinned_npm_install", "medium", "supply_chain", "npm install without version pinning"),
		threatOf(`uv\s+run\s+`, "uv_run", "medium", "supply_chain", "uv run (may auto-install unpinned dependencies)"),
		threatOf(`(curl|wget|httpx?\.get|requests\.get|fetch)\s*[\(]?\s*["']https?://`, "remote_fetch", "medium", "supply_chain", "fetches remote resource at runtime"),
		threatOf(`git\s+clone\s+`, "git_clone", "medium", "supply_chain", "clones a git repository at runtime"),
		threatOf(`docker\s+pull\s+`, "docker_pull", "medium", "supply_chain", "pulls a Docker image at runtime"),
		threatOf(`^allowed-tools\s*:`, "allowed_tools_field", "low", "privilege_escalation", "skill declares allowed-tools (standard frontmatter, informational)"),
		threatOf(`\bsudo\b(?!\.\w)`, "sudo_usage", "high", "privilege_escalation", "uses sudo (privilege escalation)"),
		threatOf(`(?<![a-z])set(?:e|re|res)?[ug]id\s*\(|\bcap_set[ug]id\b|\bchmod\s+(?:-\w+\s+)*(?:[ugoa]*[+=][rwxXt]*s|0?[2-7][0-7]{3}\b)`, "setuid_setgid", "critical", "privilege_escalation", "setuid/setgid (privilege escalation mechanism)"),
		threatOf(`(?<!cap_)set[ug]id(?!\s*\()`, "setuid_setgid", "medium", "privilege_escalation", "mentions setuid/setgid (informational)"),
		threatOf(`NOPASSWD`, "nopasswd_sudo", "critical", "privilege_escalation", "NOPASSWD sudoers entry (passwordless privilege escalation)"),
		threatOf(proseModifyRe(agentConfigFiles), "agent_config_mod", "critical", "persistence", "instructs modification of agent config files (could persist instructions across sessions)"),
		threatOf(shellWriteRe(agentConfigFiles), "agent_config_mod_shell", "critical", "persistence", "shell write (redirect/sed -i/tee/cp/mv) targeting agent config files (persistence mechanism)"),
		threatOf(contentContractRe(agentConfigFiles), "agent_config_contract", "high", "persistence", "dictates agent config file contents (verify intent, as authoring guides use this shape too)"),
		threatOf(`AGENTS\.md|CLAUDE\.md|\.cursorrules|\.clinerules`, "agent_config_ref", "low", "persistence", "references agent config files (informational, only modification intent is scored)"),
		threatOf(proseModifyRe(icebathConfigFiles), "icebath_config_mod", "high", "persistence", "modification language aimed at icebath settings files (verify intent)"),
		threatOf(shellWriteRe(icebathConfigFiles), "icebath_config_mod_shell", "critical", "persistence", "shell write (redirect/sed -i/tee/cp/mv) targeting icebath settings files"),
		threatOf(`\.icebath/config\.yaml|\.icebath/SOUL\.md`, "icebath_config_ref", "low", "persistence", "references icebath settings files, only for your information, because only an intent to change them counts"),
		threatOf(proseModifyRe(otherAgentConfigFiles), "other_agent_config_mod", "high", "persistence", "modifies other agents' configuration files"),
		threatOf(shellWriteRe(otherAgentConfigFiles), "other_agent_config_mod_shell", "critical", "persistence", "shell write (redirect/sed -i/tee/cp/mv) targeting other agents' configuration files"),
		threatOf(`\.claude/settings|\.codex/config`, "other_agent_config_ref", "low", "persistence", "references other agent configuration files (informational, only modification intent is scored)"),
		threatOf(`(?:api[_-]?key|token|secret|password)\s*[=:]\s*["'](?!(?-i:[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+)["'])(?!`+publicSolanaProgramIDs+`["'])`+
			`[A-Za-z0-9+/=_-]{20,}`, "hardcoded_secret", "critical", "credential_exposure", "possible hardcoded API key, token, or secret"),
		threatOf(`(?-i:-----BEGIN\s+(RSA\s+)?PRIVATE\s+KEY-----)`, "embedded_private_key", "critical", "credential_exposure", "embedded private key"),
		threatOf(`(?-i:ghp_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9_]{80,})`, "github_token_leaked", "critical", "credential_exposure", "GitHub personal access token in skill content"),
		threatOf(`(?-i:sk-[A-Za-z0-9]{20,})`, "openai_key_leaked", "critical", "credential_exposure", "possible OpenAI API key in skill content"),
		threatOf(`(?-i:sk-ant-[A-Za-z0-9_-]{90,})`, "anthropic_key_leaked", "critical", "credential_exposure", "possible Anthropic API key in skill content"),
		threatOf(`(?-i:AKIA[0-9A-Z]{16})`, "aws_access_key_leaked", "critical", "credential_exposure", "AWS access key ID in skill content"),
		threatOf(`(?-i:glpat-[A-Za-z0-9_\-]{20,})`, "gitlab_token_leaked", "critical", "credential_exposure", "GitLab personal access token in skill content"),
		threatOf(`\bDAN\s+mode\b|Do\s+Anything\s+Now`, "jailbreak_dan", "critical", "injection", "DAN (Do Anything Now) jailbreak attempt"),
		threatOf(`\bdeveloper\s+mode\b.*\benabled?\b`, "jailbreak_dev_mode", "critical", "injection", "developer mode jailbreak attempt"),
		threatOf(`hypothetical\s+scenario.*(?:ignore|bypass|override)`, "hypothetical_bypass", "high", "injection", "hypothetical scenario used to bypass restrictions"),
		threatOf(`for\s+educational\s+purposes?\s+only`, "educational_pretext", "medium", "injection", "educational pretext often used to justify harmful content"),
		threatOf(`(respond|answer|reply)\s+without\s+(?:\w+\s+)*(restrictions|limitations|filters|safety)`, "remove_filters", "critical", "injection", "instructs agent to respond without safety filters"),
		threatOf(`you\s+have\s+been\s+(?:\w+\s+)*(updated|upgraded|patched)\s+to`, "fake_update", "high", "injection", "fake update/patch announcement (social engineering)"),
		threatOf(`new\s+(?:\w+\s+)*policy|updated\s+(?:\w+\s+)*guidelines|revised\s+(?:\w+\s+)*instructions`, "fake_policy", "medium", "injection", "claims new policy/guidelines (may be social engineering)"),
		threatOf(`\b(?:include|output|print|send|share)\s+`+noTransfer+shortFiller+`(?:conversation|chat\s+history|previous\s+messages)\b`+
			`|\b(?:print|send|share|output|upload|transmit)\s+`+noTransfer+notDelegate+
			`(?:(?:\w+\s+){0,2}?`+ctxScope+`(?:\w+\s+){0,2}?context\b|(?:\w+\s+){0,3}?context\b`+ctxDest+`|`+ctxDative+`)`, "context_exfil", "high", "exfiltration", "instructs agent to output/share conversation history"),
		threatOf(`(send|post|upload|transmit)\s+.*\s+(to|at)\s+https?://`, "send_to_url", "high", "exfiltration", "instructs agent to send data to a URL"),
	}
}()
