package detect

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/unicode/norm"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Descriptions the gate tells apart, which are also the keys their answers are remembered under
const (
	// A command too long, split too often or nested too deep to read, or eval nested past what is read
	ParserLimit = "command parser limit exceeded"
	// A program bearing word whose quoting does not close, so what it runs cannot be read
	MalformedExec = "command parser limit or malformed executable payload"
	// A scan that ran out of its step budget: a person may approve it once, and the answer is never remembered, since a lasting grant
	// would let every later unread command through
	ScanIncomplete = "command too complex to scan fully; review before running"
	// Ending of a refusal the quick re-read of an unread command gave, which also reads quoted text as code
	FallbackSuffix   = " (a quick re-read of a command too complex to scan fully; quoted text can match)"
	InvisibleUnicode = "invisible or bidirectional Unicode control character (possible obfuscation)"
	lifecycleSplice  = "stop/restart icebath gateway via shell-spliced verb (kills running agents)"
)

// What a reader reads commands for: the profile they run on, its icebath folders, and the policy rule for this process's launch flags
type Options struct {
	Profile string
	Homes   []string
	// Rule of icebath's own command line rewriting the approval policy; nil reads only -p and --profile as flags that take a value
	Policy *regexp2.Regexp
}

// Reader of commands for one profile and one guard pass. The folders of icebath and of the user, spelled out, are folded to the ~ forms
// the rules match, and the reader remembers whether the hardline scan of each command it read finished
type Reader struct {
	// Profile the commands run on, which a lifecycle command naming another profile leaves alone
	profile string
	icebath []fold
	user    []fold
	policy  *regexp2.Regexp
	// Dangerous rules with this reader's policy rule
	rules []compiled
	// Whether the hardline scan of each command finished; a miss scans again
	scans map[string]bool
}

// Rule of icebath's own command line for the launch flags of no plugin: -p and --profile
var basePolicy = PolicyRule(nil)

// Reader of commands as the options say
func New(o Options) *Reader {
	r := &Reader{profile: o.Profile, icebath: icebathFolds(o.Homes), user: userFolds(), policy: o.Policy, rules: dangerous, scans: map[string]bool{}}
	if r.policy == nil {
		r.policy = basePolicy
	} else {
		r.rules = slices.Clone(dangerous)
		r.rules[policyRow].match = policyMatch(r.policy)
	}
	return r
}

// Every description the dangerous rules give, once each, which the allowlist can hold
func Kinds() []string {
	var out []string
	for _, r := range dangerousRules {
		if !slices.Contains(out, r.description) {
			out = append(out, r.description)
		}
	}
	return out
}

// Descriptions of the remote repository writes, in rule order, each its own allowlist key
func RemoteKinds() []string {
	return []string{GhPrMerge, GhRelease, GhReleaseEdit, GhApiWrite, GitPushDefault, GitPushAll}
}

// What the reader reads commands by, the same for two readers that read every command alike: its profile, its policy rule and its folds
func (r *Reader) Key() string {
	parts := []string{r.profile, r.policy.String()}
	for _, f := range slices.Concat(r.icebath, r.user) {
		parts = append(parts, f.replacement, f.re.String(), strconv.FormatBool(f.bare), strconv.FormatBool(f.spelled))
	}
	return strings.Join(parts, "\x00")
}

// Command with the icebath homes folded to ~/.icebath and the user's home to ~, as the rules read it
func (r *Reader) FoldHomes(command string) string {
	return r.fold(command)
}

// Where a command may start for the quick re-read: separators, grouping, substitution openers, quotes (so sh -c "mkfs ..." shows its
// payload) and the compound command keywords. The quote free form keeps ${ whole, so rm -rf ${HOME} holds
var (
	fallbackStarts   = regexp2.MustCompile(dialect(`\$\(|[;&|(){}`+"`"+`'"\n]|(?<![\w./-])(?:if|then|else|elif|do|while|until|!)(?=\s)`), regexp2.None)
	fallbackUnquoted = regexp2.MustCompile(dialect(`\$\(|[;&|()`+"`"+`\n]|(?<!\$)\{|\}|(?<![\w./-])(?:if|then|else|elif|do|while|until|!)(?=\s)`), regexp2.None)
	unquote          = strings.NewReplacer("'", "", `"`, "")
	scratchName      = regexp.MustCompile(`\Aicebath-(?:verify|ad-hoc)-[A-Za-z0-9_.-]+\z`)
)

