package redact

import (
	"regexp"
	"strings"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/cases"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A docs sample in a password slot, the whole of it: a lower case or ALL CAPS name in angle brackets (<password>), an upper case
// variable reference (${REDIS_PASSWORD}) or a Windows one (%PW%). $ecretPassw0rd and <Zq8x...> are real passwords that start the same way
var dsnPlaceholder = wholeOf(`<(?:[a-z][a-z_ -]*|[A-Z][A-Z_ -]*)>|\$\{?[A-Z_][A-Z0-9_]*\}?|%[A-Z_][A-Z0-9_]*%`, regexp2.None)

// Words docs write in a password slot, user:password@host, naming the field rather than filling it in
var sampleWords = map[string]bool{"password": true, "passwd": true, "pass": true, "pw": true, "pwd": true, "secret": true,
	"token": true}

var (
	// A database address with a query, and its jdbc: and SQLAlchemy +driver forms: the scheme, the authority and path up to the next ://
	// so a run of addresses stays linear, then the query up to a blank, a fragment, a quote or an angle bracket. Case folds as Python's
	// does, a Turkish upper casing of mariadb included
	dsnQuery = regexp2.MustCompile(pyCase(`(?:postgres(?:ql)?|mysql|mariadb|mongodb|rediss?|amqps?)(?:\+(?>[a-z0-9]+))?://`+
		`(?>(?:[^`+strs.SpaceClass+`?#:]|:(?!//))*)\?[^`+strs.SpaceClass+`#"<>]+`), regexp2.IgnoreCase)
	// A password key of such a query
	dsnPassword = regexp.MustCompile(`(?i)[?&;](?:(?:ssl)?password|passwd|pwd)=`)
)

// Whether a password is a template (user:{pw}@, {{ pw }}), a docs sample or the name of the field, never a literal secret
func sample(password string) bool {
	return strings.HasPrefix(password, "{") && strings.HasSuffix(password, "}") || full(dsnPlaceholder, password) ||
		sampleWords[cases.Fold().String(password)]
}

// Whether a query value is a template: a raw { is no part of a URL query, so a value opening one is a template cut at its first blank or
// quote ({{ .Values.pw }}, ${{ secrets.PG }}, {cfg['pw']}), or a sample
func template(value string) bool {
	return strings.HasPrefix(value, "{") || strings.HasPrefix(value, "${") || sample(value)
}

// Text with the password parameters of database address queries masked: unlike the query of a web address, such a query is never a
// token a workflow passes back, so password=, pwd=, passwd= and sslpassword= values always mask
func dsnQueries(text string) string {
	return sub(dsnQuery, text, func(m *regexp2.Match) string {
		start, length := m.ByteRange()
		return dsnParams(text[start : start+length])
	})
}

// The query of a database address with its password values masked. A value runs to the next &, # or blank, as these schemes join
// parameters with &, so a ; is password data (password=Zq7x;a=b) and a ;sslmode=... after a password masks with it, failing closed. The
// one exception is a template followed by a ;key= sibling (password=${PG};password=...): the template ends at that ; and the sibling is
// judged on its own. A template is kept only as the whole value: PASSWORD;Zq7x and {pw};Zq7x are data
func dsnParams(query string) string {
	var b strings.Builder
	pos := 0
	for {
		loc := dsnPassword.FindStringIndex(query[pos:])
		if loc == nil {
			break
		}
		key := pos + loc[1]
		headEnd := valueRun(query, key, ";&#\"'<>")
		head := query[key:headEnd]
		b.WriteString(query[pos:key])
		if template(head) && sibling(query, headEnd) {
			// Nothing past the sibling's ; was read, so the scan stays linear
			b.WriteString(head)
			pos = headEnd
			continue
		}
		pos = valueRun(query, headEnd, "&#\"'<>")
		switch {
		case pos == headEnd && template(head):
			b.WriteString(head)
		case pos > key:
			b.WriteString("***")
		}
	}
	b.WriteString(query[pos:])
	return b.String()
}

// Where a value that starts at byte i ends: at the first of the stops or of Python's blanks
func valueRun(s string, i int, stops string) int {
	for j, c := range s[i:] {
		if strings.ContainsRune(stops, c) || strs.Space(c) {
			return i + j
		}
	}
	return len(s)
}

// Whether a ;key= sibling starts at byte i of the query
func sibling(query string, i int) bool {
	if i >= len(query) || query[i] != ';' {
		return false
	}
	j := i + 1
	if j >= len(query) || !(query[j] == '_' || query[j] >= 'A' && query[j] <= 'Z' || query[j] >= 'a' && query[j] <= 'z') {
		return false
	}
	for j++; j < len(query); j++ {
		c := query[j]
		switch {
		case c == '=':
			return true
		case !(c == '_' || c == '.' || c == '-' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9'):
			return false
		}
	}
	return false
}
