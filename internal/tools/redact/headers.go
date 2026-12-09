package redact

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Credentials HTTP headers carry: Authorization and Proxy-Authorization with their scheme word kept, the API key headers, and Cookie and
// Set-Cookie, in raw header lines, curl -H and --header arguments quoted, unquoted or continued over lines, text in the middle of a log
// line, and JSON request dumps. A value that only names where its credential lives, such as $TOKEN, ${VAR}, $(gh auth token),
// {{ secrets.KEY }} or <token>, stays readable, so the command an agent copies back still works.

// Names of the headers whose whole value is a credential with no scheme word before it, in lower case. A value of one with no vendor
// prefix would otherwise leak from every curl command a tool echoes
var SecretHeaders = []string{"x-api-key", "x-goog-api-key", "api-key", "apikey", "x-api-token", "x-auth-token", "x-access-token"}

// The names of SecretHeaders as one alternation
var secretHeaderNames = func() string {
	names := make([]string, len(SecretHeaders))
	for i, name := range SecretHeaders {
		names[i] = regexp2.Escape(name)
	}
	return "(?:" + strings.Join(names, "|") + ")"
}()

const (
	// A scheme word with no token after it, as in "authorization: bearer " or (Authorization: Basic), which is no credential
	authScheme = "(?:bearer|basic|bot|token|digest|negotiate|ntlm|oauth)(?=[`)\\],.;:!?]*(?:[" + strs.SpaceClass + "\"']|$))"
	// The curl argument a header follows: -H with blanks, line continuations or = after it, or --header with at least one of them
	curlArg = `(?:^|[ \t])(?:-H(?:(?:[ \t]|\\\r?\n)*|=)|--header(?:(?:[ \t]|\\\r?\n)+|=))`
	// A character of a cookie name, as RFC 6265 allows them
	cookieName = "[!#$%&'*+\\-.^_`|~0-9A-Za-z]"
	// One name=value pair of a cookie header in the middle of a line: a double quoted value, or a run that a blank, a ; or a quote ends.
	// An apostrophe is part of the value unless it closes a shell word
	cookiePair = cookieName + `+=(?:"[^"\r\n]*"|(?:[^` + strs.SpaceClass + ";\\\\\"'`]|'(?![" + strs.SpaceClass + "'\"`;&|<>()]|$))*)"
)

