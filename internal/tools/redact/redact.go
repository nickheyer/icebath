// Package redact masks secrets in text a tool hands the model, a log keeps or a chat shows: the values held for a profile (those the vault
// filled, those its secret sources applied), private keys, tokens with a known vendor prefix or one its registrants add, JWTs, credentials
// in addresses, headers, command line flags, connection strings and form bodies, and in text that holds secrets, such as a .env read or an
// environment dump, the values of assignments whose names say they are secret
package redact

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Mode of one masking pass: what the text is and how hard it is masked
type Mode struct {
	// A boundary that never hands back a raw secret, such as a persisted failure or a status display: the profile's switch is ignored,
	// and NAME=user:pass pairs and //user:pass@ paths are masked too
	Force bool
	// Known source code: the assignment passes are skipped, so MAX_TOKENS=100 and fixture values stay as written
	Code bool
	// File content handed to the model: tokens and assignments get a mark that keeps nothing of them, so no masked value reads like a
	// cut key an agent could write back. Reads as Code unless Secret
	Read bool
	// The source holds secrets, such as a .env, a shell startup file or a credential store: its store lines are masked and the assignment
	// passes run whatever Code and Read say
	Secret bool
	// Credential parameters of addresses and their whole user info masked too, for text nobody follows a link of
	URLs bool
	// Phone numbers kept as written
	Phones bool
	// The profile turned redaction off: only the values held for it are masked, unless Force
	Off bool
}

// Text with its secrets masked for the profile: every value held for it first, whatever its switch says, then every credential shape
// unless the switch is off and the mode does not force it. An empty profile scrubs the values held for every profile, as a text that
// belongs to none, such as a record of icebath server, needs
func Text(profile, text string, m Mode) string {
	if text == "" {
		return text
	}
	if profile == "" {
		text = FilledAny(text)
	} else {
		text = Filled(profile, text)
	}
	if m.Off && !m.Force {
		return text
	}
	return Shapes(text, m)
}

// Text with every credential shape masked, the pattern passes alone: no held values and no switch, so a classifier never reads what
// another profile holds. Key blocks go first, as a body line holding a token prefix masked by the prefix pass would end the run of a
// partial key and leave the lines past it visible; flags and connection string keys run in every mode, their shape being unambiguous
func Shapes(text string, m Mode) string {
	if text == "" {
		return text
	}
	code := (m.Code || m.Read) && !m.Secret
	with := Ends
	if m.Read {
		with = nonreusable
	}
	text = keyBlocks(text)
	text = prefixPass(text, with)
	if strings.Contains(text, ".") {
		text = sub(zhipu, text, func(found *regexp2.Match) string { return with(nth(found, 1)) })
		text = discord(text, with)
	}
	var processKeys [][2]int
	if m.Secret {
		// Store lines go before the assignment passes, which would mask only the first word of password=a b
		text = storeLines(text, with)
		processKeys = awsProcessKeys(text)
	}
	if !code {
		if len(processKeys) == 0 {
			text = assignments(text, m.Read)
		} else {
			// The credential_process = key of an AWS store stays readable, its command still going through every other pass
			text = outside(text, processKeys, func(part string) string { return assignments(part, m.Read) })
		}
	}
	text = cliSecrets(text, with)
	text = labelledFields(text, with)
	if m.Force && strings.Contains(text, "=") {
		text = basicPairs(text)
	}
	text = authorization(text, Ends)
	if strings.Contains(text, ":") {
		text = headerValues(text)
		text = telegramTokens(text)
	}
	if strings.Contains(text, "://") {
		text = urlCredentials(text, code, m.Read)
	}
	if m.Force && strings.Contains(text, "//") {
		text = networkPaths(text)
	}
	if hit(kvGate, text) {
		text = kvStrings(text, code)
	}
	if strings.Contains(text, "eyJ") {
		text = jwt.ReplaceAllStringFunc(text, Ends)
	}
	if strings.Contains(text, "icebath-session=") || strings.Contains(text, "/webapp/launch#") {
		text = webappLinks(text)
	}
	if m.URLs {
		text = strictURLs(text)
	}
	if strings.Contains(text, "&") && strings.Contains(text, "=") {
		text = form(text)
	}
	if strings.Contains(text, "+") && !m.Phones {
		text = phones(text)
	}
	return text
}

// Whether the text holds a credential the patterns know standing on its own: what the masking whatever a profile says changes, such as a
// token with the prefix of a vendor, a JWT, a private key, a password in an address or an assignment, or what a pattern registrants added
// masks, as those join the prefix matcher. What is only personal, such as a phone number, holds none, and neither does a reference to a
// variable
func Holds(text string) bool {
	return Shapes(text, Mode{Force: true, Phones: true}) != text
}

// Text of a file the model reads with its secrets masked by a mark that keeps nothing of them. A file that holds secrets, such as a .env,
// also has its store lines and the values of its secret named assignments masked; any other is read as code. The values held for a
// profile are scrubbed from every tool result apart from this
func File(text string, secret bool) string {
	return Shapes(text, Mode{Read: true, Secret: secret})
}

