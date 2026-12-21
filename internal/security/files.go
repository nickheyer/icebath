package security

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Reach describes non-owner permissions on a file or directory.
type Reach struct {
	// Read allows reading the file, listing the directory, or traversing into it.
	Read bool
	// Write allows modifying the file, or adding, renaming, and removing directory entries.
	Write bool
	// Who is a user-facing description of the non-owner group or accounts with access.
	Who string
}

// Open reports whether non-owners have any read or write access.
func (r Reach) Open() bool {
	return r.Read || r.Write
}

// Subject returns the capitalized Who label, defaulting to "Others".
func (r Reach) Subject() string {
	return strs.Capital(cmp.Or(r.Who, "others"))
}

// Said formats non-owner permissions as a verb phrase.
func (r Reach) Said() string {
	switch {
	case r.Read && r.Write:
		return "read and change"
	case r.Write:
		return "change"
	case r.Read:
		return "read"
	}
	return "do nothing with"
}

// Others returns non-owner permissions for path, or zero Reach if path does not exist.
func Others(path string) (Reach, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Reach{}, nil
	}
	if err != nil {
		return Reach{}, err
	}
	return others(path, info)
}

// Private restricts path to its owner (plus Administrators and SYSTEM on Windows).
func Private(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return private(path, info.IsDir())
}

// Unwritable removes write access from non-owners while preserving existing read and execute permissions.
func Unwritable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return unwritable(path, info)
}

// Owned reports whether the current user owns path.
func Owned(path string) bool {
	return owned(path)
}

// Replaceable returns the nearest ancestor directory where non-owners can add, rename, or remove entries without sticky-bit protection.
func Replaceable(path string) (string, error) {
	path, err := filepath.Abs(fsx.Resolved(path))
	if err != nil {
		return "", err
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		open, err := replaceable(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if open {
			return dir, nil
		}
		if parent := filepath.Dir(dir); parent == dir {
			return "", nil
		}
	}
}

// Swappable checks whether non-owners can modify the executable at path or replace it via a writable parent directory.
func Swappable(path, key, what string) ([]Finding, error) {
	path = fsx.Resolved(path)
	var out []Finding
	reach, err := Others(path)
	if err != nil {
		return nil, err
	}
	if reach.Write {
		out = append(out, Finding{Key: key + "file", Severity: High, Title: "Others can modify " + what,
			About: fmt.Sprintf("%s can modify %s and cause arbitrary code execution as your user on next launch.", reach.Subject(), path),
			Fix:   "Restrict write access on " + path + " to your user.", Repairs: "Removes write access on " + path + " from everyone except your user.",
			Repair: func(context.Context) (string, error) {
				if err := Unwritable(path); err != nil {
					return "", err
				}
				return "Restricted write access on " + path + " to your user.", nil
			}})
	}
	folder, err := Replaceable(path)
	if err != nil {
		return nil, err
	}
	if folder != "" {
		finding := Finding{Key: key + "folder", Severity: High, Title: "Others can replace " + what,
			About: fmt.Sprintf("Others can modify %s, which contains %s, allowing them to swap the executable and run code as your user.", folder, path),
			Fix:   "Restrict write access on " + folder + " to your user or administrators, or move the executable to a private directory."}
		if Owned(folder) {
			finding.Repairs = "Removes write access on " + folder + " from everyone except your user."
			finding.Repair = func(context.Context) (string, error) {
				if err := Unwritable(folder); err != nil {
					return "", err
				}
				return "Restricted write access on " + folder + " to your user.", nil
			}
		}
		out = append(out, finding)
	}
	return out, nil
}

// Listening reports whether address accepts connections from non-loopback interfaces.
func Listening(address string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		host = strings.TrimSpace(address)
	}
	return !httpx.Loopback(host)
}

// Cleartext reports whether address uses unencrypted http or ws on a non-loopback host.
func Cleartext(address string) bool {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "ws":
		return !httpx.Loopback(u.Hostname())
	}
	return false
}

// Shown redacts credentials, queries, fragments, and long path tokens from address
// while preserving ${NAME} references and DevTools target IDs.
func Shown(address string) string {
	return shown(address, false)
}

