package httpx

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Portable lists the headers that a redirect hop keeps after the chain leaves the first address's origin: content negotiation, the
// description of the body, caching, conditions, ranges and the client name. These headers describe the request and the answer it
// accepts, and none of them carries a credential. The keys are canonical header names.
var Portable = map[string]bool{"Accept": true, "Accept-Charset": true, "Accept-Encoding": true, "Accept-Language": true,
	"Cache-Control": true, "Content-Encoding": true, "Content-Language": true, "Content-Type": true, "If-Match": true,
	"If-Modified-Since": true, "If-None-Match": true, "If-Range": true, "If-Unmodified-Since": true, "Pragma": true, "Range": true,
	"User-Agent": true}

// bound lists the headers that a hop off the origin always loses, even when a Redirecting keep test accepts them: the request
// credentials and the Referer. Go sets the Referer to the previous address with its query, so a token in that query or path would reach
// the next origin through the Referer.
var bound = map[string]bool{"Authorization": true, "Proxy-Authorization": true, "Cookie": true, "Cookie2": true, "Referer": true}

// redirects caps the requests in one chain. Redirect refuses the next redirect after 10 requests, like the Go default policy.
const redirects = 10

// errRedirects stops a chain at the redirect limit.
var errRedirects = fmt.Errorf("The address redirected the request %d times, so icebath stopped following the redirects.", redirects)

// secretLeast is the minimum length, in characters, for a credential value that a parameter with an ordinary name loses on a repeat. A
// shorter value reads as a word or a number, which another parameter may repeat by chance. The redactor leaves known values under 8
// characters for the same reason.
const secretLeast = 8

// secretWords lists the parameter name words that make a value a credential: the words that make a variable secret to the redactor
// (KEY, TOKEN, SECRET and the rest), SIG and SIGNATURE in a signed address, and SESSION.
var secretWords = map[string]bool{"KEY": true, "APIKEY": true, "TOKEN": true, "SECRET": true, "PASSWORD": true, "PASSWD": true,
	"PASS": true, "PW": true, "CREDENTIAL": true, "CREDENTIALS": true, "AUTH": true, "PAT": true, "JWT": true, "HEADERS": true,
	"AUTHORIZATION": true, "SIG": true, "SIGNATURE": true, "SESSION": true}

// secretEnds lists the endings that make a joined word a credential name, such as accesstoken, clientsecret or phpsessid.
var secretEnds = []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "APIKEY", "SIGNATURE", "CREDENTIAL", "CREDENTIALS", "SESSIONID",
	"SESSID"}

// Redirect is the redirect rule for every client that carries a credential, and Client and PlainClient set it as their CheckRedirect. A
// chain that stays on the first address's origin (BaseOrigin: the scheme, the host and the effective port) is followed with every
// header, body and query parameter, up to 10 requests. Once a hop leaves that origin, that hop and every later hop, back on the origin
// too, keep only the Portable headers and lose the Referer, the user info from the first address and each credential query parameter
// from the first address that the next address repeats. A hop off the origin that would send the request body again stops, and the
// client returns the redirect as the answer. Go copies the first request's headers onto every hop, so the rule runs on each hop.
func Redirect(next *http.Request, via []*http.Request) error {
	return redirect(next, via, portable)
}

// Redirecting returns the Redirect rule with keep choosing the headers that a hop off the origin keeps in place of Portable. It serves a
// client with its own header policy, such as a client that keeps every header its settings configure unless the header carries a
// credential. keep gets each header name unchanged from the request header map, which may have a key that is not canonical. Every such
// hop loses the headers in bound even when keep accepts them, and a nil keep keeps the Portable headers.
func Redirecting(keep func(name string) bool) func(next *http.Request, via []*http.Request) error {
	if keep == nil {
		keep = portable
	}
	return func(next *http.Request, via []*http.Request) error { return redirect(next, via, keep) }
}

// portable reports whether Portable lists the header name.
func portable(name string) bool {
	return Portable[http.CanonicalHeaderKey(name)]
}

