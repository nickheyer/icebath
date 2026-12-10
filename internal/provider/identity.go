package provider

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Scope is the part of a backend a failure is evidence against
type Scope int

const (
	// ScopeModel is one model on one address: a timeout, an overload, a rate limit, an invalid reply
	ScopeModel Scope = iota
	// ScopeCredential is the credential every model of the provider account uses: a refused sign-in or a refusal for credit
	ScopeCredential
	// ScopeEndpoint is every model at one address: a host that does not resolve or refuses connections
	ScopeEndpoint
)

// Identity is one backend. An empty field is unknown, and an unknown field proves neither sameness nor difference
type Identity struct {
	// Provider is the profile provider id and Account the account whose credential the route carries, each lowercased
	Provider, Account string
	Model, Address    string
	// Vendor reports a kind with an address of its own (not Spec.Own), the counterpart of a first-class registry provider
	Vendor bool
}

// IdentityOf returns the backend a route reaches: its provider, account and model trimmed and lowercased, and its address as RouteAddress
// writes it. Its kind is the route's resolved kind, and a route no profile provider owns has no kind known to be a vendor's
func IdentityOf(route Route) Identity {
	return Identity{Provider: folded(route.Provider), Account: folded(route.Account), Model: folded(route.Model), Address: RouteAddress(route.BaseURL),
		Vendor: route.Resolved != nil && !route.Resolved.Owned && !route.Resolved.Own()}
}

// Identity returns the backend the provider reaches for the model before a route is made: its address, and its account only when the
// provider is held to one, since the account any other provider takes is chosen when the route is made
func (i Instance) Identity(model string) Identity {
	identity := Identity{Provider: folded(i.ID), Model: folded(model), Address: RouteAddress(i.Spec.BaseURL), Vendor: !i.Own && !i.Spec.Own()}
	if i.Pinned {
		identity.Account = folded(i.Account)
	}
	return identity
}

// Text with blank space around it dropped and in lower case, the form every name of an identity is compared in
func folded(text string) string {
	return lower(strings.TrimSpace(text))
}

// Letters Python's str.lower writes otherwise than unicode.ToLower: the capital I with a dot above, lowered to an i and the combining dot
// above, and the capital sigma, lowered to the final sigma where it ends a word
const (
	capitalDottedI rune = 0x130
	combiningDot   rune = 0x307
	capitalSigma   rune = 0x3a3
	smallEndSigma  rune = 0x3c2
)

// Characters of Unicode's Word_Break classes MidLetter, MidNumLet and Single_Quote, which Case_Ignorable holds beside the marks
var wordJoiners = []rune{0x27, 0x2e, 0x3a, 0xb7, 0x387, 0x55f, 0x5f4, 0x2018, 0x2019, 0x2024, 0x2027, 0xfe13, 0xfe52, 0xfe55, 0xff07,
	0xff0e, 0xff1a}