// shown says address as Shown does, and with queried keeps its query as unkeyed says it. The host and the path are said as written,
// not as net/url escapes them again, so a placeholder such as {token} or a letter outside ASCII keeps its spelling. Without queried, a
// path segment of an address net/url parses is masked as the owner's Shown masked one, by its length as net/url escapes it (see
// tokenless); the owner's status showed any other text whole.
func shown(address string, queried bool) string {
	// Temporarily replace ${NAME} references with unique placeholders before URL parsing and redaction.
	text, written := stood(strings.TrimSpace(address))
	var head, rest string
	if u, err := url.Parse(text); err == nil && u.Host != "" {
		// net/url found an authority right after the first "//": it ends at the path, the query or the fragment, whichever comes
		// first, and its userinfo ends at its last "@".
		before, after := text, ""
		if end := strings.IndexAny(text, "?#"); end >= 0 {
			before, after = text[:end], text[end:]
		}
		at := strings.Index(before, "//") + len("//")
		authority, path := before[at:], ""
		if slash := strings.IndexByte(authority, '/'); slash >= 0 {
			authority, path = authority[:slash], authority[slash:]
		}
		if user := strings.LastIndexByte(authority, '@'); user >= 0 {
			authority = authority[user+1:]
		}
		// The scheme alone is said as net/url says it, in lower case.
		head, rest = strings.ToLower(before[:at])+authority, path+after
	} else {
		var divided bool
		head, rest, divided = strings.Cut(text, "//")
		if divided {
			head += "//"
		} else {
			head, rest = "", text
		}
		// Prefer stripping userinfo before "?"/"#" so an "@" inside a query parameter (e.g. ?email=a@b.com) does not truncate host and
		// path; fall back to the full remainder only if the password itself contained "?" or "#".
		before := rest
		if end := strings.IndexAny(rest, "?#"); end >= 0 {
			before = rest[:end]
		}
		if at := strings.LastIndexByte(before, '@'); at >= 0 {
			rest = rest[at+1:]
		} else if at := strings.LastIndexByte(rest, '@'); at >= 0 {
			rest = rest[at+1:]
		}
	}
	path, tail := rest, ""
	if end := strings.IndexAny(rest, "?#"); end >= 0 {
		path, tail = rest[:end], rest[end:]
	}
	said := written.Replace(head) + tokenless(written.Replace(path))
	if queried {
		said += unkeyed(written.Replace(tail))
	}
	return redact.Text("", said, redact.Mode{Force: true})
}

// stood returns text with each ${NAME} reference replaced by a word text does not hold, and the replacer that writes the references
// back, so text can be parsed and cut where a reference stands for any part of it.
func stood(text string) (string, *strings.Replacer) {
	parts := pieces(text)
	marker := "zq"
	for strings.Contains(strings.ToLower(text), marker) {
		marker += "q"
	}
	var placed strings.Builder
	var back []string
	for i, part := range parts {
		if i%2 == 0 {
			placed.WriteString(part)
			continue
		}
		stand := marker + strconv.Itoa(i/2) + marker
		placed.WriteString(stand)
		back = append(back, stand, part)
	}
	return placed.String(), strings.NewReplacer(back...)
}

