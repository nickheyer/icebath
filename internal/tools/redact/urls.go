package redact

import (
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/cases"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Digest algorithm prefixes in NAME=algo:digest pairs, excluded from basicPair user:pass matching.
var hashAlgos = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"md5": true, "sha1": true, "sha224": true, "sha256": true, "sha384": true, "sha512": true, "sha3-224": true,
		"sha3-256": true, "sha3-384": true, "sha3-512": true, "blake2b": true, "blake2s": true, "ripemd160": true, "crc32": true,
		"crc32c": true}
})

const (
	// Expression of dbConnection, which the built-in pattern list shows without compiling it.
	dbConnectionExpr = `((?:postgres(?:ql)?|mysql|mongodb(?:\+srv)?|rediss?|amqps?)://(?>[^:` + strs.SpaceClass + `]*):)` +
		`((?>(?:(?>[^@:` + strs.SpaceClass + `]+)|:(?!//))+))(@)`
	// Expression of urlBareToken, which the built-in pattern list shows without compiling it.
	urlBareTokenExpr = `((?:https?|wss?|git|ssh|ftp|ftps|sftp)://)([^:@/"` + strs.SpaceClass + `]{8,})(@` + notBlank + `+)`
	// Expression of strictParam, which the built-in pattern list shows without compiling it.
	strictParamExpr = `([?#&;])([A-Za-z0-9_.~+%\-]+)=([^#&;"'<>` + strs.SpaceClass + `]*(?:'[A-Za-z0-9_~+%\-][^#&;"'<>` +
		strs.SpaceClass + `]*)*)`
	// Expression of networkPath, which the built-in pattern list shows without compiling it.
	networkPathExpr = `(?<![^"'=(` + "`" + `,\[` + strs.SpaceClass + `])(//)([^/?#@:"` + strs.SpaceClass + `]+)` +
		`:([^/?#@"` + strs.SpaceClass + `]{8,})@`
	// Expression of basicPair, which the built-in pattern list shows without compiling it.
	basicPairExpr = `(?<![A-Za-z0-9_.\-])([A-Za-z][A-Za-z0-9_.\-]{0,63})=(["']?)([A-Za-z0-9._~\-]{2,})` +
		`(?::(?!//)([^'"/:@` + strs.SpaceClass + `]+))\2(?![^;,&|)\]}"'` + "`" + strs.SpaceClass + `])`
	// Expression of webappLink, which the built-in pattern list shows without compiling it.
	webappLinkExpr = `((?<![A-Za-z0-9_-])icebath-session=|/webapp/launch#(?:[^#` + strs.SpaceClass + `]*?&)?ticket=)[A-Za-z0-9_-]{20,}`
)

var (
	// Database scheme://user:PASSWORD@host, stopping at whitespace, '@', or a ':' starting another scheme.
	dbConnection = compiled2(dbConnectionExpr, regexp2.IgnoreCase)
	// scheme://TOKEN@host with an uncolonized >=8-char token in userinfo.
	urlBareToken = compiled2(urlBareTokenExpr, regexp2.IgnoreCase)
	// URL authority userinfo (//user:pass@) stopping before path, query, fragment, or quote.
	userinfoPair = compiled2(`(//)([^/?#@"`+strs.SpaceClass+`]+)@`, regexp2.None)
	// URL parameter keeping separator and name, where apostrophes followed by token chars stay inside the value.
	strictParam = compiled2(strictParamExpr, regexp2.None)
	// Full userinfo block anchored on "//".
	strictUserinfo = compiled2(`//[^/?#@"`+strs.SpaceClass+`]+@`, regexp2.None)
	// Schemeless //user:pass@host network share path with >=8-char password.
	networkPath = compiled2(networkPathExpr, regexp2.None)
	// NAME=user:pass credential pair under a credential-related variable name.
	basicPair = compiled2(basicPairExpr, regexp2.None)
	// Version suffix (e.g., 24.04-noble, v1.2.3-alpine) excluded from basicPair passwords.
	versionTag = compiled2(`\A[vV]?\d+(\.\d+)+`, regexp2.None)
	// Lowercase hyphen/dot word tag excluded from basicPair passwords.
	wordTag = compiled(`^[a-z]+(?:[.\-][a-z]+)*$`)
	// Variable name keywords indicating NAME=user:pass credentials.
	basicPairName = compiled(`(?i)auth|basic|cred|login|proxy|userpass|userinfo`)
	// Standalone single-line k=v&k=v form body.
	formBody = compiled2(`\A[A-Za-z_][A-Za-z0-9_.-]*=[^&`+strs.SpaceClass+`]*(?:&[A-Za-z_][A-Za-z0-9_.-]*=[^&`+strs.SpaceClass+`]*)+\z`,
		regexp2.None)
	// Browser sign-in URL fragments containing icebath-session= or /webapp/launch#ticket= credentials.
	webappLink = compiled2(webappLinkExpr, regexp2.None)
)

