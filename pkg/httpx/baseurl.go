package httpx

import (
	"net/netip"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// schemeChars lists the characters allowed in a URL scheme after its first letter
const schemeChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+-."

// hexDigits lists the hex digits allowed in an IPvFuture version
const hexDigits = "0123456789abcdefABCDEF"

// Origin is the scheme, host name and effective port in a base URL. A credential stored for one origin goes only to a URL with the same
// origin, because two schemes or two ports on one host are two trust boundaries. Host names compare literally, so localhost and
// 127.0.0.1 are two origins.
type Origin struct {
	Scheme string
	Host   string
	Port   int
}

// BaseHost returns the lowercased host name in a base URL without trailing dots. It returns an empty string when the URL has no host
// or the parser refuses the URL. A bare host[:port][/path] counts as a host, so host checks and path checks agree on one URL.
func BaseHost(base string) string {
	parts, ok := splitBase(base)
	if !ok {
		return ""
	}
	return parts.hostname()
}

// BasePath returns the lowercased path in a base URL without trailing slashes. It returns an empty string when the URL is a bare host or
// the parser refuses the URL.
func BasePath(base string) string {
	parts, ok := splitBase(base)
	if !ok {
		return ""
	}
	return strings.TrimRight(lowerFull(parts.path), "/")
}

// BaseOrigin returns the scheme, host name and effective port in a base URL. The port defaults to 443 when the scheme is https and to 80
// when it is http. Any other scheme defaults to port 0. A URL without a host, a URL with a port that is not a number from 0 to 65535, and
// a URL that the parser refuses all give the zero Origin.
func BaseOrigin(base string) Origin {
	parts, ok := splitBase(base)
	if !ok {
		return Origin{}
	}
	host := parts.hostname()
	port, ok := parts.port()
	if host == "" || !ok {
		return Origin{}
	}
	if port < 0 {
		switch parts.scheme {
		case "https":
			port = 443
		case "http":
			port = 80
		default:
			port = 0
		}
	}
	return Origin{Scheme: parts.scheme, Host: host, Port: port}
}

// SameBaseOrigin reports whether two base URLs share one origin, so a credential stored for the first URL may go to the second. It is
// false when the first URL has no origin, even when both texts are equal.
func SameBaseOrigin(a, b string) bool {
	origin := BaseOrigin(a)
	return origin.Host != "" && origin == BaseOrigin(b)
}

// BaseHostMatches reports whether the host name in a base URL is the domain or one of its subdomains. A domain that appears only in the
// path does not match, and neither does a host that only ends with the domain text.
func BaseHostMatches(base, domain string) bool {
	host := BaseHost(base)
	domain = strings.TrimRight(lowerFull(trimSpace(domain)), ".")
	return host != "" && domain != "" && (host == domain || strings.HasSuffix(host, "."+domain))
}

// urlParts has the scheme, network location and path that Python's urlparse finds in a URL. It leaves out the query, the fragment
// and the path parameters.
type urlParts struct {
	scheme string
	netloc string
	path   string
}

// splitBase trims Python white space from a base URL and splits the rest with splitURL. A text without :// gets a // prefix first, so a
// bare host[:port][/path] parses into a network location and a path with no scheme. It returns false when the trimmed text is empty or
// when urlparse would raise ValueError.
func splitBase(base string) (urlParts, bool) {
	raw := trimSpace(base)
	if raw == "" {
		return urlParts{}, false
	}
	if !strings.Contains(raw, "://") {
		raw = "//" + raw
	}
	return splitURL(raw)
}

// splitURL splits a URL into its scheme, network location and path the way urlparse does in Python 3.14. It drops leading C0 controls
// and spaces and every tab, CR and LF. It takes a scheme only when the text before the first colon starts with an ASCII letter and has
// only scheme characters, and it lowercases the scheme. After a leading //, the network location runs up to the first /, ? or #. The
// fragment and the query come off the path, and so do the parameters after a semicolon in the last path segment when the scheme
// takes parameters. Percent escapes stay encoded. It returns false where urlparse raises ValueError: unbalanced or invalid brackets, and a
// non-ASCII network location that gains URL delimiters under NFKC normalization.
func splitURL(text string) (urlParts, bool) {
	text = strings.TrimLeftFunc(text, func(r rune) bool { return r <= ' ' })
	for _, unsafe := range []string{"\t", "\r", "\n"} {
		text = strings.ReplaceAll(text, unsafe, "")
	}
	var parts urlParts
	if i := strings.IndexByte(text, ':'); i > 0 && ('a' <= text[0] && text[0] <= 'z' || 'A' <= text[0] && text[0] <= 'Z') &&
		strings.Trim(text[:i], schemeChars) == "" {
		parts.scheme, text = strings.ToLower(text[:i]), text[i+1:]
	}
	if rest, ok := strings.CutPrefix(text, "//"); ok {
		end := strings.IndexAny(rest, "/?#")
		if end < 0 {
			end = len(rest)
		}
		parts.netloc, text = rest[:end], rest[end:]
		open, shut := strings.Contains(parts.netloc, "["), strings.Contains(parts.netloc, "]")
		if open != shut || open && !bracketed(parts.netloc) {
			return urlParts{}, false
		}
	}
	text, _, _ = strings.Cut(text, "#")
	text, _, _ = strings.Cut(text, "?")
	if !nfkcSafe(parts.netloc) {
		return urlParts{}, false
	}
	if takesParams(parts.scheme) {
		text = dropParams(text)
	}
	parts.path = text
	return parts, true
}

// takesParams reports whether urlparse splits the parameters after a semicolon off a path with the scheme. The schemes are those in
// the uses_params list.
func takesParams(scheme string) bool {
	switch scheme {
	case "", "ftp", "hdl", "prospero", "http", "imap", "https", "shttp", "rtsp", "rtsps", "rtspu", "sip", "sips", "mms", "sftp", "tel":
		return true
	}
	return false
}

// dropParams cuts the parameters after a semicolon off the last segment in a path. A path without a slash loses everything from its
// first semicolon.
func dropParams(path string) string {
	from := max(strings.LastIndexByte(path, '/'), 0)
	if i := strings.IndexByte(path[from:], ';'); i >= 0 {
		return path[:from+i]
	}
	return path
}

// nfkcSafe reports whether a network location passes the urlparse NFKC check. An ASCII location always passes. Any other location
// passes when its NFKC form, taken with every @, :, # and ? removed first, is unchanged or still has none of /, ?, #, @ and :.
func nfkcSafe(netloc string) bool {
	if !strings.ContainsFunc(netloc, func(r rune) bool { return r >= utf8.RuneSelf }) {
		return true
	}
	bare := netloc
	for _, mark := range []string{"@", ":", "#", "?"} {
		bare = strings.ReplaceAll(bare, mark, "")
	}
	normal := norm.NFKC.String(bare)
	return normal == bare || !strings.ContainsAny(normal, "/?#@:")
}

// bracketed reports whether urlparse accepts the brackets in a network location that has both [ and ]. After the last @, the host may
// have no text before its [ and only a : or nothing after its ], and the text between the brackets must be an IP literal. When the
// brackets sit in the user info, the host before the first : must be an IP literal too.
func bracketed(netloc string) bool {
	hostport := netloc[strings.LastIndexByte(netloc, '@')+1:]
	before, inside, open := strings.Cut(hostport, "[")
	host := ""
	if open {
		var after string
		host, after, _ = strings.Cut(inside, "]")
		if before != "" || after != "" && after[0] != ':' {
			return false
		}
	} else {
		host, _, _ = strings.Cut(hostport, ":")
	}
	return literal(host)
}

// literal reports whether a bracketed host is an IP literal that urlparse accepts: an IPvFuture literal (v, hex digits, a dot and at
// least one more character) or an IPv6 address. An IPv4 address is refused, and so is a zone with a second %.
func literal(host string) bool {
	if strings.HasPrefix(host, "v") || strings.HasPrefix(host, "V") {
		tail := strings.TrimLeft(host[1:], hexDigits)
		return len(tail) < len(host)-1 && len(tail) > 1 && tail[0] == '.'
	}
	addr, err := netip.ParseAddr(host)
	_, zone, _ := strings.Cut(host, "%")
	return err == nil && addr.Is6() && !strings.Contains(zone, "%")
}

// hostinfo returns the host text and the port text in the network location. Only the text after the last @ counts. A bracketed host
// ends at its ], and its port text follows the next :. Any other host ends at the first :, so h:80:90 has the port text 80:90.
func (p urlParts) hostinfo() (host, port string) {
	hostport := p.netloc[strings.LastIndexByte(p.netloc, '@')+1:]
	_, inside, open := strings.Cut(hostport, "[")
	if !open {
		host, port, _ = strings.Cut(hostport, ":")
		return host, port
	}
	var after string
	host, after, _ = strings.Cut(inside, "]")
	_, port, _ = strings.Cut(after, ":")
	return host, port
}

// hostname returns the lowercased host name without trailing dots. A scoped IPv6 address keeps its zone.
func (p urlParts) hostname() string {
	host, _ := p.hostinfo()
	return strings.TrimRight(lowerFull(host), ".")
}

// port returns the port number in the network location, or -1 when the location has no port text. It returns false when the port text
// has a character other than an ASCII digit or the number is above 65535. Leading zeros are allowed, and :0 is port 0.
func (p urlParts) port() (int, bool) {
	_, text := p.hostinfo()
	if text == "" {
		return -1, true
	}
	number := 0
	for i := range len(text) {
		if text[i] < '0' || text[i] > '9' {
			return 0, false
		}
		number = number*10 + int(text[i]-'0')
		if number > 65535 {
			return 0, false
		}
	}
	return number, true
}

// trimSpace trims the white space that str.strip removes in Python: the Go white space and the separators U+001C to U+001F.
func trimSpace(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || 0x1c <= r && r <= 0x1f })
}

