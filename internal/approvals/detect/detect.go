package detect

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/unicode/norm"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Rule descriptions used by the approval gate and persisted as allowlist keys.
const (
	// Command exceeds length, separator, or substitution/eval nesting limits.
	ParserLimit = "command parser limit exceeded"
	// Executable payload has unclosed quoting so its target command cannot be determined.
	MalformedExec = "command parser limit or malformed executable payload"
	// Scan exhausted its budget, allowing a one-time manual approval without persisting a grant.
	ScanIncomplete = "command too complex to scan fully: review before running"
	// Suffix appended when a fallback scan matches a hardline rule on an incomplete scan.
	FallbackSuffix   = " (fallback scan of a command too complex to scan fully: quoted text can match)"
	InvisibleUnicode = "invisible or bidirectional Unicode control character (possible obfuscation)"
	lifecycleSplice  = "stop/restart icebath gateway via shell-spliced verb (kills running agents)"
)

// Options configures a Reader for a specific profile, icebath home directories, and CLI policy flag rule.
type Options struct {
	Profile string
	Homes   []string
	// Pattern matching icebath CLI commands that modify approval settings, or nil for basePolicy (-p/--profile only).
	Policy *regexp2.Regexp
	// Credential locations whose deletion, move or overwrite needs approval; the zero value holds the locations core names itself.
	Secrets config.Secrets
	// Shell state the commands start in from the session's earlier commands (exported variables, functions, aliases), or nil
	Carried *shell.Carried
}

// Reader evaluates shell commands against hardline, dangerous, and guard rules for a single profile.
type Reader struct {
	// Target profile (lifecycle commands targeting another profile are ignored).
	profile string
	icebath []fold
	user    []fold
	policy  *regexp2.Regexp
	// Patterns of this reader's credential rules.
	credentials []string
	// Compiled dangerous rules configured with this reader's policy and credential rules, nil until the reader first walks them
	rules []compiled
	// Cache mapping commands to whether their hardline scan completed within budget.
	scans map[string]bool
	// Unanalyzable constructs recorded during the last deny scan per command.
	denials map[string]string
	// Shell state the commands start in, read as set before each line
	carried *shell.Carried
}

// Default policy rule matching -p and --profile without plugin-specific launch flags.
var basePolicy = sync.OnceValue(func() *regexp2.Regexp { return PolicyRule(nil) })

// New returns a Reader configured with o. Rules compile when the reader first reads a command, never here.
func New(o Options) *Reader {
	return &Reader{profile: o.Profile, icebath: icebathFolds(o.Homes), user: userFolds(), policy: o.Policy,
		credentials: []string{credentialDeleting(o.Secrets), credentialOverwriting(o.Secrets)}, scans: map[string]bool{}, denials: map[string]string{},
		carried: o.Carried}
}

// table returns the dangerous rules with the reader's policy and credential rules in their rows.
func (r *Reader) table() []compiled {
	if r.rules == nil {
		r.rules = slices.Clone(dangerous())
		r.rules[policyRow].match = policyMatch(r.policyRule())
		r.rules[deleteRow].match = credentialMatch(r.credentials[0])
		r.rules[overwriteRow].match = credentialMatch(r.credentials[1])
	}
	return r.rules
}

// policyRule returns the policy rule the reader was given, or the default one.
func (r *Reader) policyRule() *regexp2.Regexp {
	if r.policy == nil {
		return basePolicy()
	}
	return r.policy
}

// Kinds returns every unique dangerous rule description eligible for the allowlist.
func Kinds() []string {
	var out []string
	for _, r := range dangerousRules {
		if !slices.Contains(out, r.description) {
			out = append(out, r.description)
		}
	}
	return out
}

// RemoteKinds returns remote repository write rule descriptions in evaluation order.
func RemoteKinds() []string {
	return []string{GhPrMerge, GhRelease, GhReleaseEdit, GhApiWrite, GitPushDefault, GitPushAll}
}