// urlCredentials masks database URL passwords, database query passwords, the secrets of the URL forms plugins declare as
// credentials, bare userinfo tokens, and user:pass URL credentials.
// Preserves {name} templates in code mode and placeholder passwords in password-only URLs, and uses nonreusable markers when read is
// true.
func urlCredentials(declared *prefixes, text string, code, read bool) string {
	text = sub(dbConnection(), text, func(m *regexp2.Match) string {
		head, password := nth(m, 1), nth(m, 2)
		if code && strings.HasPrefix(password, "{") && strings.HasSuffix(password, "}") {
			return m.String()
		}
		if strings.HasSuffix(head, "://:") && full(dsnPlaceholder(), password) {
			return m.String()
		}
		return head + "***" + nth(m, 3)
	})
	text = dsnQueries(text)
	with := Ends
	if read {
		with = nonreusable
	}
	text = declared.addressed(text, with)
	text = sub(urlBareToken(), text, func(m *regexp2.Match) string { return nth(m, 1) + Ends(nth(m, 2)) + nth(m, 3) })
	return userinfoPasswords(text)
}

// userinfoPasswords masks the password in scheme://user:pass@host while skipping templates and documentation placeholders.
func userinfoPasswords(text string) string {
	return sub(userinfoPair(), text, func(m *regexp2.Match) string {
		user, password, ok := strings.Cut(nth(m, 2), ":")
		if !ok || password == "" || sample(password) {
			return m.String()
		}
		return nth(m, 1) + user + ":***@"
	})
}

// networkPaths masks passwords in schemeless //user:pass@host paths while skipping templates and placeholders.
func networkPaths(text string) string {
	return sub(networkPath(), text, func(m *regexp2.Match) string {
		if sample(nth(m, 3)) {
			return m.String()
		}
		return nth(m, 1) + nth(m, 2) + ":***@"
	})
}

// basicPairs masks passwords in NAME=user:pass assignments when name indicates credentials and password is not a digest, tag, or template.
func basicPairs(text string) string {
	return sub(basicPair(), text, func(m *regexp2.Match) string {
		name, quote, user, password := nth(m, 1), nth(m, 2), nth(m, 3), nth(m, 4)
		if password == "" || !basicPairName().MatchString(name) || !basicPassword(password) {
			return m.String()
		}
		if hashAlgos()[pyLower(user)] || sample(password) {
			return m.String()
		}
		return name + "=" + quote + user + ":***" + quote
	})
}

// basicPassword reports whether password looks like a password (>=8 runes with at least one letter, excluding versions and word tags).
func basicPassword(password string) bool {
	if hit(versionTag(), password) || wordTag().MatchString(password) {
		return false
	}
	return utf8.RuneCountInString(password) >= 8 && strings.ContainsFunc(password, unicode.IsLetter)
}

// strictURLs masks credential query parameters and full userinfo across URLs and network paths while preserving hosts and paths.
func strictURLs(text string) string {
	text = sub(strictParam(), text, func(m *regexp2.Match) string {
		if !sensitiveParam(nth(m, 2)) {
			return m.String()
		}
		return nth(m, 1) + nth(m, 2) + "=***"
	})
	return sub(strictUserinfo(), text, func(*regexp2.Match) string { return "//***:***@" })
}

// Param reports whether a URL query parameter called name carries a credential, as the strict URL pass judges it, so a caller that
// shows an address with its query can mask the value of such a parameter alone.
func Param(name string) bool {
	return sensitiveParam(name)
}

// sensitiveParam reports whether decoded and Python-case-folded parameter name matches sensitiveParams or JSON credential fields.
func sensitiveParam(name string) bool {
	decoded := unquoted(name)
	folded := cases.Fold().String(decoded)
	if params := sensitiveParams(); params[folded] || params[strings.ReplaceAll(folded, "-", "_")] {
		return true
	}
	key := strings.ReplaceAll(decoded, "-", "_")
	return hit(jsonKeyName(), key) || SecretField(valueSuffix().ReplaceAllString(key, ""))
}

// unquoted decodes '+' and '%HH' sequences up to 3 passes for nested URL encoding.
func unquoted(name string) string {
	for range 3 {
		next := unquotePlus(name)
		if next == name {
			break
		}
		name = next
	}
	return name
}

// unquotePlus performs a single pass of '+'-to-space and '%HH'-to-byte decoding.
func unquotePlus(s string) string {
	if !strings.ContainsAny(s, "+%") {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '+':
			out = append(out, ' ')
		case s[i] == '%' && i+2 < len(s):
			if b, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				out = append(out, byte(b))
				i += 2
				continue
			}
			out = append(out, s[i])
		default:
			out = append(out, s[i])
		}
	}
	return strings.ToValidUTF8(string(out), "�")
}

// form masks credential pairs in standalone single-line form bodies, ignoring surrounding whitespace.
func form(text string) string {
	trimmed := strings.TrimFunc(text, strs.Space)
	if strings.Contains(text, "\n") || !strings.Contains(text, "&") || !hit(formBody(), trimmed) {
		return text
	}
	return Query(trimmed)
}

// webappLinks masks icebath-session= and /webapp/launch#ticket= credentials in browser sign-in URLs.
func webappLinks(text string) string {
	return sub(webappLink(), text, func(m *regexp2.Match) string { return nth(m, 1) + "***" })
}