// unkeyed says tail, the query and fragment of an address (its text from the first "?" or "#"), as a person may be shown it: the
// query as written but for the value of each parameter whose name names a credential (redact.Param), which is masked unless it is
// only ${NAME} references, which name a secret without holding it, and without the fragment. A query is sent to the server the
// address names and changes what it answers (an API version, a format, a channel), so a person needs to see it; a fragment never
// leaves the browser, so the program never uses one, and it is where a shared link keeps its key.
func unkeyed(tail string) string {
	if end := strings.IndexByte(tail, '#'); end >= 0 {
		tail = tail[:end]
	}
	text, written := stood(tail)
	var said strings.Builder
	for text != "" {
		// Each parameter begins at the "?" or at an "&" or ";", as redact reads one.
		next := len(text)
		if end := strings.IndexAny(text[1:], "?&;"); end >= 0 {
			next = end + 1
		}
		said.WriteString(text[:1])
		pair := text[1:next]
		// A parameter without an "=" or with an empty value has nothing to mask. A name is judged with each reference in it standing for a
		// word, which redact judges as it judges the reference: by a whole known name or a credential word after a word's start.
		if name, _, valued := strings.Cut(pair, "="); valued && redact.Param(name) {
			// The value of a credential runs on over a "?", as redact reads it, to the next "&" or ";", or to where ending ends it, so
			// none of it is shown as a parameter of its own; what follows it is read on as the rest of the query.
			value := text[1+len(name)+1:]
			if end := strings.IndexAny(value, "&;"); end >= 0 {
				value = value[:end]
			}
			value = value[:ending(value)]
			next = 1 + len(name) + 1 + len(value)
			if pair = text[1:next]; !referenced(written.Replace(value)) {
				pair = name + "=***"
			}
		}
		said.WriteString(written.Replace(pair))
		text = text[next:]
	}
	return said.String()
}

// ending returns where value, the text of a parameter from its "=" to its next "&" or ";", ends as redact reads a parameter's value,
// so all of a credential is masked and nothing after the address it ends is: at a space, a double quote or an angle bracket, which end
// an address inside a longer text, or at an apostrophe that no letter, digit or one of "_~+%-" follows, as one that does stays inside
// the value.
func ending(value string) int {
	for i, r := range value {
		switch {
		case r == '"' || r == '<' || r == '>' || unicode.IsSpace(r):
			return i
		case r == '\'' && (i+1 == len(value) || !strings.ContainsRune(valueRunes, rune(value[i+1]))):
			return i
		}
	}
	return len(value)
}

// valueRunes are the characters after an apostrophe that keep it inside a parameter's value, as redact reads one.
const valueRunes = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_~+%-"

// referenced reports whether text is nothing but ${NAME} references, as an empty text is.
func referenced(text string) bool {
	for i, part := range pieces(text) {
		if i%2 == 0 && part != "" {
			return false
		}
	}
	return true
}

// Addressless returns text, the value of setting or an item of its list, as a person may be shown it, so it is said without the
// credentials it holds: an address as Shown says it, without its credentials, query or fragment, and any other text with every
// character kept but the credentials redact recognizes in it (the password of an address inside a longer text, a key or a token, a
// value a profile holds as a secret). A ${NAME} reference is kept as written. The settings status says a value this way, as the
// owner's status always said an address.
//
// Text is an address when it parses as one with a host once each ${NAME} reference stands for a plain word (a letter where the
// reference stands right before "://", as a scheme, and a number anywhere else), so a reference as the scheme, the host, the port or
// the password leaves it one; when it is a single word with a scheme right before a "://", as an address too malformed to parse can
// still carry a password; and when it is a single word that begins with a reference standing for an address's scheme and host and
// goes on to a query or a fragment, which is said without them, unless setting holds paths, as ${HOME}/logs/app-?.log is a path. A
// pattern is never an address: text that holds what only a pattern holds (see patterned) keeps its quantifiers, groups, anchors and
// any userinfo it matches, which an address would lose as a query, a fragment or credentials, and only a password or key redact
// recognizes in it is masked, unless the text is an address all the same (see keyed). All of the text of a setting that holds addresses
// (each prefix it allows names a scheme) is one address.
func Addressless(setting config.Setting, text string) string {
	return addressless(text, false, setting.Path != nil, addressed(setting, text))
}

// Keyless returns text, the value of setting or an item of its list, as Addressless says it, but an address keeps its query, as unkeyed
// says it: each parameter whose name names a credential masked and every other one as written. /settings, the settings screen, the
// command line's settings listing and the doctor say a value this way, where the owner's code showed it whole, query and all.
func Keyless(setting config.Setting, text string) string {
	return addressless(text, true, setting.Path != nil, addressed(setting, text))
}

