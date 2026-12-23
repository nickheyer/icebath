package redact

import (
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/cases"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Documentation placeholder in a password slot (<password>, ${REDIS_PASSWORD}, %PW%), which rejects real passwords like
// $ecretPassw0rd.
var dsnPlaceholder = sync.OnceValue(func() *whole {
	return wholeOf(`<(?:[a-z][a-z_ -]*|[A-Z][A-Z_ -]*)>|\$\{?[A-Z_][A-Z0-9_]*\}?|%[A-Z_][A-Z0-9_]*%`, regexp2.None)
})

// Placeholder words commonly used in documentation password slots.
var sampleWords = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"password": true, "passwd": true, "pass": true, "pw": true, "pwd": true, "secret": true, "token": true}
})

// Expression of dsnQuery, which the built-in pattern list shows without compiling it.
const dsnQueryExpr = `(?:postgres(?:ql)?|mysql|mariadb|mongodb|rediss?|amqps?)(?:\+(?>[a-z0-9]+))?://` +
	`(?>(?:[^` + strs.SpaceClass + `?#:]|:(?!//))*)\?[^` + strs.SpaceClass + `#"<>]+`

var (
	// Database URL with query parameters (including jdbc: and SQLAlchemy +driver forms),
	// stopping before any subsequent "://" so scans stay linear.
	dsnQuery = compiled2(dsnQueryExpr, regexp2.IgnoreCase)
	// Password query parameter key in a database URL.
	dsnPassword = compiled(`(?i)[?&;](?:(?:ssl)?password|passwd|pwd)=`)
)

// sample reports whether password is a template ({pw}), documentation placeholder, or field-name literal.
func sample(password string) bool {
	return strings.HasPrefix(password, "{") && strings.HasSuffix(password, "}") || full(dsnPlaceholder(), password) ||
		sampleWords()[cases.Fold().String(password)]
}

// template reports whether a query parameter value is a template or documentation placeholder.
func template(value string) bool {
	return strings.HasPrefix(value, "{") || strings.HasPrefix(value, "${") || sample(value)
}

// dsnQueries masks password=, pwd=, passwd=, and sslpassword= query parameters in database URLs.
func dsnQueries(text string) string {
	return sub(dsnQuery(), text, func(m *regexp2.Match) string {
		start, length := m.ByteRange()
		return dsnParams(text[start : start+length])
	})
}

// dsnParams masks password query values in a database URL, stopping at '&', '#', or whitespace.
// Semicolons are treated as password data unless they terminate a template followed by a ";key=" sibling.
func dsnParams(query string) string {
	var b strings.Builder
	pos := 0
	for {
		loc := dsnPassword().FindStringIndex(query[pos:])
		if loc == nil {
			break
		}
		key := pos + loc[1]
		headEnd := valueRun(query, key, ";&#\"'<>")
		head := query[key:headEnd]
		b.WriteString(query[pos:key])
		if template(head) && sibling(query, headEnd) {
			// Stop before the sibling semicolon so the scan stays linear.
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

// valueRun returns the end offset of a parameter value starting at byte i, stopping at any rune in stops or whitespace.
func valueRun(s string, i int, stops string) int {
	for j, c := range s[i:] {
		if strings.ContainsRune(stops, c) || strs.Space(c) {
			return i + j
		}
	}
	return len(s)
}

// sibling reports whether a ";key=" parameter starts at byte i.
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