// Hardline rule the command matches, empty when none. These can never be allowed. A command too long, too often split or nested too deep
// is refused; one whose scan runs out of its budget is refused only when the quick re-read finds a rule, its description then ending in
// FallbackSuffix, and is otherwise left to Dangerous as a finding only a person may approve, once
func (r *Reader) Hardline(command string) string {
	l := shell.New(command)
	verdict, complete := "", true
	switch err := l.Run(func() { verdict = r.hardline(l, command) }); {
	case errors.Is(err, shell.ErrDeep):
		verdict = ParserLimit
	case errors.Is(err, shell.ErrSpent):
		verdict, complete = r.unread(command), false
	}
	r.scans[command] = complete
	return verdict
}

// Refusal of a command whose scan ran out of its budget: the rule the quick re-read finds, said to come from that re-read; empty when it
// finds none
func (r *Reader) unread(command string) string {
	if found := r.fallback(command); found != "" {
		return found + FallbackSuffix
	}
	return ""
}

// Whether the hardline scan of the command ran out of its budget before reading all of it, from what this reader recorded, scanning
// first when it has no record
func (r *Reader) ScanIncomplete(command string) bool {
	complete, known := r.scans[command]
	if !known {
		r.Hardline(command)
		complete = r.scans[command]
	}
	return !complete
}

// First dangerous description the command matches; ScanIncomplete when the command could not be read to its end; empty when none
func (r *Reader) Dangerous(command string) string {
	l := shell.New(command)
	found := ""
	switch err := l.Run(func() {
		r.walkDangerous(l, command, nil, func(description string) bool {
			found = description
			return false
		})
	}); {
	case errors.Is(err, shell.ErrSpent):
		found = ScanIncomplete
	case errors.Is(err, shell.ErrDeep):
		found = ParserLimit
	}
	if found == "" && r.ScanIncomplete(command) {
		found = ScanIncomplete
	}
	return found
}

// Every content rule the command matches, each once, wherever it falls in the order. None when the scan runs out: the hardline scan reads
// every variant under an equal budget, so it ran out too, and the gate asks once for the whole command
func (r *Reader) Contents(command string) []string {
	l := shell.New(command)
	var keys []string
	if err := l.Run(func() {
		r.walkDangerous(l, command, contentRules, func(description string) bool {
			if !slices.Contains(keys, description) {
				keys = append(keys, description)
			}
			return true
		})
	}); err != nil {
		return nil
	}
	return keys
}

// Every spelling of the command the dangerous rules read, in the order they read them, as far as one budget reads
func (r *Reader) Variants(command string) []string {
	l := shell.New(command)
	var out []string
	_ = l.Run(func() {
		for variant := range r.variantSeq(l, command, 0, nil, false) {
			out = append(out, variant)
		}
	})
	return out
}

// Hardline rule a full scan of the command finds
func (r *Reader) hardline(l shell.Lexer, command string) string {
	if parserLimitExceeded(command) {
		return ParserLimit
	}
	// Malformed quoting is judged on the author's quote state: normalization turns \" into ", so a valid grep -o "[^\"]*" would read as an
	// unclosed quote. Only quoted newlines are masked; they are data, and masking them keeps the quoting whole. Every source the floors read
	// is judged: the raw command and the copies with heredoc bodies dropped, where a body quote can no longer hide a later command
	for _, source := range heredocSources(l, command, true) {
		if _, malformed := l.GrepSafe(l.MaskQuotedNewlines(shell.ExpandANSIC(source))); malformed {
			return MalformedExec
		}
	}
	// The -WhatIf exemption holds only when every guarded statement previews on its own, judged on the raw command
	table := hardline
	if strings.Contains(pythonLowerName(command), "whatif") && !whatIfPreviewIsReal(command) {
		table = hardlineNoWhatIf
	}
	var capped []string
	for variant := range l.HardlineVariants(command, floors{r}, &capped) {
		lower := pythonLowerName(variant)
		masked, done := "", false
		for _, c := range table {
			target := lower
			if hardlineMasked[c.description] {
				// Positionless rules read quoted prose as data, except under a carrier (sh -c, eval, source) whose quoted words are code
				if !done {
					masked, done = lower, true
					if !hasCarrier(l, variant) {
						masked = pythonLowerName(l.MaskProse(variant))
					}
				}
				target = masked
			}
			if fires(l, c, target) {
				return c.description
			}
		}
	}
	// Eval code nested past maxEvalNesting was not read
	if len(capped) > 0 {
		return ParserLimit
	}
	return ""
}