// Lower case of text as Python's str.lower writes it
func lower(text string) string {
	if !strings.ContainsFunc(text, func(r rune) bool { return r == capitalDottedI || r == capitalSigma }) {
		return strings.ToLower(text)
	}
	runes := []rune(text)
	var b strings.Builder
	for i, r := range runes {
		switch {
		case r == capitalDottedI:
			b.WriteRune('i')
			b.WriteRune(combiningDot)
		case r == capitalSigma && finalSigma(runes, i):
			b.WriteRune(smallEndSigma)
		default:
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// Whether the capital sigma at i ends a word as Unicode's Final_Sigma context has it: a cased letter before it and none after it, with
// the case-ignorable characters between left out
func finalSigma(runes []rune, i int) bool {
	before := i - 1
	for before >= 0 && caseIgnorable(runes[before]) {
		before--
	}
	if before < 0 || !cased(runes[before]) {
		return false
	}
	after := i + 1
	for after < len(runes) && caseIgnorable(runes[after]) {
		after++
	}
	return after == len(runes) || !cased(runes[after])
}

// Whether a character has a case, Unicode's Cased property
func cased(r rune) bool {
	return unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r) || unicode.In(r, unicode.Other_Lowercase, unicode.Other_Uppercase)
}

// Whether lower casing passes over a character, Unicode's Case_Ignorable property: marks, format characters, modifiers, and the
// apostrophes, points and colons that join the letters of a word
func caseIgnorable(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk) || slices.Contains(wordJoiners, r)
}

// SameCredential reports whether two backends share the credential a refused sign-in or a refusal for credit invalidated. Two providers
// named share it when they are the one provider and, where both name an account, the one account, as each account of a provider is its
// own credential. Without a provider on both sides, only the one address proves it
func SameCredential(a, b Identity) bool {
	if a.Provider != "" && b.Provider != "" {
		return a.Provider == b.Provider && (a.Account == "" || b.Account == "" || a.Account == b.Account)
	}
	return a.Address != "" && a.Address == b.Address
}

// SameEndpoint reports whether two backends sit behind the address that went unreachable. An unknown address is the provider's own, so
// the one provider proves it then
func SameEndpoint(a, b Identity) bool {
	if a.Address != "" && b.Address != "" {
		return a.Address == b.Address
	}
	return a.Provider != "" && a.Provider == b.Provider
}

// SameDeployment reports whether two backends are the one model deployment a timeout or an overload struck. On one provider the model
// must match, and two different addresses serving it are a pool, not one deployment. On two providers, or where one is unknown, the one
// address and the one model prove it, unless both providers are vendors, whose credentials differ even on one host
func SameDeployment(a, b Identity) bool {
	if a.Provider == "" || b.Provider == "" || a.Provider != b.Provider {
		return a.Address != "" && a.Address == b.Address && a.Model != "" && a.Model == b.Model && !bothVendors(a, b)
	}
	if a.Model == "" || a.Model != b.Model {
		return false
	}
	return a.Address == "" || b.Address == "" || a.Address == b.Address
}

// Whether two backends are of two different providers named, each a vendor's
func bothVendors(a, b Identity) bool {
	return a.Provider != "" && b.Provider != "" && a.Provider != b.Provider && a.Vendor && b.Vendor
}

// Skip reports whether trying the candidate would repeat the failure: whether it is the backend that failed along the part the failure
// is evidence against. A scope of no known kind is read as one model's
func Skip(candidate, failed Identity, scope Scope) bool {
	switch scope {
	case ScopeCredential:
		return SameCredential(candidate, failed)
	case ScopeEndpoint:
		return SameEndpoint(candidate, failed)
	}
	return SameDeployment(candidate, failed)
}

// ScopeOf returns the part of a backend a failure is evidence against. A refused sign-in is the credential's. A refusal for credit is the
// credential's, and the address's on a provider whose address is the user's own (own), where the server itself answers for the credit. A
// failure that got no answer because the host did not resolve or the connection could not be made is the address's, and so is a block by
// a firewall or by region, or a certificate that does not verify, which any credential there meets. A model the account may not use is
// the one model's on that credential, as is every other failure
func ScopeOf(failure *APIError, own bool) Scope {
	if failure == nil {
		return ScopeModel
	}
	switch failure.Reason {
	case ReasonUpstreamBlocked, ReasonRegionBlocked, ReasonCertificate:
		return ScopeEndpoint
	case ReasonEntitlement:
		return ScopeModel
	}
	switch failure.Kind {
	case ErrAuth:
		return ScopeCredential
	case ErrQuota:
		if own {
			return ScopeEndpoint
		}
		return ScopeCredential
	case ErrNetwork:
		if failure.StatusCode == 0 && unreachable(failure) {
			return ScopeEndpoint
		}
	}
	return ScopeModel
}

// Whether an error is a host that did not resolve or a connection that could not be made, read the same on every system
func unreachable(err error) bool {
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}
	dial, ok := errors.AsType[*net.OpError](err)
	return ok && dial.Op == "dial"
}

// RouteAddress returns the address a route reaches, written so that two writings of one address compare equal and nothing else does: the
// scheme and the host in lower case, but for the zone of an IPv6 address; an IPv6 host in brackets; the port left out where it is the
// scheme's own, 80 for http and 443 for https; the user part kept; one slash at the end of the path dropped unless the text holds a query;
// the query kept as written; the fragment dropped, and an empty query kept as a lone question mark. Empty for an empty text. A text with
// blank space or a control character in it, with no scheme or no host, or that Python's urlsplit refuses, such as a port that is no number
// from 0 to 65535 or a bracketed host that is no IPv6 address, is returned as it is
func RouteAddress(base string) string {
	if base == "" {
		return ""
	}
	for _, r := range base {
		if r <= 0x20 {
			return base
		}
	}
	before, _, _ := strings.Cut(base, "#")
	queried := strings.Contains(before, "?")
	scheme, netloc, path, query, ok := splitURL(base)
	if !ok || scheme == "" {
		return base
	}
	userinfo, hostinfo := "", netloc
	if at := strings.LastIndexByte(netloc, '@'); at >= 0 {
		userinfo, hostinfo = netloc[:at], netloc[at+1:]
	}
	var hostname, port string
	if _, bracketed, open := strings.Cut(hostinfo, "["); open {
		var rest string
		hostname, rest, _ = strings.Cut(bracketed, "]")
		_, port, _ = strings.Cut(rest, ":")
	} else {
		hostname, port, _ = strings.Cut(hostinfo, ":")
	}
	if hostname == "" {
		return base
	}
	// The zone of an IPv6 address is a name of this computer's, kept as written
	name, zone, zoned := strings.Cut(hostname, "%")
	host := lower(name)
	if zoned {
		host += "%" + zone
	}
	number := -1
	if port != "" {
		if number, ok = portNumber(port); !ok {
			return base
		}
	}
	if strings.HasPrefix(hostinfo, "[") || strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if number >= 0 && !(scheme == "http" && number == 80) && !(scheme == "https" && number == 443) {
		host += ":" + strconv.Itoa(number)
	}
	if strings.Contains(netloc, "@") {
		host = userinfo + "@" + host
	}
	if strings.HasSuffix(path, "/") && !queried {
		path = path[:len(path)-1]
	}
	address := scheme + "://" + host + path
	if query != "" || queried {
		address += "?" + query
	}
	return address
}

