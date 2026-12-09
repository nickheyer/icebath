package redact

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"golang.org/x/text/cases"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What follows the host of a webhook address before its path: a trailing dot and a port reach the same host
const webhookHostEnd = `\.?(?::\d+)?/`

// Algorithm names a NAME=algorithm:digest label starts with, which is no user and password pair
var hashAlgos = map[string]bool{"md5": true, "sha1": true, "sha224": true, "sha256": true, "sha384": true, "sha512": true, "sha3-224": true,
	"sha3-256": true, "sha3-384": true, "sha3-512": true, "blake2b": true, "blake2s": true, "ripemd160": true, "crc32": true, "crc32c": true}

var (
	// scheme://user:PASSWORD@host of a database, the user maybe empty; the password stops at a blank, an @, or a : that starts another
	// scheme, so it never runs into a later address
	dbConnection = regexp2.MustCompile(pyCase(`((?:postgres(?:ql)?|mysql|mongodb(?:\+srv)?|rediss?|amqps?)://(?>[^:`+strs.SpaceClass+`]*):)`+
		`((?>(?:(?>[^@:`+strs.SpaceClass+`]+)|:(?!//))+))(@)`), regexp2.IgnoreCase)
	// scheme://TOKEN@host: one opaque credential in the user info with no colon, never a quote, eight characters or more
	urlBareToken = regexp2.MustCompile(pyCase(`((?:https?|wss?|git|ssh|ftp|ftps|sftp)://)([^:@/"`+strs.SpaceClass+`]{8,})(@`+notBlank+`+)`),
		regexp2.IgnoreCase)
	// Incoming webhook addresses, whose secret segment is the credential: Slack workflow, service and trigger hooks, Discord webhooks,
	// Office 365 connectors and Teams workflows up to their sig parameter. Every repeat of the last is capped, as it is tried at each address
	webhookURL = regexp2.MustCompile(pyCase(`(https?://hooks\.slack(?:-gov)?\.com`+webhookHostEnd+`workflows/[A-Z0-9]+/[A-Z0-9]+/\d+/)([A-Za-z0-9]{8,})`+
		`|(https?://hooks\.slack(?:-gov)?\.com`+webhookHostEnd+`(?:services|workflows|triggers)/[A-Z0-9]+/[A-Z0-9]+/)(?!\d+/)([A-Za-z0-9]{8,})`+
		`|(https?://(?:canary\.|ptb\.|www\.)?discord(?:app)?\.com`+webhookHostEnd+`api/(?:v\d+/)?webhooks/\d+/)([`+pyWord+`-]{8,})`+
		`|(https?://[A-Za-z0-9.-]*\.?(?:webhook\.office\.com`+webhookHostEnd+`webhookb2|outlook\.office\.com`+webhookHostEnd+`webhook)/)`+
		`([`+pyWord+`@/%+=-]{8,})`+
		`|(https?://[A-Za-z0-9.-]+\.(?:logic\.azure\.com|api\.powerplatform\.com)`+webhookHostEnd+
		`(?:[^?#"'<>/`+strs.SpaceClass+`]{1,128}/){0,8}workflows/[^?#"'<>`+strs.SpaceClass+`]{1,512}?\?`+
		`(?:[^#"'<>`+strs.SpaceClass+`]{0,1024}?&)?sig=)([A-Za-z0-9_%-]{8,})`), regexp2.IgnoreCase)
	// The authority of an address with its user info, //user:pass@, stopping at the path, query or fragment and at a quote
	userinfoPair = regexp2.MustCompile(`(//)([^/?#@"`+strs.SpaceClass+`]+)@`, regexp2.None)
	// A parameter of an address, its separator and name kept apart from its value; an apostrophe followed by a token character is part of
	// the value, one followed by anything else closes a quoted address
	strictParam = regexp2.MustCompile(`([?#&;])([A-Za-z0-9_.~+%\-]+)=([^#&;"'<>`+strs.SpaceClass+`]*(?:'[A-Za-z0-9_~+%\-][^#&;"'<>`+
		strs.SpaceClass+`]*)*)`, regexp2.None)
	// The user info of an absolute or network path address, anchored on its //
	strictUserinfo = regexp2.MustCompile(`//[^/?#@"`+strs.SpaceClass+`]+@`, regexp2.None)
	// //user:pass@host with no scheme, as mount takes a share: the // starts a token and the password has eight characters or more
	networkPath = regexp2.MustCompile(`(?<![^"'=(`+"`"+`,\[`+strs.SpaceClass+`])(//)([^/?#@:"`+strs.SpaceClass+`]+):([^/?#@"`+strs.SpaceClass+`]{8,})@`,
		regexp2.None)
	// NAME=user:pass under a name that says it holds such a pair, the pair maybe quoted, ending at a delimiter
	basicPair = regexp2.MustCompile(`(?<![A-Za-z0-9_.\-])([A-Za-z][A-Za-z0-9_.\-]{0,63})=(["']?)([A-Za-z0-9._~\-]{2,})`+
		`(?::(?!//)([^'"/:@`+strs.SpaceClass+`]+))\2(?![^;,&|)\]}"'`+"`"+strs.SpaceClass+`])`, regexp2.None)
	// A version shaped tail, 24.04-noble or v1.2.3-alpine, which is never a password
	versionTag = regexp2.MustCompile(`\A[vV]?\d+(\.\d+)+`, regexp2.None)
	// Lower case words joined by dots or dashes, an image tag or a label rather than a password
	wordTag = regexp.MustCompile(`^[a-z]+(?:[.\-][a-z]+)*$`)
	// Names that say a NAME=user:pass value is a credential pair
	basicPairName = regexp.MustCompile(pyCase(`(?i)auth|basic|cred|login|proxy|userpass|userinfo`))
	// A text that is nothing but a form body, k=v&k=v
	formBody = regexp2.MustCompile(`\A[A-Za-z_][A-Za-z0-9_.-]*=[^&`+strs.SpaceClass+`]*(?:&[A-Za-z_][A-Za-z0-9_.-]*=[^&`+strs.SpaceClass+`]*)+\z`,
		regexp2.None)
	// Links that sign a browser in as the user: the credential after icebath-session= and the one use ticket of a /webapp/launch link
	webappLink = regexp2.MustCompile(`((?<![A-Za-z0-9_-])icebath-session=|/webapp/launch#(?:[^#`+strs.SpaceClass+`]*?&)?ticket=)[A-Za-z0-9_-]{20,}`,
		regexp2.None)
)