// lowerFull lowercases text with the full Unicode mapping that str.lower uses in Python. It differs from strings.ToLower in two letters.
// The capital I with a dot above (U+0130) becomes an i and a combining dot above (U+0307), and a capital sigma (U+03A3) at the end of a
// word becomes the final sigma (U+03C2). Bytes that are not UTF-8 stay unchanged.
func lowerFull(text string) string {
	var out strings.Builder
	out.Grow(len(text))
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			out.WriteByte(text[i])
		case r == 0x130:
			out.WriteByte('i')
			out.WriteRune(0x307)
		case r == 0x3a3 && finalSigma(text, i, i+size):
			out.WriteRune(0x3c2)
		default:
			out.WriteRune(unicode.ToLower(r))
		}
		i += size
	}
	return out.String()
}

// finalSigma reports whether the capital sigma at text[at:end] ends a word. A cased letter must come before the sigma and no cased
// letter may follow it, with case-ignorable characters skipped in both directions.
func finalSigma(text string, at, end int) bool {
	before, _ := utf8.DecodeLastRuneInString(strings.TrimRightFunc(text[:at], caseIgnorable))
	after, _ := utf8.DecodeRuneInString(strings.TrimLeftFunc(text[end:], caseIgnorable))
	return cased(before) && !cased(after)
}

// cased reports whether r has the Unicode Cased property: an uppercase, lowercase or titlecase letter, or another character with case.
func cased(r rune) bool {
	return unicode.In(r, unicode.Lu, unicode.Ll, unicode.Lt, unicode.Other_Lowercase, unicode.Other_Uppercase)
}

// caseIgnorable reports whether r has the Unicode Case_Ignorable property: a mark, a format character, a modifier letter or symbol, or
// an apostrophe, colon or period inside a word.
func caseIgnorable(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk) || midWord(r)
}

// midWord reports whether r is an apostrophe, colon or period that Unicode lets sit inside a word: the word break classes MidLetter,
// MidNumLet and Single_Quote.
func midWord(r rune) bool {
	switch r {
	case '\'', '.', ':', 0xb7, 0x387, 0x55f, 0x5f4, 0x2018, 0x2019, 0x2024, 0x2027, 0xfe13, 0xfe52, 0xfe55, 0xff07, 0xff0e, 0xff1a:
		return true
	}
	return false
}