// Key returns a cache key capturing the reader's profile, policy pattern, and home-directory folds.
func (r *Reader) Key() string {
	parts := append([]string{r.profile, r.policyRule().String()}, r.credentials...)
	for _, f := range slices.Concat(r.icebath, r.user) {
		parts = append(parts, f.replacement, f.re.String(), strconv.FormatBool(f.bare), strconv.FormatBool(f.spelled))
	}
	return strings.Join(parts, "\x00")
}

// Carried returns the shell state the reader's commands start in, or nil.
func (r *Reader) Carried() *shell.Carried {
	return r.carried
}

// FoldHomes rewrites configured icebath home paths to ~/.icebath and the user's home directory to ~.
func (r *Reader) FoldHomes(command string) string {
	return r.fold(command)
}

// Fallback command-start patterns used when the full lexer budget is exhausted (unquoted mode preserves ${ so ${HOME} stays intact).
var (
	fallbackStarts   = python(`\$\(|[;&|(){}`+"`"+`'"\n]|(?<![\w./-])(?:if|then|else|elif|do|while|until|!)(?=\s)`, regexp2.None)
	fallbackUnquoted = python(`\$\(|[;&|()`+"`"+`\n]|(?<!\$)\{|\}|(?<![\w./-])(?:if|then|else|elif|do|while|until|!)(?=\s)`, regexp2.None)
	unquote          = strings.NewReplacer("'", "", `"`, "")
	scratchName      = native(`\Aicebath-(?:verify|ad-hoc)-[A-Za-z0-9_.-]+\z`)
)

// Hardline returns the first matched hardline rule description, or empty if none matches.
// Exceeding parser limits returns ParserLimit, and budget exhaustion falls back to a linear scan with FallbackSuffix.
func (r *Reader) Hardline(command string) string {
	l := shell.NewIn(command, r.carried)
	verdict, complete := "", true
	switch err := l.Run(func() { verdict = r.hardline(l, command) }); {
	case errors.Is(err, shell.ErrDeep):
		verdict = ParserLimit
	case errors.Is(err, shell.ErrSpent):
		verdict, complete = r.unread(command), false
	}
	// A construct the reader cannot read (a program on standard input it cannot see, a bound it reached) leaves the scan incomplete.
	if l.Incomplete() != "" {
		complete = false
	}
	r.scans[command] = complete
	return verdict
}

// unread runs the linear fallback scan after budget exhaustion and appends FallbackSuffix on a match.
func (r *Reader) unread(command string) string {
	if found := r.fallback(command); found != "" {
		return found + FallbackSuffix
	}
	return ""
}

// ScanIncomplete reports whether the hardline scan of command exhausted its budget or met a construct it cannot read, running Hardline
// if uncached.
func (r *Reader) ScanIncomplete(command string) bool {
	complete, known := r.scans[command]
	if !known {
		r.Hardline(command)
		complete = r.scans[command]
	}
	return !complete
}

