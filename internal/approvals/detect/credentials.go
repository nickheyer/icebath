package detect

import (
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Rule descriptions for commands that delete, move or overwrite a credential location (config.Secrets).
const (
	credentialDelete    = "delete/move/wipe a credential file"
	credentialOverwrite = "overwrite a credential file"
)

// credentialPath matches a credential location of secrets in lowercased, home-folded text: a credential store under the icebath home or
// one of its profiles, or a credential location under the user's home, or anything inside either.
func credentialPath(secrets config.Secrets) string {
	alternation := func(places []string) string {
		quoted := make([]string, 0, len(places))
		for _, place := range places {
			// A space in a location may be written escaped in a shell word.
			quoted = append(quoted, strings.ReplaceAll(regexp.QuoteMeta(strings.ToLower(place)), " ", `\\? `))
		}
		slices.SortFunc(quoted, func(a, b string) int { return len(b) - len(a) })
		return strings.Join(quoted, "|")
	}
	inside := `(?:/[^\s"'` + "`" + `;|&<>()]*)?` + pathWordEnd
	return `(?:` + homeRoot + `/(?:profiles/[^/\s"'` + "`" + `]+/)?(?:` + alternation(secrets.Stores()) + `)` + inside + `|` + homePrefix +
		`(?:` + alternation(secrets.Home()) + `)` + inside + `)`
}

// credentialDeleting matches a command that deletes, wipes or moves a credential location of secrets.
func credentialDeleting(secrets config.Secrets) string {
	target := credentialPath(secrets)
	return `(?:` + cmdPos + `(?:rm|unlink|shred|truncate)\b[^;|&\n]*\s["']?` + target + `|` + cmdPos + `mv\b[^;|&\n]*\s["']?` + target + `)`
}

// credentialOverwriting matches a command that overwrites a credential location of secrets: a copy, install or sync onto it, dd, tee, a
// redirection, or an in-place edit.
func credentialOverwriting(secrets config.Secrets) string {
	target := credentialPath(secrets)
	return `(?:` + cmdPos + `(?:cp|install|rsync)\b[^;|&\n]*\s["']?` + target + `(?=\s*(?:$|[;&|#<>\n]|\d+[<>]))` +
		`|` + cmdPos + `dd\b[^;|&\n]*\bof=["']?` + target +
		`|` + cmdPos + `tee\b[^;|&\n]*\s["']?` + target +
		`|>[>|]?\s*["']?` + target +
		`|\bsed\s+(?:-[^\s]*i|--in-place\b).*` + target +
		`|\b(?:perl|ruby)\b.*(?:^|\s)-[^\s]*i\b.*` + target + `)`
}

// credentialRules keeps the credential rule compiled for each pattern, so the readers made for one set of credential locations share it.
// A process sees as many patterns as its profiles differ in the locations their plugins declare.
var credentialRules sync.Map

// credentialMatch returns a rule matcher for pattern. The pattern compiles the way every rule does, the first time the matcher reads a
// command.
func credentialMatch(pattern string) func(shell.Lexer, string) bool {
	rule, kept := credentialRules.Load(pattern)
	if !kept {
		rule, _ = credentialRules.LoadOrStore(pattern, python(pattern, regexp2.IgnoreCase|regexp2.Singleline))
	}
	return func(_ shell.Lexer, text string) bool { return matches(rule.(func() *regexp2.Regexp)(), text) }
}
