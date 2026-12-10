package redact

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// HTTP header credential redaction for Authorization/Proxy-Authorization (preserving scheme names),
// API key headers, and Cookie/Set-Cookie headers across raw lines, curl arguments, inline logs, and JSON dumps.
// Reference-only values ($TOKEN, ${VAR}, $(gh auth token), {{ secrets.KEY }}, <token>) are preserved.

// SecretHeaders lists lowercase header names where the entire value is a credential without a scheme prefix.
var SecretHeaders = []string{"x-api-key", "x-goog-api-key", "api-key", "apikey", "x-api-token", "x-auth-token", "x-access-token"}

// Regex alternation joining all SecretHeaders names.
var secretHeaderNames = func() string {
	names := make([]string, len(SecretHeaders))
	for i, name := range SecretHeaders {
		names[i] = regexp2.Escape(name)
	}
	return "(?:" + strings.Join(names, "|") + ")"
}()

const (
	// Scheme name with no following token (e.g., "authorization: bearer "), which is not a credential.
	authScheme = "(?:bearer|basic|bot|token|digest|negotiate|ntlm|oauth)(?=[`)\\],.;:!?]*(?:[" + strs.SpaceClass + "\"']|$))"
	// Preceding curl header flag (-H or --header) with whitespace, line continuations, or '='.
	curlArg = `(?:^|[ \t])(?:-H(?:(?:[ \t]|\\\r?\n)*|=)|--header(?:(?:[ \t]|\\\r?\n)+|=))`
	// Valid RFC 6265 cookie-name character.
	cookieName = "[!#$%&'*+\\-.^_`|~0-9A-Za-z]"
	// Single name=value pair in an inline cookie header (stops at whitespace, ';', or closing shell quotes).
	cookiePair = cookieName + `+=(?:"[^"\r\n]*"|(?:[^` + strs.SpaceClass + ";\\\\\"'`]|'(?![" + strs.SpaceClass + "'\"`;&|<>()]|$))*)"
)