// addressed reports whether text, the value of setting or an item of its list, is one address: setting allows only text that begins
// with a scheme and "://" (Starts), so what it holds is never a pattern or a sentence, however much an address too malformed to parse
// looks like one or holds a space; but a list's items written as one text are several addresses, each said on its own.
func addressed(setting config.Setting, text string) bool {
	if len(setting.Starts) == 0 || slices.ContainsFunc(setting.Starts, func(start string) bool { return !strings.HasSuffix(start, "://") }) {
		return false
	}
	return setting.Kind() != config.List || !strings.ContainsFunc(strings.TrimSpace(text), unicode.IsSpace)
}

// addressless says text as Addressless says it, and with queried as Keyless says it. A text of a setting that holds paths is never an
// address because it begins with a reference, and all of a text of a setting that holds addresses is one address, never a pattern or
// a longer text with an address inside it.
func addressless(text string, queried, paths, addresses bool) string {
	text = strings.TrimSpace(text)
	if addresses {
		return shown(text, queried)
	}
	parts := pieces(text)
	var placed strings.Builder
	for i, part := range parts {
		switch {
		case i%2 == 0:
			placed.WriteString(part)
		case i+1 < len(parts) && strings.HasPrefix(parts[i+1], "://"):
			// A reference parses as a scheme where a letter stands for it.
			placed.WriteString("x")
		default:
			// And as a host, a port, a password or a path where a number does.
			placed.WriteString("0")
		}
	}
	plain := placed.String()
	word := !strings.ContainsFunc(text, unicode.IsSpace)
	if patterned(plain) && !keyed(plain, parts) {
		// A pattern keeps any userinfo it matches, but one that holds a parameter anywhere loses, as other text does, the value of a
		// parameter that names a credential, and any userinfo with it.
		return redact.Text("", text, redact.Mode{Force: true, Phones: true, URLs: parameter().MatchString(plain)})
	}
	if word {
		if kept, tail, ok := based(parts); ok && !paths {
			said := tokenless(kept)
			if queried {
				said += unkeyed(tail)
			}
			return redact.Text("", said, redact.Mode{Force: true})
		}
		if schemed().MatchString(plain) {
			return shown(text, queried)
		}
	}
	if u, err := url.Parse(plain); err == nil && u.Host != "" {
		return shown(text, queried)
	}
	return redact.Text("", text, redact.Mode{Force: true, URLs: true, Phones: true})
}

// schemed matches a URL scheme (a letter, then letters, digits, "+", "-" or ".") right before a "://".
var schemed = lazyRegexp(`[A-Za-z][A-Za-z0-9+.-]*://`)

// keyed reports whether text, which holds what a pattern holds (patterned), is an address all the same: plain, its references standing
// for words, parses as an address with a host, or text begins with a reference standing for an address's scheme and host (based, parts
// as pieces splits text), and it holds a fragment, a parameter (a name and an "=") in its query, or, parsed with a host, a user before
// that host: what a pattern never needs and an address may keep a password or a key in. Such text is said as an address
// (or, of a setting that holds paths, as other text), so a key that a "$" at its end or a ")?" or "]?" right before its query made look
// like a pattern is shown neither at the settings status, which cuts every query and fragment as the owner's status did for each text
// that parses as an address with a host, nor where the query is kept.
func keyed(plain string, parts []string) bool {
	held := strings.Contains(plain, "#") || parameterized(plain)
	if u, err := url.Parse(plain); err == nil && u.Host != "" {
		return held || u.User != nil
	}
	// A malformed schemed URL carrying credentials (e.g. a "/" in the password plus regex characters like "$" in the path) fails
	// url.Parse but still holds userinfo that must be redacted as an address.
	if schemed().MatchString(plain) && !strings.ContainsFunc(plain, unicode.IsSpace) {
		if _, rest, ok := strings.Cut(plain, "://"); ok {
			before := rest
			if end := strings.IndexAny(rest, "?#"); end >= 0 {
				before = rest[:end]
			}
			if at := strings.LastIndexByte(before, '@'); at > 0 && strings.IndexByte(before[:at], ':') >= 0 {
				return true
			}
		}
	}
	_, _, ok := based(parts)
	return held && ok
}

