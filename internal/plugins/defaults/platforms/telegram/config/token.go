package config

import (
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// token matches a bot token, [bot]<id>:<secret>, after an identifier boundary, an escape sequence or an ANSI color code.
var token = sync.OnceValue(func() *regexp2.Regexp {
	return regexp2.MustCompile(`(?<boundary>\\[nrtbfv]|\\x[0-9a-fA-F]{2}|\\u[0-9a-fA-F]{4}|\\U[0-9a-fA-F]{8}|%[0-9a-fA-F]{2}`+
		`|(?<csi>(?:\x1b|\\x1b|\\u001[bB]|\\033)\[[0-?]*[ -/]*[@-~])|(?<![A-Za-z_\d]))(?<bot>bot)?(?<id>\d{8,}):(?<body>[-A-Za-z0-9_]{30,})`,
		regexp2.ExplicitCapture)
})

// maskTokens masks the secret of every bot token in text and keeps the bot's number and what stands before it. An escape that decodes
// to a letter, a digit or an underscore is part of a longer name, so what follows it is no token. Every token has a colon, so text
// without one holds none.
func maskTokens(text string, _ func(string) string) string {
	if !strings.Contains(text, ":") {
		return text
	}
	return redact.Replace(token(), text, func(m *regexp2.Match) string {
		boundary := named(m, "boundary")
		if g := m.GroupByName("csi"); len(boundary) > 2 && (g == nil || len(g.Captures) == 0) {
			digits := boundary[2:]
			if boundary[0] == '%' {
				digits = boundary[1:]
			}
			code, err := strconv.ParseUint(digits, 16, 64)
			if err != nil || code > unicode.MaxRune {
				return m.String()
			}
			if r := rune(code); r == '_' || r < utf8.RuneSelf && unicode.IsLetter(r) || unicode.IsDigit(r) {
				return m.String()
			}
		}
		return boundary + named(m, "bot") + named(m, "id") + ":***"
	})
}

// named returns the text of the group called name in m, or "" when it matched nothing.
func named(m *regexp2.Match, name string) string {
	if g := m.GroupByName(name); g != nil && len(g.Captures) > 0 {
		return g.String()
	}
	return ""
}