var (
	// Authorization or Proxy-Authorization header (preserves scheme and excludes trailing quotes and regex source like "\s+").
	authHeader = regexp2.MustCompile(pyCase(`(?<head>(?:Proxy-)?Authorization:`+blank+`*)(?!\\s[*+?])`+
		"(?<scheme>`?[A-Za-z]["+pyWord+".+-]*"+blank+"+)?(?!"+authScheme+`)(?<value>[^"'`+strs.SpaceClass+`]+)`), regexp2.IgnoreCase)
	// Case-insensitive gate regex for Authorization/Proxy-Authorization headers (including mixed-case variants).
	authGate = regexp2.MustCompile(pyCase(`uthorization`), regexp2.IgnoreCase)

	// Line-anchored API key header (with optional curl -v "<" or ">" prefix).
	secretHeaderLine = regexp2.MustCompile(pyCase(`(?<head>^[ \t]*(?:[<>][ \t]+)?`+secretHeaderNames+`[ \t]*:[ \t]*)(?<value>[^\r\n]+)`),
		regexp2.IgnoreCase|regexp2.Multiline)
	// Double-quoted curl API key header argument, supporting backslash escapes and line continuations.
	secretHeaderDouble = regexp2.MustCompile(pyCase(`(?<head>`+curlArg+`")(?<name>`+secretHeaderNames+`:[ \t]*)`+
		`(?<value>(?:\\\r?\n|\\.|[^"\\\r\n])+)(?<quote>")`), regexp2.IgnoreCase)
	// Single-quoted curl API key header argument.
	secretHeaderSingle = regexp2.MustCompile(pyCase(`(?<head>`+curlArg+`')(?<name>`+secretHeaderNames+`:[ \t]*)(?<value>[^'\r\n]+)`+
		`(?<quote>')`), regexp2.IgnoreCase)
	// Unquoted curl API key header argument, stopping at whitespace or shell operators.
	secretHeaderCurl = regexp2.MustCompile(pyCase(`(?<head>`+curlArg+secretHeaderNames+`:)`+
		`(?<value>(?:\\[^\r\n]|[^ \t\r\n;&|<>()$`+"`"+`\\])+)`), regexp2.IgnoreCase|regexp2.Multiline)
	// Inline API key header inside a log line, stopping before shell operators or delimiters.
	secretHeaderInline = regexp2.MustCompile(pyCase(`(?<head>`+secretHeaderNames+`[ \t]*:[ \t]*)`+
		`(?<value>(?:[<(&;|]+(?![`+strs.SpaceClass+`;&|<>()]|$))?(?:[^`+strs.SpaceClass+"\"';&|<>()`\\\\]|[;&|](?!["+strs.SpaceClass+
		`;&|<>()]|$))+)`), regexp2.IgnoreCase)
	// JSON API key header field ("name": "value"), where groups 1-3 capture prefix, escaped value, and closing quote.
	secretHeaderJSON = regexp2.MustCompile(pyCase(`("`+secretHeaderNames+`"`+blank+`*:`+blank+`*")((?:\\[^\r\n]|[^"\\\r\n])+)(")`),
		regexp2.IgnoreCase)
	// Truncated JSON API key header field ending at line end, failing closed.
	secretHeaderJSONOpen = regexp2.MustCompile(pyCase(`("`+secretHeaderNames+`"`+blank+`*:`+blank+`*")((?:\\[^\r\n]|[^"\\\r\n])*(?:\\)?)`+
		`(?=\r?\n|\z)`), regexp2.IgnoreCase|regexp2.Multiline)

	// Line-anchored Cookie or Set-Cookie header requiring at least one name=value pair to exclude prose.
	cookieHeaderLine = regexp2.MustCompile(pyCase(`(?<head>^[ \t]*(?:[<>][ \t]+)?(?:Set-)?Cookie:[ \t]*)(?<value>`+cookieName+`+=[^\r\n]*)`),
		regexp2.IgnoreCase|regexp2.Multiline)
	// Double-quoted curl Cookie or Set-Cookie header argument.
	cookieHeaderDouble = regexp2.MustCompile(pyCase(`(?<head>`+curlArg+`")(?<name>(?:Set-)?Cookie:[ \t]*)`+
		`(?<value>`+cookieName+`+=(?:\\\r?\n|\\.|[^"\\\r\n])*)(?<quote>")`), regexp2.IgnoreCase)
	// Single-quoted curl Cookie or Set-Cookie header argument.
	cookieHeaderSingle = regexp2.MustCompile(pyCase(`(?<head>`+curlArg+`')(?<name>(?:Set-)?Cookie:[ \t]*)(?<value>`+cookieName+`+=[^'\r\n]*)`+
		`(?<quote>')`), regexp2.IgnoreCase)
	// Unquoted curl Cookie or Set-Cookie header argument.
	cookieHeaderCurl = regexp2.MustCompile(pyCase(`(?<head>`+curlArg+`(?:Set-)?Cookie:[ \t]*)`+
		`(?<value>`+cookieName+`+=(?:\\[^\r\n]|[^ \t\r\n;&|<>()$`+"`"+`\\])*)`), regexp2.IgnoreCase|regexp2.Multiline)
	// JSON "Cookie" or "Set-Cookie" header field (matches secretHeaderJSON group layout).
	cookieHeaderJSON = regexp2.MustCompile(pyCase(`("(?:Set-)?Cookie"`+blank+`*:`+blank+`*")((?:\\[^\r\n]|[^"\\\r\n])*)(")`),
		regexp2.IgnoreCase)
	// Truncated JSON Cookie/Set-Cookie field ending at line end (matches secretHeaderJSONOpen group layout).
	cookieHeaderJSONOpen = regexp2.MustCompile(pyCase(`("(?:Set-)?Cookie"`+blank+`*:`+blank+`*")((?:\\[^\r\n]|[^"\\\r\n])*(?:\\)?)`+
		`(?=\r?\n|\z)`), regexp2.IgnoreCase|regexp2.Multiline)
	// Inline Cookie/Set-Cookie header in the middle of a line (semicolon-joined pairs, or >=16-char token for Set-Cookie).
	cookieHeaderInline = regexp2.MustCompile(pyCase(`(?<head>(?<![`+pyWord+`])(?<set>Set-)?Cookie:[ \t]*)(?:`+cookiePair+`(?:;[ \t]*`+
		cookiePair+`)*|(?(set)(?>[^`+strs.SpaceClass+"\\\\\"';&|<>()$`*=]{16,})(?![^"+strs.SpaceClass+`;])|(?!)))`), regexp2.IgnoreCase)

	// cookie=value or *_COOKIE=value assignment (excludes substring keys like cookie_policy= and query params like ?cookie=).
	// Supports composite shell-word quoting ('sid='\''opaque') and stops bare values at delimiters.
	cookieAssign = regexp2.MustCompile(pyCase(`(?<![`+pyWord+`?&])(?<head>(?>(?:[A-Za-z0-9]+_)*)cookie`+blank+`*=(?!=)`+blank+`*)`+
		`(?:(?<q>["'])(?<quoted>(?:(?!\k<q>)[^\\\r\n]|\\.)*)\k<q>`+
		`(?<tail>(?>(?:\\.|'(?>[^'\r\n]*)'|"(?>[^"`+strs.SpaceClass+`\\,:{}\[\]]*)"|(?>[^`+strs.SpaceClass+`"'\\;&|<>(),]+))*))`+
		"|(?<bare>(?:[^"+strs.SpaceClass+"\"'`\\\\;,&|<>()]|&(?![&"+strs.SpaceClass+`]|$)|;(?=[!#$%'*+\-.^_|~0-9A-Za-z]+=))+))`),
		regexp2.IgnoreCase)

	// Prior redaction marker preventing double-masking (e.g., "x-api-key: *** see docs").
	maskedValue = regexp.MustCompile(`^(?:\*{3}|«redacted(?::[^»` + strs.SpaceClass + `]*|-secret)»|\[REDACTED\])(?:[` + strs.SpaceClass +
		`]|$)`)
	// Previous line ending with a backslash continuation for a curl -H/--header flag.
	curlContinued = regexp.MustCompile(pyCase(`(?i)(?:^|[ \t])(?:-H|--header)(?:[ \t]+|=).*\\[ \t]*$`))
	// Trailing empty curl -H/--header argument where the next word is a URL rather than a header value.
	curlEmpty = regexp.MustCompile(pyCase(`(?i)(?:-H|--header)(?:[ \t]*|=)["']?\n?\z`))
	// Exact $VAR or ${VAR} reference.
	wholeVarRef = regexp.MustCompile(`\A(?:` + shellVarRef + `)\z`)
)

