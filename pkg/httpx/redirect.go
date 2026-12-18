package httpx

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Portable lists canonical request headers preserved across cross-origin redirects, built on first use.
var Portable = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"Accept": true, "Accept-Charset": true, "Accept-Encoding": true, "Accept-Language": true,
		"Cache-Control": true, "Content-Encoding": true, "Content-Language": true, "Content-Type": true, "If-Match": true,
		"If-Modified-Since": true, "If-None-Match": true, "If-Range": true, "If-Unmodified-Since": true, "Pragma": true, "Range": true,
		"User-Agent": true}
})

// bound reports whether the canonical header name is always stripped on cross-origin redirects, even when accepted by a custom
// Redirecting filter.
func bound(name string) bool {
	switch name {
	case "Authorization", "Proxy-Authorization", "Cookie", "Cookie2", "Referer":
		return true
	}
	return false
}

// redirects is the maximum number of requests allowed in a redirect chain.
const redirects = 10

// errRedirects is returned when a redirect chain exceeds the maximum hop count.
var errRedirects = fmt.Errorf("stopped after %d redirects", redirects)

// secretLeast is the minimum length for a repeated parameter value to be treated as a credential when its parameter name is non-secret.
const secretLeast = 8

// secretWords lists parameter name tokens that indicate a credential value, built on first use.
var secretWords = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"KEY": true, "APIKEY": true, "TOKEN": true, "SECRET": true, "PASSWORD": true, "PASSWD": true,
		"PASS": true, "PW": true, "CREDENTIAL": true, "CREDENTIALS": true, "AUTH": true, "PAT": true, "JWT": true, "HEADERS": true,
		"AUTHORIZATION": true, "SIG": true, "SIGNATURE": true, "SESSION": true}
})

// secretEnds lists parameter name suffixes that indicate a credential value.
var secretEnds = []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "APIKEY", "SIGNATURE", "CREDENTIAL", "CREDENTIALS", "SESSIONID",
	"SESSID"}

// Redirect is a CheckRedirect policy that preserves all headers, userinfo, and query parameters on same-origin redirects (up to 10
// requests). Once a hop leaves the initial origin, it and all subsequent hops retain only Portable headers, strip bound headers and
// matching userinfo or credential query parameters, and stop before resending a non-empty request body.
func Redirect(next *http.Request, via []*http.Request) error {
	return redirect(next, via, portable)
}

// Redirecting returns a CheckRedirect policy like Redirect, using keep to decide which headers (other than bound headers) survive
// cross-origin redirects. If keep is nil, Portable headers are preserved.
func Redirecting(keep func(name string) bool) func(next *http.Request, via []*http.Request) error {
	if keep == nil {
		keep = portable
	}
	return func(next *http.Request, via []*http.Request) error { return redirect(next, via, keep) }
}

// portable reports whether Portable contains the canonicalized header name.
func portable(name string) bool {
	return Portable()[http.CanonicalHeaderKey(name)]
}

// redirect enforces the redirect credential-stripping policy using keep.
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
	// Go preserves non-canonical header keys verbatim, so delete using the original map key.
	for name := range next.Header {
		if bound(http.CanonicalHeaderKey(name)) || !keep(name) {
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

// crossed reports whether any hop in the redirect chain has left the initial request's origin.
func crossed(next *http.Request, via []*http.Request) bool {
	first := BaseOrigin(via[0].URL.String())
	left := func(hop *http.Request) bool { return BaseOrigin(hop.URL.String()) != first }
	return first.Host == "" || left(next) || slices.ContainsFunc(via[1:], left)
}

// userless clears URL userinfo if it matches the initial request's username or password.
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

// credentials extracts non-empty query parameter values for secret-named parameters.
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

// unkeyed removes query parameters matching a secret value from the initial URL.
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

// secret reports whether a query parameter name indicates a credential.
func secret(name string) bool {
	if strings.EqualFold(name, "code") {
		return true
	}
	known := secretWords()
	return slices.ContainsFunc(words(name), func(word string) bool {
		return known[word] || slices.ContainsFunc(secretEnds, func(end string) bool { return strings.HasSuffix(word, end) })
	})
}

// words splits a parameter name into uppercase tokens at delimiters, camelCase boundaries, and digit transitions.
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