var (
	// Authorization or Proxy-Authorization, the scheme word kept, the credential stopping before a quote so a closing quote never ends up
	// inside the mask. The scheme may open a JavaScript template literal; \s right after the colon is this pattern's own source in a file,
	// no header
	authHeader = regexp2.MustCompile(pyCase(`(?<head>(?:Proxy-)?Authorization:`+blank+`*)(?!\\s[*+?])`+
		"(?<scheme>`?[A-Za-z]["+pyWord+".+-]*"+blank+"+)?(?!"+authScheme+`)(?<value>[^"'`+strs.SpaceClass+`]+)`), regexp2.IgnoreCase)
	// Whether a text may hold an Authorization header at all, in any casing: aUtHoRiZaTiOn holds neither the lower nor the upper case run
	authGate = regexp2.MustCompile(pyCase(`uthorization`), regexp2.IgnoreCase)

	// An API key header on a line of its own, after the < or > that curl -v writes, its value running to the end of the line
	secretHeaderLine = regexp2.MustCompile(pyCase(`(?<head>^[ \t]*(?:[<>][ \t]+)?`+secretHeaderNames+`[ \t]*:[ \t]*)(?<value>[^\r\n]+)`),
		regexp2.IgnoreCase|regexp2.Multiline)
	// An API key header as a double quoted curl argument, its value honouring backslash escapes and line continuations
	secretHeaderDouble = regexp2.MustCompile(pyCase(`(?<head>`+curlArg+`")(?<name>`+secretHeaderNames+`:[ \t]*)`+
		`(?<value>(?:\\\r?\n|\\.|[^"\\\r\n])+)(?<quote>")`), regexp2.IgnoreCase)
	// An API key header as a single quoted curl argument
	secretHeaderSingle = regexp2.MustCompile(pyCase(`(?<head>`+curlArg+`')(?<name>`+secretHeaderNames+`:[ \t]*)(?<value>[^'\r\n]+)`+
		`(?<quote>')`), regexp2.IgnoreCase)
	// An API key header as an unquoted curl argument, its value stopping at a blank or a shell operator, a backslash escaping one
	// character
	secretHeaderCurl = regexp2.MustCompile(pyCase(`(?<head>`+curlArg+secretHeaderNames+`:)`+
		`(?<value>(?:\\[^\r\n]|[^ \t\r\n;&|<>()$`+"`"+`\\])+)`), regexp2.IgnoreCase|regexp2.Multiline)
	// An API key header in the middle of a line. A leading run of < ( & ; | belongs to a log value unless a separator follows it; & ; |
	// stay in the value unless a blank, the end or another separator follows (&& ls, ; next, ||true end it); a later < > ( ) ends it
	secretHeaderInline = regexp2.MustCompile(pyCase(`(?<head>`+secretHeaderNames+`[ \t]*:[ \t]*)`+
		`(?<value>(?:[<(&;|]+(?![`+strs.SpaceClass+`;&|<>()]|$))?(?:[^`+strs.SpaceClass+"\"';&|<>()`\\\\]|[;&|](?!["+strs.SpaceClass+
		`;&|<>()]|$))+)`), regexp2.IgnoreCase)
	// An API key header as a field of a JSON dump: group 1 the "name": " head, group 2 the value as JSON writes it, group 3 the closing
	// quote. The value is read escape by escape, so an escaped quote inside it is masked with the rest
	secretHeaderJSON = regexp2.MustCompile(pyCase(`("`+secretHeaderNames+`"`+blank+`*:`+blank+`*")((?:\\[^\r\n]|[^"\\\r\n])+)(")`),
		regexp2.IgnoreCase)
	// The same field with its value cut at the end of a line, masked whole so a truncated dump fails closed: group 1 the head, group 2
	// the value
	secretHeaderJSONOpen = regexp2.MustCompile(pyCase(`("`+secretHeaderNames+`"`+blank+`*:`+blank+`*")((?:\\[^\r\n]|[^"\\\r\n])*(?:\\)?)`+
		`(?=\r?\n|\z)`), regexp2.IgnoreCase|regexp2.Multiline)

	// A Cookie or Set-Cookie header on a line of its own with a name=value pair, so prose that says "the cookie:" stays
	cookieHeaderLine = regexp2.MustCompile(pyCase(`(?<head>^[ \t]*(?:[<>][ \t]+)?(?:Set-)?Cookie:[ \t]*)(?<value>`+cookieName+`+=[^\r\n]*)`),
		regexp2.IgnoreCase|regexp2.Multiline)
	// A cookie header as a double quoted curl argument
	cookieHeaderDouble = regexp2.MustCompile(pyCase(`(?<head>`+curlArg+`")(?<name>(?:Set-)?Cookie:[ \t]*)`+
		`(?<value>`+cookieName+`+=(?:\\\r?\n|\\.|[^"\\\r\n])*)(?<quote>")`), regexp2.IgnoreCase)
	// A cookie header as a single quoted curl argument
	cookieHeaderSingle = regexp2.MustCompile(pyCase(`(?<head>`+curlArg+`')(?<name>(?:Set-)?Cookie:[ \t]*)(?<value>`+cookieName+`+=[^'\r\n]*)`+
		`(?<quote>')`), regexp2.IgnoreCase)
	// A cookie header as an unquoted curl argument, which holds no blank
	cookieHeaderCurl = regexp2.MustCompile(pyCase(`(?<head>`+curlArg+`(?:Set-)?Cookie:[ \t]*)`+
		`(?<value>`+cookieName+`+=(?:\\[^\r\n]|[^ \t\r\n;&|<>()$`+"`"+`\\])*)`), regexp2.IgnoreCase|regexp2.Multiline)
	// A "Cookie" or "Set-Cookie" field of a JSON dump, groups as in secretHeaderJSON. A JSON key named so is header enough, so no
	// name=value pair is asked for
	cookieHeaderJSON = regexp2.MustCompile(pyCase(`("(?:Set-)?Cookie"`+blank+`*:`+blank+`*")((?:\\[^\r\n]|[^"\\\r\n])*)(")`),
		regexp2.IgnoreCase)
	// The same field cut at the end of a line, groups as in secretHeaderJSONOpen
	cookieHeaderJSONOpen = regexp2.MustCompile(pyCase(`("(?:Set-)?Cookie"`+blank+`*:`+blank+`*")((?:\\[^\r\n]|[^"\\\r\n])*(?:\\)?)`+
		`(?=\r?\n|\z)`), regexp2.IgnoreCase|regexp2.Multiline)
	// A cookie header in the middle of a line that the line, curl and JSON forms did not take: every name=value pair joined by ;, or for
	// Set-Cookie alone a bare token of sixteen characters or more, as Set-Cookie: header is prose
	cookieHeaderInline = regexp2.MustCompile(pyCase(`(?<head>(?<![`+pyWord+`])(?<set>Set-)?Cookie:[ \t]*)(?:`+cookiePair+`(?:;[ \t]*`+
		cookiePair+`)*|(?(set)(?>[^`+strs.SpaceClass+"\\\\\"';&|<>()$`*=]{16,})(?![^"+strs.SpaceClass+`;])|(?!)))`), regexp2.IgnoreCase)

	// A cookie=value or *_COOKIE=value assignment, never a key that only holds the word (cookie_policy=x, mycookiejar=1) nor a URL
	// parameter (?cookie=). A quoted value may go on as one shell word ('sid='\''opaque'); a bare value ends at a quote, a comma, a
	// blank, and at a ; or & that no further pair or value follows
	cookieAssign = regexp2.MustCompile(pyCase(`(?<![`+pyWord+`?&])(?<head>(?>(?:[A-Za-z0-9]+_)*)cookie`+blank+`*=(?!=)`+blank+`*)`+
		`(?:(?<q>["'])(?<quoted>(?:(?!\k<q>)[^\\\r\n]|\\.)*)\k<q>`+
		`(?<tail>(?>(?:\\.|'(?>[^'\r\n]*)'|"(?>[^"`+strs.SpaceClass+`\\,:{}\[\]]*)"|(?>[^`+strs.SpaceClass+`"'\\;&|<>(),]+))*))`+
		"|(?<bare>(?:[^"+strs.SpaceClass+"\"'`\\\\;,&|<>()]|&(?![&"+strs.SpaceClass+`]|$)|;(?=[!#$%'*+\-.^_|~0-9A-Za-z]+=))+))`),
		regexp2.IgnoreCase)

	// A value an earlier pass masked already, with what follows it: masking it again would make the pass undo its own output
	// (x-api-key: *** see docs)
	maskedValue = regexp.MustCompile(`^(?:\*{3}|«redacted(?::[^»` + strs.SpaceClass + `]*|-secret)»|\[REDACTED\])(?:[` + strs.SpaceClass +
		`]|$)`)
	// A line a curl command continues past, holding a header argument, which the next line's header belongs to
	curlContinued = regexp.MustCompile(pyCase(`(?i)(?:^|[ \t])(?:-H|--header)(?:[ \t]+|=).*\\[ \t]*$`))
	// The end of a curl header argument with nothing in it yet: what follows such an argument is the next word, the address, no value
	curlEmpty = regexp.MustCompile(pyCase(`(?i)(?:-H|--header)(?:[ \t]*|=)["']?\n?\z`))
	// A whole $VAR or ${VAR}
	wholeVarRef = regexp.MustCompile(`\A(?:` + shellVarRef + `)\z`)
)