// redirect applies the Redirect rule to the next request, with keep choosing the headers that a hop off the origin keeps.
func redirect(next *http.Request, via []*http.Request, keep func(name string) bool) error {
	if len(via) >= redirects {
		return errRedirects
	}
	if !crossed(next, via) {
		return nil
	}
	if next.Body != nil && next.Body != http.NoBody {
		return http.ErrUseLastResponse
	}
	// Go copies each header key unchanged, so a key that is not canonical is deleted by its own text
	for name := range next.Header {
		if bound[http.CanonicalHeaderKey(name)] || !keep(name) {
			delete(next.Header, name)
		}
	}
	first := via[0].URL
	next.URL.User = userless(first.User, next.URL.User)
	if held := credentials(first); len(held) > 0 {
		next.URL.RawQuery = unkeyed(next.URL.RawQuery, held)
	}
	return nil
}

// crossed reports whether a redirect chain has left the first address's origin: the next address or an earlier hop has another scheme,
// host or effective port. A first address without an origin counts as left, so a credential set for that address never follows a
// redirect.
func crossed(next *http.Request, via []*http.Request) bool {
	first := BaseOrigin(via[0].URL.String())
	left := func(hop *http.Request) bool { return BaseOrigin(hop.URL.String()) != first }
	return first.Host == "" || left(next) || slices.ContainsFunc(via[1:], left)
}

// userless returns nil when the next user info repeats the user name or the password from the first address, and the next user info
// otherwise. A user info that the redirect target sets for itself stays.
func userless(first, next *url.Userinfo) *url.Userinfo {
	if first == nil || next == nil {
		return next
	}
	password, _ := first.Password()
	other, _ := next.Password()
	for _, part := range []string{first.Username(), password} {
		if part != "" && (part == next.Username() || part == other) {
			return nil
		}
	}
	return next
}

// credentials returns each non-empty value in the address query that has a credential name (secret).
func credentials(address *url.URL) map[string]bool {
	held := map[string]bool{}
	for name, values := range address.Query() {
		if !secret(name) {
			continue
		}
		for _, value := range values {
			if value != "" {
				held[value] = true
			}
		}
	}
	return held
}

// unkeyed returns the raw query without each pair that repeats a held credential value: a pair with a credential name, or a pair with
// a value at least secretLeast characters long. Every other pair stays unchanged and in place, including a pair that cannot be decoded.
func unkeyed(raw string, held map[string]bool) string {
	var kept []string
	for pair := range strings.SplitSeq(raw, "&") {
		name, value, _ := strings.Cut(pair, "=")
		name, err := url.QueryUnescape(name)
		if err == nil {
			value, err = url.QueryUnescape(value)
		}
		if err == nil && held[value] && (secret(name) || utf8.RuneCountInString(value) >= secretLeast) {
			continue
		}
		kept = append(kept, pair)
	}
	return strings.Join(kept, "&")
}

// secret reports whether a query parameter name says that its value is a credential. A word in the name counts when secretWords has it
// or when it ends with an entry in secretEnds, so api_key, apiKey, X-Amz-Security-Token, oauth2token and accesstoken all count. Only the
// full name code counts, because an authorization code is a credential and the code in a name such as country_code is not a credential.
func secret(name string) bool {
	if strings.EqualFold(name, "code") {
		return true
	}
	return slices.ContainsFunc(words(name), func(word string) bool {
		return secretWords[word] || slices.ContainsFunc(secretEnds, func(end string) bool { return strings.HasSuffix(word, end) })
	})
}

// words splits a parameter name into upper case words at every character other than a letter or a digit, at each upper case letter
// after a lower case letter, and between a letter and a digit.
func words(name string) []string {
	var out []string
	start, prior := -1, rune(0)
	for i, r := range name {
		inside := unicode.IsLetter(r) || unicode.IsDigit(r)
		if start >= 0 && (!inside || unicode.IsUpper(r) && unicode.IsLower(prior) || unicode.IsDigit(r) != unicode.IsDigit(prior)) {
			out = append(out, strings.ToUpper(name[start:i]))
			start = -1
		}
		if inside && start < 0 {
			start = i
		}
		prior = r
	}
	if start >= 0 {
		out = append(out, strings.ToUpper(name[start:]))
	}
	return out
}
