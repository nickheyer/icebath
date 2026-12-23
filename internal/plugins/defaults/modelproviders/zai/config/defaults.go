package config

import (
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// key matches an API key: 32 lowercase hex digits, a dot, and 16 or more letters and digits, apart from the characters of a file
// name. It is compiled on first use.
var key = sync.OnceValue(func() *regexp2.Regexp {
	return regexp2.MustCompile(`(?<![A-Za-z0-9_.-])([0-9a-f]{32}\.[A-Za-z0-9]{16,})(?![A-Za-z0-9_.-])`, regexp2.None)
})

// Register declares what an API key of this service looks like, so one is masked wherever it shows up.
func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{Shapes: []config.CredentialShape{{Title: "Z.AI key", Mask: maskKeys, Begins: mayBegin}}})
}

// maskKeys replaces every API key in text with with(key). Every key has a dot, so text without one holds none.
func maskKeys(text string, with func(string) string) string {
	if !strings.Contains(text, ".") {
		return text
	}
	return redact.Replace(key(), text, func(m *regexp2.Match) string { return with(m.GroupByNumber(1).String()) })
}

// mayBegin reports whether tail ends with 8 to 32 lowercase hex digits that could be the first part of a key, so a streamed reply
// holds them back until what follows shows whether it is one.
func mayBegin(tail string) bool {
	run := len(tail) - len(strings.TrimRight(tail, "0123456789abcdef"))
	if run < 8 || run > 32 {
		return false
	}
	if run == len(tail) {
		return true
	}
	c := tail[len(tail)-run-1]
	return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-')
}
