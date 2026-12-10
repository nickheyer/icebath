package httpx

import (
	"net/netip"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// schemeChars lists the characters allowed after the first letter of a URL scheme.
const schemeChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+-."

// hexDigits lists the hex digits allowed in an IPvFuture version.
const hexDigits = "0123456789abcdefABCDEF"

// Origin represents the scheme, hostname, and effective port for a base URL. Credentials stored for one origin apply only to URLs with
// the same origin, because different schemes or ports on one host are separate trust boundaries. Hostnames compare literally, so
// localhost and 127.0.0.1 are distinct origins.
type Origin struct {
	Scheme string
	Host   string
	Port   int
}

// BaseHost returns the lowercased hostname in a base URL without trailing dots, or "" if the URL has no host or fails to parse. A bare
// host[:port][/path] counts as a host so host and path checks agree.
func BaseHost(base string) string {
	parts, ok := splitBase(base)
	if !ok {
		return ""
	}
	return parts.hostname()
}

// BasePath returns the lowercased path in a base URL without trailing slashes, or "" for a bare host or unparseable URL.
func BasePath(base string) string {
	parts, ok := splitBase(base)
	if !ok {
		return ""
	}
	return strings.TrimRight(lowerFull(parts.path), "/")
}

// BaseOrigin returns the scheme, hostname, and effective port for a base URL. Default ports are 443 for https, 80 for http, and 0 for
// other schemes. Invalid URLs, missing hosts, or out-of-range ports return the zero Origin.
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

// SameBaseOrigin reports whether two base URLs share a valid origin. It returns false when the first URL has no valid origin, even if
// both strings are identical.
func SameBaseOrigin(a, b string) bool {
	origin := BaseOrigin(a)
	return origin.Host != "" && origin == BaseOrigin(b)
}

// BaseHostMatches reports whether a base URL's hostname equals domain or is a subdomain under domain.
func BaseHostMatches(base, domain string) bool {
	host := BaseHost(base)
	domain = strings.TrimRight(lowerFull(trimSpace(domain)), ".")
	return host != "" && domain != "" && (host == domain || strings.HasSuffix(host, "."+domain))
}

// urlParts contains the scheme, network location, and path extracted like Python's urlparse, omitting query, fragment, and path
// parameters.
type urlParts struct {
	scheme string
	netloc string
	path   string
}

// splitBase trims Python whitespace from base and splits it with splitURL, prepending "//" when "://" is absent so bare
// host[:port][/path] inputs parse as network locations. It returns false when the trimmed input is empty or invalid.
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

// splitURL splits a URL into scheme, network location, and path matching Python 3.14's urlparse. It strips leading C0 controls/spaces
// and all tabs/CR/LF, parses valid schemes, extracts netloc and path before query/fragment/params while preserving percent-escapes, and
// rejects invalid brackets or unsafe NFKC netlocs.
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

// takesParams reports whether urlparse strips semicolon path parameters for scheme.
func takesParams(scheme string) bool {
	switch scheme {
	case "", "ftp", "hdl", "prospero", "http", "imap", "https", "shttp", "rtsp", "rtsps", "rtspu", "sip", "sips", "mms", "sftp", "tel":
		return true
	}
	return false
}

// dropParams strips semicolon parameters from the last path segment.
func dropParams(path string) string {
	from := max(strings.LastIndexByte(path, '/'), 0)
	if i := strings.IndexByte(path[from:], ';'); i >= 0 {
		return path[:from+i]
	}
	return path
}

// nfkcSafe reports whether netloc passes urlparse's NFKC delimiter check.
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

// bracketed reports whether a netloc containing "[" and "]" has valid IP literal syntax per urlparse.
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

// literal reports whether a bracketed host is a valid IPvFuture literal or IPv6 address (with at most one zone "%").
func literal(host string) bool {
	if strings.HasPrefix(host, "v") || strings.HasPrefix(host, "V") {
		tail := strings.TrimLeft(host[1:], hexDigits)
		return len(tail) < len(host)-1 && len(tail) > 1 && tail[0] == '.'
	}
	addr, err := netip.ParseAddr(host)
	_, zone, _ := strings.Cut(host, "%")
	return err == nil && addr.Is6() && !strings.Contains(zone, "%")
}

// hostinfo returns the host and port substrings after the last "@" in netloc.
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

// hostname returns the lowercased host without trailing dots, preserving any IPv6 zone.
func (p urlParts) hostname() string {
	host, _ := p.hostinfo()
	return strings.TrimRight(lowerFull(host), ".")
}

// port returns the parsed port (0-65535), -1 if omitted, or false if invalid.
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

// trimSpace trims Python str.strip whitespace (Unicode whitespace plus U+001C through U+001F).
func trimSpace(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || 0x1c <= r && r <= 0x1f })
}

// lowerFull lowercases text using Python's full Unicode mapping (handling U+0130 and final Greek sigma U+03A3), leaving invalid UTF-8
// bytes unchanged.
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

// finalSigma reports whether the capital sigma at text[at:end] appears at the end of a word.
func finalSigma(text string, at, end int) bool {
	before, _ := utf8.DecodeLastRuneInString(strings.TrimRightFunc(text[:at], caseIgnorable))
	after, _ := utf8.DecodeRuneInString(strings.TrimLeftFunc(text[end:], caseIgnorable))
	return cased(before) && !cased(after)
}

// cased reports whether r has the Unicode Cased property.
func cased(r rune) bool {
	return unicode.In(r, unicode.Lu, unicode.Ll, unicode.Lt, unicode.Other_Lowercase, unicode.Other_Uppercase)
}

// caseIgnorable reports whether r has the Unicode Case_Ignorable property.
func caseIgnorable(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk) || midWord(r)
}

// midWord reports whether r is a MidLetter, MidNumLet, or Single_Quote word-break character.
func midWord(r rune) bool {
	switch r {
	case '\'', '.', ':', 0xb7, 0x387, 0x55f, 0x5f4, 0x2018, 0x2019, 0x2024, 0x2027, 0xfe13, 0xfe52, 0xfe55, 0xff07, 0xff0e, 0xff1a:
		return true
	}
	return false
}