// parameter matches a parameter as redact reads one in any text: a "?", "#", "&" or ";", a name, and an "=".
var parameter = lazyRegexp(`[?#&;][A-Za-z0-9_.~+%\-]+=`)

// parameterized reports whether text holds a parameter in a query, from its first "?" on; one after a "#" is in a fragment, and one
// before the "?" in a path, which the settings status keeps as the owner's status did.
func parameterized(text string) bool {
	at := strings.IndexByte(text, '?')
	return at >= 0 && parameter().MatchString(text[at:])
}

// patterned reports whether text, its ${NAME} references taken out, holds what only a pattern holds and no address holds unencoded: a
// backslash, a caret that begins text, a group, an alternative or a class (a caret elsewhere, as in a password, is no anchor), an
// alternation inside a group such as (http|https), a group or a class followed by a quantifier such as (www\.)? or [a-z]+, an inline
// flag group such as (?i), a ".*" or ".+", or a "$" at its end. A "?" that only follows a letter, such as the one in https?://, makes no
// scheme for schemed, which needs the letters right before the "://".
func patterned(text string) bool {
	if strings.ContainsRune(text, '\\') || strings.HasPrefix(text, "^") || strings.Contains(text, "(^") || strings.Contains(text, "|^") ||
		strings.Contains(text, "[^") || strings.Contains(text, "(?") || strings.Contains(text, ".*") || strings.Contains(text, ".+") ||
		strings.HasSuffix(text, "$") {
		return true
	}
	if open, bar := strings.IndexByte(text, '('), strings.IndexByte(text, '|'); open >= 0 && bar > open && strings.LastIndexByte(text, ')') > bar {
		return true
	}
	for i := 0; i+1 < len(text); i++ {
		if (text[i] == ')' || text[i] == ']') && strings.IndexByte("?*+{", text[i+1]) >= 0 {
			return true
		}
	}
	return false
}

// Said says value as setting.Say says it, with what it holds said as Keyless says it, so a setting's value is shown the same way
// wherever it is shown in full (/settings, the doctor, the server-formatted text ConfigService hands every client). A list of texts is
// said item by item, as its items joined in one text neither parse as one address nor stay apart when they do; a list of records and a
// table are said by their count, and a secret masked or as its reference, as Say says them.
func Said(setting config.Setting, value any) string {
	// A setting's default is the program's own text, which holds nothing of a person's, and a secret's is said masked as any value of it.
	if config.Equal(value, setting.DefaultValue()) {
		return setting.Say(value)
	}
	if items, ok := texts(setting, value); ok {
		said := make([]string, 0, len(items))
		for _, item := range items {
			if one := Keyless(setting, setting.Say([]string{item})); one != "" {
				said = append(said, one)
			}
		}
		return strings.Join(said, ", ")
	}
	said := setting.Say(value)
	if typed(value, said) {
		return said
	}
	return Keyless(setting, said)
}

// typed reports whether said, what a setting's Say made of value, is text Say wrote itself rather than text a person wrote: On or Off,
// a count, a length of time, the title of a choice or a name, Unlimited, a count of entries, or a secret's mask, none of which holds a
// credential, so Said need not look for one in it. ConfigService says every setting in every List, so this spares the redactor most of
// them. Say hands back a text a person wrote as written but for the space around it, and so any text that holds a reference, whatever
// the setting's kind (a toggle, a table or a list of records included); what Say writes itself differs from the value it says, and an
// empty text Say makes of a value with nothing to say in it is said as empty either way. No kind of setting is taken for one whose
// text Say always writes itself, as Say says a text with a reference as written in every kind.
func typed(value any, said string) bool {
	return said != strings.TrimSpace(cast.ToString(value))
}

// texts returns the items of a list of texts, also one written as a single text, which Say splits into its words, and false for
// anything else: a list of records, a secret, and a text with a reference in it, which Say says as written.
func texts(setting config.Setting, value any) ([]string, bool) {
	if setting.Secret || setting.Kind() != config.List || setting.Entry != nil && len(setting.Entry.Fields) > 0 {
		return nil, false
	}
	switch items := value.(type) {
	case []string:
		return items, true
	case []any:
		return cast.ToStringSlice(items), true
	case string:
		if !config.Referencing(items) {
			return cast.ToStringSlice(items), true
		}
	}
	return nil, false
}