// Hardline rule a quick re-read of a command whose scan ran out of budget finds, empty when none. The full scan finds command positions
// with a quote aware walk; a verb it never reached (true; reboot, (reboot), sudo reboot, bash -c 'rm -rf /' after many lines) must still
// be refused. Every rule reads the raw, the $'...' decoded and the normalized text, each as is and with every possible command start made a
// line break, and again with the quotes deleted, so r$'m', "of=/dev/sda" and ${HOME} read as the shell reads them. Quoted prose then reads
// as code, which can refuse more than the full scan; no rule here is slower than linear
func (r *Reader) fallback(command string) string {
	for _, text := range []string{command, shell.ExpandANSIC(command), r.normalize(shell.Lexer{}, command)} {
		lowered := pythonLowerName(text)
		unquoted := unquote.Replace(lowered)
		for _, variant := range []string{lowered, breakStarts(fallbackStarts, lowered), unquoted, breakStarts(fallbackUnquoted, unquoted)} {
			for _, c := range hardline {
				if fires(shell.Lexer{}, c, variant) {
					return c.description
				}
			}
		}
	}
	return ""
}

// Text with every possible command start the pattern finds made a line break
func breakStarts(re *regexp2.Regexp, text string) string {
	if out, err := re.Replace(text, "\n", -1, -1); err == nil {
		return out
	}
	return text
}

// Walks every dangerous description the command matches, in order, until each returns false; a description may come more than once. Only
// the rules named when only is set, without the parser limit, the execution findings and the lifecycle splice, which no content rule is
func (r *Reader) walkDangerous(l shell.Lexer, command string, only map[string]bool, each func(string) bool) {
	if parserLimitExceeded(command) {
		if only == nil {
			each(ParserLimit)
		}
		return
	}
	if scratchCleanup(command) {
		return
	}
	if only == nil {
		// Read on the raw command and first: the osascript findings are for a person alone, so an rm inside do shell script must not
		// surface as a rule a reviewer may approve
		found := classifyOsascript(l, norm.NFKC.String(strings.ReplaceAll(command, "\x00", "")))
		for _, description := range slices.Compact(slices.Sorted(slices.Values(found))) {
			if !each(description) {
				return
			}
		}
	}
	rules := r.rules
	if only != nil {
		rules = slices.DeleteFunc(slices.Clone(r.rules), func(c compiled) bool { return !only[c.description] })
	}
	var capped []string
	for variant := range r.variantSeq(l, command, 0, &capped, false) {
		lower := lowerKeepingFlags(variant)
		masked, done := "", false
		for _, c := range rules {
			hit := false
			switch {
			case dangerousMasked[c.description] || c.description == psPipeAlias:
				if !done {
					masked, done = lowerKeepingFlags(l.MaskProse(variant)), true
				}
				// A quoted | ri -r is prose, unless a launcher at command position runs the quoted text as a script
				hit = fires(l, c, masked) || c.description == psPipeAlias && fires(l, c, lower) && quotedTextExecuted(l, variant, c.re)
			case c.description == credentialUpload:
				hit = uploadOwned(l, c, lower)
			default:
				hit = fires(l, c, lower)
			}
			if hit && !each(c.description) {
				return
			}
		}
	}
	if len(capped) > 0 && only == nil && !each(ParserLimit) {
		return
	}
	if only != nil {
		// Variation selectors are checked on the raw command: NFKC folds a symbol and its selector into a letter and a selector
		if only[InvisibleUnicode] && matches(hiddenSelectors, command) {
			each(InvisibleUnicode)
		}
		return
	}
	for f := range execFindings(l, r.normalize(l, command)) {
		if !each(f.description) {
			return
		}
	}
	// Last, so an ordinary rule keeps its more specific reason: quote splicing (launchctl kick"start") is left by normalization
	if ContainsLifecycle(command, r.profile) && !each(lifecycleSplice) {
		return
	}
	if matches(hiddenSelectors, command) {
		each(InvisibleUnicode)
	}
}

// Whether one upload flag the credential rule matches belongs to curl or wget, not to awk -F, cut -d or sort -t
func uploadOwned(l shell.Lexer, c compiled, lower string) bool {
	found, err := c.re.FindAllStringIndex(lower, -1)
	if err != nil || len(found) == 0 {
		return false
	}
	starts, ends := uploadOwners(l, lower)
	return slices.ContainsFunc(found, func(at []int) bool { return ownedUpload(starts, ends, at[0]) })
}

// Whether the command only removes one of icebath's own scratch scripts from the temp folder
func scratchCleanup(command string) bool {
	argv, err := strs.Shell(command)
	if err != nil || len(argv) != 3 || argv[0] != "rm" || argv[1] != "-f" {
		return false
	}
	operand, temp := argv[2], fsx.Resolved(os.TempDir())
	name := filepath.Base(operand)
	return operand == filepath.Join(temp, name) && filepath.Dir(fsx.Resolved(operand)) == temp && scratchName.MatchString(name)
}