var (
	// A Zhipu key, 32 lower case hex characters, a dot and sixteen letters and digits or more, standing apart from any file name it could
	// be part of
	zhipu = regexp2.MustCompile(`(?<![A-Za-z0-9_.-])([0-9a-f]{32}\.[A-Za-z0-9]{16,})(?![A-Za-z0-9_.-])`, regexp2.None)
	// A Telegram bot token, [bot]<id>:<secret>. It starts at an identifier boundary or right after an escape spelling or a colour code,
	// raw or escaped, which stays as written; never inside a run of digits, so a long one costs one try
	telegram = regexp2.MustCompile(`(?<boundary>\\[nrtbfv]|\\x[0-9a-fA-F]{2}|\\u[0-9a-fA-F]{4}|\\U[0-9a-fA-F]{8}|%[0-9a-fA-F]{2}`+
		`|(?<csi>(?:\x1b|\\x1b|\\u001[bB]|\\033)\[[0-?]*[ -/]*[@-~])|(?<![A-Za-z_\d]))(?<bot>bot)?(?<id>\d{8,}):(?<body>[-A-Za-z0-9_]{30,})`,
		regexp2.ExplicitCapture)
	// A JSON web token in one, two or three parts
	jwt = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}(?:\.[A-Za-z0-9_=-]{4,}){0,2}`)
	// An E.164 phone number. A plus glued to a word or a dot is a version suffix, python-3.14.7+20260901, and a letter after it makes it
	// an identifier
	phone = regexp2.MustCompile(`(?<![0-9A-Za-z_.])(\+[1-9]\d{6,14})(?![A-Za-z0-9])`, regexp2.None)
	// Characters a displayed secret loses: controls, C1 controls, zero width and direction marks
	displayControls = regexp.MustCompile(`[\x00-\x1f\x7f\x{80}-\x{9f}\x{200b}-\x{200f}\x{202a}-\x{202e}\x{2060}-\x{2064}]`)
)

// Telegram bot tokens masked to their id, the boundary before them kept. An escape spelling that reads as a letter, _ or a digit is part
// of an identifier, so the digits after it are no id
func telegramTokens(text string) string {
	return sub(telegram, text, func(m *regexp2.Match) string {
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

// Phone numbers masked but for their first and last two digits, or four of a longer one
func phones(text string) string {
	return sub(phone, text, func(m *regexp2.Match) string {
		number := []rune(nth(m, 1))
		keep := 4
		if len(number) <= 8 {
			keep = 2
		}
		return string(number[:keep]) + "****" + string(number[len(number)-keep:])
	})
}

// Secret shown by its first six and last four characters, or as *** when it is shorter than eighteen or empty, as a log keeps a token
func Ends(value string) string {
	if value == "" {
		return "***"
	}
	return Display(value, 6, 4, 18, "***", "")
}

// Secret shown by its first and last four characters, or as *** when it is shorter than twelve, as a setting holding one shows it
func Short(value string) string {
	return Display(value, 4, 4, 12, "***", "")
}

// Secret shown by its first head and last tail characters once every control and invisible character is taken out, so a display never
// carries a line break or a hidden byte; short when it is shorter than floor, empty when nothing is left of it
func Display(value string, head, tail, floor int, short, empty string) string {
	if value != "" {
		value = displayControls.ReplaceAllString(value, "")
	}
	if value == "" {
		return empty
	}
	if utf8.RuneCountInString(value) < floor {
		return short
	}
	return strs.Head(value, head) + "..." + strs.Tail(value, tail)
}

// Mark that keeps only the vendor prefix of a token, nothing of it that could be used: no one can take it for a cut key and write it back
// as one
func nonreusable(value string) string {
	if value != "" {
		if label := inForce().label(value); label != "" {
			return "«redacted:" + label + "…»"
		}
	}
	return "«redacted-secret»"
}

// Python's \s and \S as classes of the patterns: what str.isspace counts, the file, group, record and unit separators included
const (
	blank    = `[` + strs.SpaceClass + `]`
	notBlank = `[^` + strs.SpaceClass + `]`
)

// Text in lower case as Python's str.lower writes it: as strings.ToLower does, but the dotted capital I becomes an i and a combining dot
// above rather than a bare i, so a name holding one never reads as the ASCII name it looks like
func pyLower(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, string(rune(0x130)), "i"+string(rune(0x307))))
}

// Whether the pattern matches anywhere in the text
func hit(re *regexp2.Regexp, text string) bool {
	ok, err := re.MatchString(text)
	return err == nil && ok
}

// Text of the numbered group of a match, empty when the group took no part in it
func nth(m *regexp2.Match, i int) string {
	if g := m.GroupByNumber(i); g != nil && len(g.Captures) > 0 {
		return g.String()
	}
	return ""
}

// Text of the named group of a match, empty when the group took no part in it
func named(m *regexp2.Match, name string) string {
	if g := m.GroupByName(name); g != nil && len(g.Captures) > 0 {
		return g.String()
	}
	return ""
}

// Byte offsets in the matched text where a group starts and ends, -1 for both when it took no part
func reach(g *regexp2.Group) (int, int) {
	if g == nil || len(g.Captures) == 0 {
		return -1, -1
	}
	start, length := g.ByteRange()
	return start, start + length
}
