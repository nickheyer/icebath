package detect

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/unicode/norm"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Longest commands, and longest without a separator, the rules read; deepest real $( nesting; most separators
const (
	maxCommandChars      = 128000
	maxUnseparatedChars  = 4096
	maxSubstitutionDepth = 32
	maxCommandSeparators = 25000
)

var (
	lineContinuation = regexp.MustCompile(`\\\r?\n`)
	escaped          = regexp.MustCompile(`\\([^\n])`)
	ifs              = regexp2.MustCompile(dialect(`\$\{IFS\b[^}]*\}|\$IFS\b`), regexp2.None)
	emptyLiterals    = strings.NewReplacer("''", "", `""`, "")
)

// Command spelled so escapes, ANSI-C quoting, full width letters, spelled out homes and splicing can't hide what it does. $'...' is
// decoded first: the escape strip would leave $'\x72\x6d' as $'x72x6d', and the home folds must see a decoded path
func (r *Reader) normalize(l shell.Lexer, command string) string {
	command = shell.ExpandANSIC(command)
	command = norm.NFKC.String(strings.ReplaceAll(term.StripANSI(command), "\x00", ""))
	// A continuation goes before the escape strip, whose class skips newlines and would leave the backslash between two words
	command = lineContinuation.ReplaceAllString(command, "")
	// The folds run before the escape strip, which would dissolve C:\Users\me into C:Usersme
	command = r.fold(command)
	command = escaped.ReplaceAllString(command, "${1}")
	command = emptyLiterals.Replace(command)
	if spaced, err := ifs.Replace(command, " ", -1, -1); err == nil {
		return spaced
	}
	return command
}

// Command lowered save for words starting with a dash, whose case can matter
func lowerKeepingFlags(text string) string {
	var b strings.Builder
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		j := i + size
		blank := strs.Space(r)
		for j < len(text) {
			r2, s2 := utf8.DecodeRuneInString(text[j:])
			if strs.Space(r2) != blank {
				break
			}
			j += s2
		}
		if word := text[i:j]; blank || strings.HasPrefix(word, "-") {
			b.WriteString(word)
		} else {
			b.WriteString(pythonLowerName(word))
		}
		i = j
	}
	return b.String()
}

// Whether the command is too long, split too often or nested too deep to read safely. Separators are counted without quoting, so a quoted
// one counts too: past the ceiling the command is refused rather than read in part. The nesting is the author's, read after NFKC (a $ and
// a full width paren U+FF08 fold to $() with and without line continuations (bash reads $\<newline>( as $(); nesting only the escape strip makes
// (\$\() is no nesting to bash and is left to the scan budget
func parserLimitExceeded(command string) bool {
	n := utf8.RuneCountInString(command)
	if n > maxCommandChars || n > maxUnseparatedChars && !strings.ContainsAny(command, ";&|\n") {
		return true
	}
	folded := norm.NFKC.String(command)
	depth := shell.SubstitutionDepth(folded)
	if joined := shell.JoinContinuations(folded); joined != folded {
		depth = max(depth, shell.SubstitutionDepth(joined))
	}
	if depth > maxSubstitutionDepth {
		return true
	}
	return strings.Count(command, ";")+strings.Count(command, "&")+strings.Count(command, "|")+strings.Count(command, "\n") >= maxCommandSeparators
}