// based splits the text of parts, split by pieces, at its query or fragment when it begins with a ${NAME} reference that stands for an
// address's scheme and host: the reference is followed by a path, a query, a fragment or a port, and a "?" or "#" outside every
// reference follows. It returns the text before the "?" or "#" and the text from it on. Text that begins with a reference and holds no
// query or fragment, such as ${HOME}/.config, is no address.
func based(parts []string) (string, string, bool) {
	if len(parts) < 3 || parts[0] != "" {
		return "", "", false
	}
	if after := parts[2]; after == "" || !strings.ContainsAny(after[:1], "/?#") &&
		!(after[0] == ':' && (len(after) > 1 && after[1] >= '0' && after[1] <= '9' || len(after) == 1 && len(parts) > 3)) {
		return "", "", false
	}
	var kept strings.Builder
	for i, part := range parts {
		if i%2 == 1 {
			kept.WriteString(part)
			continue
		}
		if end := strings.IndexAny(part, "?#"); end >= 0 {
			kept.WriteString(part[:end])
			return kept.String(), part[end:] + strings.Join(parts[i+1:], ""), true
		}
		kept.WriteString(part)
	}
	return "", "", false
}

// pieces splits text into alternating literal segments and ${NAME} references.
func pieces(text string) []string {
	var out []string
	from, at := 0, 0
	for {
		start := strings.Index(text[at:], "${")
		if start < 0 {
			break
		}
		start += at
		end := strings.IndexByte(text[start+2:], '}')
		if end < 0 {
			break
		}
		end += start + 3
		if !config.Referencing(text[start:end]) {
			at = start + 1
			continue
		}
		out = append(out, text[from:start], text[start:end])
		from, at = end, end
	}
	return append(out, text[from:])
}

var (
	// devtoolsKind matches the kind in a /devtools/<kind>/ path, such as browser or page
	devtoolsKind = lazyRegexp(`^[a-z_]+$`)
	// devtoolsTarget matches a DevTools target id: a UUID or 32 hex digits
	devtoolsTarget = lazyRegexp(`^(?:[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}|[0-9A-Fa-f]{32})$`)
	// digested matches a path segment that is an image's content digest, alone or after the image's name and an "@", such as
	// sandbox@sha256:<64 hex digits>: a hash of what the image holds, which anyone may read and no service takes as a credential
	digested = lazyRegexp(`^(?:[^@]*@)?sha(?:256:[0-9a-f]{64}|384:[0-9a-f]{96}|512:[0-9a-f]{128})$`)
)

// tokenless masks path segments of 32+ runes with ***, preserving ${NAME} references, DevTools target IDs, and image content digests.
func tokenless(path string) string {
	// Split each path segment into alternating literal text and ${NAME} references.
	segments := [][]string{{""}}
	for i, piece := range pieces(path) {
		last := len(segments) - 1
		if i%2 == 1 {
			segments[last] = append(segments[last], piece, "")
			continue
		}
		cut := strings.Split(piece, "/")
		segments[last][len(segments[last])-1] += cut[0]
		for _, part := range cut[1:] {
			segments = append(segments, []string{part})
		}
	}
	wholes := make([]string, len(segments))
	for i, segment := range segments {
		wholes[i] = strings.Join(segment, "")
	}
	kindPattern := devtoolsKind()
	targetPattern := devtoolsTarget()
	for i := 1; i < len(segments); i++ {
		kind := i >= 2 && (kindPattern.MatchString(wholes[i-1]) || config.Reference(wholes[i-1]))
		if kind && wholes[i-2] == "devtools" && targetPattern.MatchString(wholes[i]) || digested().MatchString(wholes[i]) {
			continue
		}
		for j := 0; j < len(segments[i]); j += 2 {
			if utf8.RuneCountInString(segments[i][j]) >= 32 {
				segments[i][j] = "***"
			}
		}
		wholes[i] = strings.Join(segments[i], "")
	}
	return strings.Join(wholes, "/")
}