// Number of a port as Python's urlsplit reads it: ASCII digits alone, from 0 to 65535
func portNumber(port string) (int, bool) {
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return 0, false
		}
	}
	digits := strings.TrimLeft(port, "0")
	if digits == "" {
		return 0, true
	}
	if len(digits) > 5 {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n > 65535 {
		return 0, false
	}
	return n, true
}

// Scheme, network location, path and query of a URL as Python's urlsplit cuts them from a text with no blank space in it, the scheme in
// lower case and the fragment dropped. false where urlsplit raises ValueError: a bracket of an IPv6 host without its partner, a bracketed
// host that is no IPv6 address, text between a closing bracket and the port, or a network location that NFKC normalization turns into
// one with a separator of URLs
func splitURL(text string) (scheme, netloc, path, query string, ok bool) {
	rest := text
	if colon := strings.IndexByte(rest, ':'); colon > 0 && isLetter(rest[0]) && schemeText(rest[:colon]) {
		scheme, rest = strings.ToLower(rest[:colon]), rest[colon+1:]
	}
	if strings.HasPrefix(rest, "//") {
		rest = rest[2:]
		end := len(rest)
		if cut := strings.IndexAny(rest, "/?#"); cut >= 0 {
			end = cut
		}
		netloc, rest = rest[:end], rest[end:]
		opened, closed := strings.Contains(netloc, "["), strings.Contains(netloc, "]")
		if opened != closed || opened && !bracketedNetloc(netloc) {
			return "", "", "", "", false
		}
	}
	rest, _, _ = strings.Cut(rest, "#")
	path, query, _ = strings.Cut(rest, "?")
	if !normalSafe(netloc) {
		return "", "", "", "", false
	}
	return scheme, netloc, path, query, true
}

// Whether a byte is an ASCII letter
func isLetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// Whether every byte of text is one a URL scheme is written with: ASCII letters, digits, plus, minus and point
func schemeText(text string) bool {
	for i := 0; i < len(text); i++ {
		if c := text[i]; !isLetter(c) && (c < '0' || c > '9') && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// Whether the host part of a network location that holds both brackets is one urlsplit takes: nothing before the opening bracket, nothing
// but a port after the closing one, and an IPv6 address or an IPvFuture literal between them. Without a bracket after the user part, the
// host up to its port must be such an address too
func bracketedNetloc(netloc string) bool {
	hostinfo := netloc[strings.LastIndexByte(netloc, '@')+1:]
	before, bracketed, open := strings.Cut(hostinfo, "[")
	hostname := ""
	if open {
		if before != "" {
			return false
		}
		var port string
		hostname, port, _ = strings.Cut(bracketed, "]")
		if port != "" && !strings.HasPrefix(port, ":") {
			return false
		}
	} else {
		hostname, _, _ = strings.Cut(hostinfo, ":")
	}
	return bracketedHost(hostname)
}

// Whether a host in brackets is one urlsplit takes: an IPvFuture literal, v then hexadecimal digits, a point and at least one character
// on its line, or an IPv6 address with a zone of at least one character and no percent sign after its percent sign. An IPv4 address is
// refused
func bracketedHost(hostname string) bool {
	if future, ok := strings.CutPrefix(hostname, "v"); ok {
		digits, rest, dotted := strings.Cut(future, ".")
		if !dotted || digits == "" || rest == "" || strings.Contains(rest, "\n") {
			return false
		}
		for i := 0; i < len(digits); i++ {
			if c := digits[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
				return false
			}
		}
		return true
	}
	if _, zone, zoned := strings.Cut(hostname, "%"); zoned && (zone == "" || strings.Contains(zone, "%")) {
		return false
	}
	address, err := netip.ParseAddr(hostname)
	return err == nil && address.Is6()
}

// Whether a network location keeps its separators under NFKC normalization, as urlsplit asks of one that is not all ASCII: a character
// such as U+2100, which normalizes to a/c, must not bring a slash, a question mark, a hash, an at sign or a colon into it
func normalSafe(netloc string) bool {
	ascii := true
	for i := 0; i < len(netloc); i++ {
		if netloc[i] > 0x7f {
			ascii = false
			break
		}
	}
	if netloc == "" || ascii {
		return true
	}
	plain := strings.NewReplacer("@", "", ":", "", "#", "", "?", "").Replace(netloc)
	normal := norm.NFKC.String(plain)
	return plain == normal || !strings.ContainsAny(normal, "/?#@:")
}