// Text with the credential of each Authorization and Proxy-Authorization header masked with the mask given, its name and scheme word
// kept. A value that only references its credential stays; the value pattern stops at a blank, so $(gh auth token) is judged on the
// text that follows it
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

// Whether a reference starts at rune at of the decoded text and ends where a word does: at the end of the text, a blank or a quote.
// A value pattern stops inside $(cat key.txt) and <token> before the reference does. The text is decoded once for every match of a
// pass, and the reference found is judged on its own text, so a text with many headers is scanned in linear time
func referenceOpens(s *runes, at int) bool {
	m := s.find(referenceHere, at)
	if m == nil {
		return false
	}
	end := m.RuneIndex + m.RuneLength
	if end < len(s.r) && !strings.ContainsRune(" \t\r\n\"'", s.r[end]) {
		return false
	}
	// The whole text of the match reads as the match did: the same arm of the grammar is the first to take it
	return Reference(s.slice(m.RuneIndex, end))
}

// Text with the values of API key and cookie headers masked to ***: raw header lines, double and single quoted and unquoted curl
// arguments, then headers in the middle of a line, the API key headers first. The JSON forms run with the assignment passes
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
	// A raw cookie line is a credential wherever it stands, terminal output of curl -i read as code included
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

// What a header line of src becomes: its value masked to ***, unless the line goes on the -H or --header argument a curl command
// continued from the line before it, the value starts with a mark an earlier pass left, or it only references its credential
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

// What a quoted curl argument holding an API key header becomes: its value masked to *** inside the quotes, unless it only references
// its credential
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

// What an API key header in the middle of a line of src becomes: its value masked to ***, unless it ends an empty curl header argument,
// whose next word is the address and no value, or only references its credential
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

// Text with the value of each cookie=value and *_COOKIE=value assignment masked with the mask given when it is a credential. A lone
// quoted value keeps its quotes; a shell word that joins quoted and bare parts is masked as one word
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

// Whether the value of a cookie assignment is a credential. A bare cookie key is weak, so the value's shape decides as it does for
// token=: a name=value pair is a cookie payload, while getCookie(), None, $(cat jar) and chocolate are code or prose. A qualified key such
// as SESSION_COOKIE is as strong as SESSION_TOKEN and masks any literal value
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

// Whether the value of a JSON header field under key, the "name": " head, is a credential. Cookie fields follow the cookie rule; an
// API key header masks every value but a mark an earlier pass left, a variable lookup in code and a whole $VAR or ${VAR}. No path is
// kept, as /abc... is a key shape too. The key is lower cased as Python's lower() does it, which writes the dotted capital I as an i and a
// combining dot above, so a Cookie spelled with one is an API key field there
func jsonHeaderCredential(key, value string) bool {
	if strings.Contains(strings.ToLower(strings.ReplaceAll(key, string(rune(0x130)), "i"+string(rune(0x307)))), "cookie") {
		return cookieCredential(value, false)
	}
	return value != "***" && !strings.HasPrefix(value, "«redacted") && !envLookup.MatchString(value) && !wholeVarRef.MatchString(value)
}