// authorization masks credentials in Authorization and Proxy-Authorization headers while preserving scheme names and references.
func authorization(text string, with func(string) string) string {
	if !hit(authGate, text) {
		return text
	}
	var s *runes
	src := text
	return sub(authHeader, text, func(m *regexp2.Match) string {
		value, _, _ := group(m, "value")
		if Reference(value) {
			return m.String()
		}
		if strings.HasPrefix(value, "$(") {
			if s == nil {
				s = textRunes(src)
			}
			if referenceOpens(s, m.GroupByName("value").RuneIndex) {
				return m.String()
			}
		}
		head, _, _ := group(m, "head")
		scheme, _, _ := group(m, "scheme")
		return head + scheme + with(value)
	})
}

// referenceOpens reports whether a reference expression starting at rune at extends cleanly to end of text, whitespace, or a quote.
// Uses pre-decoded runes s so multi-header inputs scan in linear time.
func referenceOpens(s *runes, at int) bool {
	m := s.find(referenceHere, at)
	if m == nil {
		return false
	}
	end := m.RuneIndex + m.RuneLength
	if end < len(s.r) && !strings.ContainsRune(" \t\r\n\"'", s.r[end]) {
		return false
	}
	// Re-check the full matched slice with Reference to pick the earliest matching grammar branch.
	return Reference(s.slice(m.RuneIndex, end))
}

// headerValues masks API key and cookie headers across raw lines, curl arguments, and inline headers.
func headerValues(text string) string {
	text = sub(secretHeaderLine, text, headerLine(text))
	text = sub(secretHeaderDouble, text, quotedHeader)
	text = sub(secretHeaderSingle, text, quotedHeader)
	text = sub(secretHeaderCurl, text, func(m *regexp2.Match) string {
		if value, _, _ := group(m, "value"); Reference(value) {
			return m.String()
		}
		head, _, _ := group(m, "head")
		return head + "***"
	})
	text = sub(secretHeaderInline, text, inlineHeader(text))
	// Mask raw Cookie lines even in code mode (e.g., curl -i output).
	text = sub(cookieHeaderLine, text, headerLine(text))
	for _, re := range []*regexp2.Regexp{cookieHeaderDouble, cookieHeaderSingle} {
		text = sub(re, text, func(m *regexp2.Match) string {
			head, _, _ := group(m, "head")
			name, _, _ := group(m, "name")
			quote, _, _ := group(m, "quote")
			return head + name + "***" + quote
		})
	}
	for _, re := range []*regexp2.Regexp{cookieHeaderCurl, cookieHeaderInline} {
		text = sub(re, text, func(m *regexp2.Match) string {
			head, _, _ := group(m, "head")
			return head + "***"
		})
	}
	return text
}