// Credentials of addresses masked: database passwords in user info and in the query, the secret of an incoming webhook, a bare token
// in user info, and the password of user:pass user info. In code, a {name} password is a template and stays; a docs sample in a password
// only address, redis://:<password>@, stays too. A file read masks a webhook secret with the mark that keeps nothing
func urlCredentials(text string, code, read bool) string {
	text = sub(dbConnection, text, func(m *regexp2.Match) string {
		head, password := nth(m, 1), nth(m, 2)
		if code && strings.HasPrefix(password, "{") && strings.HasSuffix(password, "}") {
			return m.String()
		}
		if strings.HasSuffix(head, "://:") && full(dsnPlaceholder, password) {
			return m.String()
		}
		return head + "***" + nth(m, 3)
	})
	text = dsnQueries(text)
	with := Ends
	if read {
		with = nonreusable
	}
	text = sub(webhookURL, text, func(m *regexp2.Match) string {
		for i := 1; i < 10; i += 2 {
			if prefix := nth(m, i); prefix != "" {
				return prefix + with(nth(m, i+1))
			}
		}
		return m.String()
	})
	text = sub(urlBareToken, text, func(m *regexp2.Match) string { return nth(m, 1) + Ends(nth(m, 2)) + nth(m, 3) })
	return userinfoPasswords(text)
}

// The password half of scheme://user:pass@host user info masked, the scheme, user and host kept; a template or docs sample in the
// password slot ({pw}, ${TOKEN}, password) stays as written
func userinfoPasswords(text string) string {
	return sub(userinfoPair, text, func(m *regexp2.Match) string {
		user, password, ok := strings.Cut(nth(m, 2), ":")
		if !ok || password == "" || sample(password) {
			return m.String()
		}
		return nth(m, 1) + user + ":***@"
	})
}

// The password of //user:pass@host with no scheme masked, a template or docs sample kept
func networkPaths(text string) string {
	return sub(networkPath, text, func(m *regexp2.Match) string {
		if sample(nth(m, 3)) {
			return m.String()
		}
		return nth(m, 1) + nth(m, 2) + ":***@"
	})
}

// The password of NAME=user:pass masked where the name says it holds a credential pair and the password reads like one, not an
// algorithm:digest label, a tag or a template
func basicPairs(text string) string {
	return sub(basicPair, text, func(m *regexp2.Match) string {
		name, quote, user, password := nth(m, 1), nth(m, 2), nth(m, 3), nth(m, 4)
		if password == "" || !basicPairName.MatchString(name) || !basicPassword(password) {
			return m.String()
		}
		if hashAlgos[pyLower(user)] || sample(password) {
			return m.String()
		}
		return name + "=" + quote + user + ":***" + quote
	})
}

// Whether the second half of a NAME=user:pass value reads as a password: eight characters or more holding a letter, and not a version
// or a tag of lower case words
func basicPassword(password string) bool {
	if hit(versionTag, password) || wordTag.MatchString(password) {
		return false
	}
	return utf8.RuneCountInString(password) >= 8 && strings.ContainsFunc(password, unicode.IsLetter)
}

// Credential parameters of absolute, relative and network path addresses masked, and their whole user info, their separators, public
// parameters, hosts and paths kept: for text nobody follows a link of
func strictURLs(text string) string {
	text = sub(strictParam, text, func(m *regexp2.Match) string {
		if !sensitiveParam(nth(m, 2)) {
			return m.String()
		}
		return nth(m, 1) + nth(m, 2) + "=***"
	})
	return sub(strictUserinfo, text, func(*regexp2.Match) string { return "//***:***@" })
}

// Whether a parameter name holds a credential: a name of the parameter list once decoded and case folded as Python folds it, so paßword
// is password, or one the JSON field rule masks, so both passes agree on what a secret is (accessToken, x-api-key, private_token,
// api_key_value)
func sensitiveParam(name string) bool {
	decoded := unquoted(name)
	folded := cases.Fold().String(decoded)
	if sensitiveParams[folded] || sensitiveParams[strings.ReplaceAll(folded, "-", "_")] {
		return true
	}
	key := strings.ReplaceAll(decoded, "-", "_")
	return hit(jsonKeyName, key) || SecretField(valueSuffix.ReplaceAllString(key, ""))
}

// A parameter name with its plus signs and percent escapes read, up to three times over for a name encoded more than once; an escape that
// does not read stays as written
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

// One reading of plus signs as spaces and percent escapes as bytes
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

// A text that is nothing but a form body with its credential values masked, the blanks around it taken off
func form(text string) string {
	trimmed := strings.TrimFunc(text, strs.Space)
	if strings.Contains(text, "\n") || !strings.Contains(text, "&") || !hit(formBody, trimmed) {
		return text
	}
	return Query(trimmed)
}

// The credential of a sign-in link of icebath's web app masked, the rest of the link kept
func webappLinks(text string) string {
	return sub(webappLink, text, func(m *regexp2.Match) string { return nth(m, 1) + "***" })
}
