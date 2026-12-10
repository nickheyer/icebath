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

// Size, unseparated length, substitution depth, and separator limits for command scanning.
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

// normalize decodes $'...' strings, applies NFKC, folds home paths, strips escapes/empty quotes, and normalizes $IFS.
// $'...' expansion runs first so escaped hex commands (e.g., $'\x72\x6d') and encoded paths decode before escape stripping and folding.
func (r *Reader) normalize(l shell.Lexer, command string) string {
	command = shell.ExpandANSIC(command)
	command = norm.NFKC.String(strings.ReplaceAll(term.StripANSI(command), "\x00", ""))
	// Strip line continuations before general escape stripping so trailing backslashes do not fuse adjacent tokens.
	command = lineContinuation.ReplaceAllString(command, "")
	// Fold homes before stripping backslashes so Windows paths like C:\Users\me remain intact for matching.
	command = r.fold(command)
	command = escaped.ReplaceAllString(command, "${1}")
	command = emptyLiterals.Replace(command)
	if spaced, err := ifs.Replace(command, " ", -1, -1); err == nil {
		return spaced
	}
	return command
}

// lowerKeepingFlags lowercases text while preserving case on dash-prefixed flags.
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

// parserLimitExceeded reports whether command exceeds length, separator count, or substitution nesting limits.
// Substitution depth is checked after NFKC folding (with and without line continuations).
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