// headerLine returns a replacement callback for line-anchored headers, skipping curl continuations, prior masks, and references.
func headerLine(src string) func(m *regexp2.Match) string {
	return func(m *regexp2.Match) string {
		start, _ := m.ByteRange()
		if lineStart := strings.LastIndexByte(src[:start], '\n') + 1; lineStart > 0 {
			previous := src[strings.LastIndexByte(src[:lineStart-1], '\n')+1 : lineStart-1]
			previous = strings.TrimRight(previous, "\r")
			if strings.HasSuffix(strings.TrimRightFunc(previous, strs.Space), `\`) && curlContinued.MatchString(previous) {
				return m.String()
			}
		}
		value, _, _ := group(m, "value")
		if maskedValue.MatchString(value) || Reference(value) {
			return m.String()
		}
		head, _, _ := group(m, "head")
		return head + "***"
	}
}

// quotedHeader masks a quoted curl API key header argument unless the value is a reference.
func quotedHeader(m *regexp2.Match) string {
	value, _, _ := group(m, "value")
	if Reference(value) {
		return m.String()
	}
	head, _, _ := group(m, "head")
	name, _, _ := group(m, "name")
	quote, _, _ := group(m, "quote")
	return head + name + "***" + quote
}

// inlineHeader returns a replacement callback for inline API key headers, skipping empty curl flags and credential references.
func inlineHeader(src string) func(m *regexp2.Match) string {
	var s *runes
	return func(m *regexp2.Match) string {
		start, _ := m.ByteRange()
		from := start
		for n := 0; n < 32 && from > 0; n++ {
			_, size := utf8.DecodeLastRuneInString(src[:from])
			from -= size
		}
		if curlEmpty.MatchString(src[from:start]) {
			return m.String()
		}
		if value, _, _ := group(m, "value"); Reference(value) {
			return m.String()
		}
		if s == nil {
			s = textRunes(src)
		}
		if referenceOpens(s, m.GroupByName("value").RuneIndex) {
			return m.String()
		}
		head, _, _ := group(m, "head")
		return head + "***"
	}
}

// cookieAssignments masks cookie=value and *_COOKIE=value assignments while preserving quotes on standalone quoted values.
func cookieAssignments(text string, with func(string) string) string {
	src := text
	return sub(cookieAssign, text, func(m *regexp2.Match) string {
		start, length := m.ByteRange()
		head, _, headEnd := group(m, "head")
		quote, quoteStart, _ := group(m, "q")
		tail, _, _ := group(m, "tail")
		joined := quoteStart < 0 || tail != ""
		value := src[headEnd : start+length]
		if !joined {
			_, valueStart, valueEnd := group(m, "quoted")
			value = src[valueStart:valueEnd]
		}
		if !cookieCredential(value, strings.Contains(head, "_")) {
			return m.String()
		}
		if joined {
			quote = ""
		}
		return head + quote + with(value) + quote
	})
}

// cookieCredential reports whether a cookie assignment value is a credential.
// Unqualified "cookie" requires a name=value pair or opaque token shape, whereas qualified names like SESSION_COOKIE always mask literals.
func cookieCredential(value string, qualified bool) bool {
	if strings.HasPrefix(value, "«redacted") {
		return false
	}
	key := "cookie"
	if qualified {
		key = "session_token"
	}
	return strings.Contains(value, "=") && !strings.HasPrefix(value, "$") || secretAssignment(key, value, false)
}

// jsonHeaderCredential reports whether a JSON header field value is a credential.
// Cookie keys follow cookieCredential, and API key headers mask literals (including paths) while preserving markers and lookups.
// Uses Python lower() semantics for Turkish dotted capital I (U+0130 -> "i\u0307").
func jsonHeaderCredential(key, value string) bool {
	if strings.Contains(strings.ToLower(strings.ReplaceAll(key, string(rune(0x130)), "i"+string(rune(0x307)))), "cookie") {
		return cookieCredential(value, false)
	}
	return value != "***" && !strings.HasPrefix(value, "«redacted") && !envLookup.MatchString(value) && !wholeVarRef.MatchString(value)
}