// Dangerous returns the first dangerous rule description matched by command, ScanIncomplete if budget-limited, or empty.
func (r *Reader) Dangerous(command string) string {
	l := shell.NewIn(command, r.carried)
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

// Contents returns unique content-rule descriptions matched by command, or nil if scanning exceeds the budget.
func (r *Reader) Contents(command string) []string {
	l := shell.NewIn(command, r.carried)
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

// Variants returns all command variants generated for dangerous rule matching within a single budget.
func (r *Reader) Variants(command string) []string {
	l := shell.NewIn(command, r.carried)
	var out []string
	_ = l.Run(func() {
		for variant := range r.variantSeq(l, command, 0, nil, false) {
			out = append(out, variant)
		}
	})
	return out
}

// hardline evaluates hardline rules using a full quote-aware scan.
func (r *Reader) hardline(l shell.Lexer, command string) string {
	if parserLimitExceeded(command) {
		return ParserLimit
	}
	// Check malformed quoting before normalization converts \" to " so valid escapes like grep -o "[^\"]*" do not fail.
	// Mask quoted newlines so multi-line data strings stay balanced across all heredoc-filtered sources.
	for _, source := range heredocSources(l, command, true) {
		if _, malformed := l.GrepSafe(l.MaskQuotedNewlines(shell.ExpandANSIC(source))); malformed {
			return MalformedExec
		}
	}
	// Only allow -WhatIf exemptions when every guarded cmdlet previews independently on the raw command.
	table := hardline()
	if strings.Contains(pythonLowerName(command), "whatif") && !whatIfPreviewIsReal(command) {
		table = hardlineNoWhatIf()
	}
	var capped []string
	for variant := range l.HardlineVariants(command, floors{r: r}, &capped) {
		lower := pythonLowerName(variant)
		masked, done := "", false
		for _, c := range table {
			target := lower
			if hardlineMasked[c.description] {
				// Positionless rules ignore quoted prose unless a carrier (sh -c, eval, source) executes quoted payloads.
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
	// Fail closed when nested eval exceeded maxEvalNesting.
	if len(capped) > 0 {
		return ParserLimit
	}
	return ""
}

// fallback runs linear-time hardline checks over raw, ANSI-C expanded, normalized, and unquoted forms after budget exhaustion.
func (r *Reader) fallback(command string) string {
	for _, text := range []string{command, shell.ExpandANSIC(command), r.normalize(shell.Lexer{}, command)} {
		lowered := pythonLowerName(text)
		unquoted := unquote.Replace(lowered)
		for _, variant := range []string{lowered, breakStarts(fallbackStarts(), lowered), unquoted, breakStarts(fallbackUnquoted(), unquoted)} {
			for _, c := range hardline() {
				if fires(shell.Lexer{}, c, variant) {
					return c.description
				}
			}
		}
	}
	return ""
}

// breakStarts replaces matches of re with newlines to expose potential command starts.
func breakStarts(re *regexp2.Regexp, text string) string {
	if out, err := re.Replace(text, "\n", -1, -1); err == nil {
		return out
	}
	return text
}

// walkDangerous invokes each for dangerous rule matches in order until each returns false.
// When only is non-nil, only matching content rules are evaluated (excluding parser limits, exec findings, and lifecycle checks).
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
		// Evaluate osascript first on raw input so manual-only findings cannot be auto-approved as inner shell rules.
		found := classifyOsascript(l, norm.NFKC.String(strings.ReplaceAll(command, "\x00", "")))
		for _, description := range slices.Compact(slices.Sorted(slices.Values(found))) {
			if !each(description) {
				return
			}
		}
	}
	rules := r.table()
	if only != nil {
		rules = slices.DeleteFunc(slices.Clone(rules), func(c compiled) bool { return !only[c.description] })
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
				// Quoted | ri -r is prose unless executed by a command-position script launcher.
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
		// Check variation selectors on raw input before NFKC folds base symbols.
		if only[InvisibleUnicode] && matches(hiddenSelectors(), command) {
			each(InvisibleUnicode)
		}
		return
	}
	for f := range execFindings(l, r.normalize(l, command)) {
		if f.description != "" && !each(f.description) {
			return
		}
	}
	// Run lifecycle splice last so specific dangerous rules take precedence over quote-spliced matches.
	if ContainsLifecycle(command, r.profile) && !each(lifecycleSplice) {
		return
	}
	if matches(hiddenSelectors(), command) {
		each(InvisibleUnicode)
	}
}

// uploadOwned reports whether an upload flag matched by c belongs to a curl or wget command rather than awk/cut/sort.
func uploadOwned(l shell.Lexer, c compiled, lower string) bool {
	found, err := c.re.FindAllStringIndex(lower, -1)
	if err != nil || len(found) == 0 {
		return false
	}
	starts, ends := uploadOwners(l, lower)
	return slices.ContainsFunc(found, func(at []int) bool { return ownedUpload(starts, ends, at[0]) })
}

// scratchCleanup reports whether command only deletes a temporary icebath scratch script.
func scratchCleanup(command string) bool {
	argv, err := strs.Shell(command)
	if err != nil || len(argv) != 3 || argv[0] != "rm" || argv[1] != "-f" {
		return false
	}
	operand, temp := argv[2], fsx.Resolved(os.TempDir())
	name := filepath.Base(operand)
	return operand == filepath.Join(temp, name) && filepath.Dir(fsx.Resolved(operand)) == temp && scratchName().MatchString(name)
}
