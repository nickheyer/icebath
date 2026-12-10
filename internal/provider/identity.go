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

// Scope identifies the failure boundary for a backend error.
type Scope int

const (
	// ScopeModel applies to a single model at one endpoint (timeouts, overload, rate limits, invalid replies).
	ScopeModel Scope = iota
	// ScopeCredential applies to all models using the same provider account credential (auth or quota failures).
	ScopeCredential
	// ScopeEndpoint applies to all models at one address (DNS or connection failures).
	ScopeEndpoint
)

// Identity identifies a backend target. Empty fields are unknown.
type Identity struct {
	// Provider and Account are lowercased profile provider and account IDs.
	Provider, Account string
	Model, Address    string
	// Vendor reports whether the provider uses a vendor-managed endpoint rather than a user-configured URL.
	Vendor bool
}

// IdentityOf returns the backend Identity for route.
func IdentityOf(route Route) Identity {
	return Identity{Provider: folded(route.Provider), Account: folded(route.Account), Model: folded(route.Model), Address: RouteAddress(route.BaseURL),
		Vendor: route.Resolved != nil && !route.Resolved.Owned && !route.Resolved.Own()}
}

// Identity returns the pre-route Identity for model, including Account only when the provider is pinned to one.
func (i Instance) Identity(model string) Identity {
	identity := Identity{Provider: folded(i.ID), Model: folded(model), Address: RouteAddress(i.Spec.BaseURL), Vendor: !i.Own && !i.Spec.Own()}
	if i.Pinned {
		identity.Account = folded(i.Account)
	}
	return identity
}

// folded trims and lowercases text for identity comparisons.
func folded(text string) string {
	return lower(strings.TrimSpace(text))
}

// Unicode code points where Python's str.lower differs from Go's unicode.ToLower.
const (
	capitalDottedI rune = 0x130
	combiningDot   rune = 0x307
	capitalSigma   rune = 0x3a3
	smallEndSigma  rune = 0x3c2
)

// wordJoiners lists Unicode Word_Break MidLetter, MidNumLet, and Single_Quote runes treated as Case_Ignorable.
var wordJoiners = []rune{0x27, 0x2e, 0x3a, 0xb7, 0x387, 0x55f, 0x5f4, 0x2018, 0x2019, 0x2024, 0x2027, 0xfe13, 0xfe52, 0xfe55, 0xff07,
	0xff0e, 0xff1a}

// lower lowercases text matching Python's str.lower behavior.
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

// finalSigma reports whether the capital sigma at index i is in Unicode Final_Sigma context.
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

// cased reports whether r has the Unicode Cased property.
func cased(r rune) bool {
	return unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r) || unicode.In(r, unicode.Other_Lowercase, unicode.Other_Uppercase)
}

// caseIgnorable reports whether r has the Unicode Case_Ignorable property.
func caseIgnorable(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk) || slices.Contains(wordJoiners, r)
}

// SameCredential reports whether two identities share the same authentication credential.
func SameCredential(a, b Identity) bool {
	if a.Provider != "" && b.Provider != "" {
		return a.Provider == b.Provider && (a.Account == "" || b.Account == "" || a.Account == b.Account)
	}
	return a.Address != "" && a.Address == b.Address
}

// SameEndpoint reports whether two identities target the same endpoint address.
func SameEndpoint(a, b Identity) bool {
	if a.Address != "" && b.Address != "" {
		return a.Address == b.Address
	}
	return a.Provider != "" && a.Provider == b.Provider
}

// SameDeployment reports whether two identities target the same model deployment.
func SameDeployment(a, b Identity) bool {
	if a.Provider == "" || b.Provider == "" || a.Provider != b.Provider {
		return a.Address != "" && a.Address == b.Address && a.Model != "" && a.Model == b.Model && !bothVendors(a, b)
	}
	if a.Model == "" || a.Model != b.Model {
		return false
	}
	return a.Address == "" || b.Address == "" || a.Address == b.Address
}

// bothVendors reports whether a and b are distinct vendor-managed providers.
func bothVendors(a, b Identity) bool {
	return a.Provider != "" && b.Provider != "" && a.Provider != b.Provider && a.Vendor && b.Vendor
}

// Skip reports whether candidate matches failed along scope.
func Skip(candidate, failed Identity, scope Scope) bool {
	switch scope {
	case ScopeCredential:
		return SameCredential(candidate, failed)
	case ScopeEndpoint:
		return SameEndpoint(candidate, failed)
	}
	return SameDeployment(candidate, failed)
}

// ScopeOf classifies a failure into ScopeModel, ScopeCredential, or ScopeEndpoint.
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

// unreachable reports whether err is a DNS resolution or dial failure.
func unreachable(err error) bool {
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}
	dial, ok := errors.AsType[*net.OpError](err)
	return ok && dial.Op == "dial"
}

// RouteAddress canonicalizes base for equality comparison, matching Python urlsplit rules and returning invalid URLs unchanged.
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
	// Preserve the IPv6 zone identifier verbatim.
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

// portNumber parses an ASCII port string in the range 0..65535.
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

// splitURL splits a URL into scheme, netloc, path, and query using Python urlsplit validation rules.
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

// isLetter reports whether c is an ASCII letter.
func isLetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// schemeText reports whether text contains only valid URL scheme characters.
func schemeText(text string) bool {
	for i := 0; i < len(text); i++ {
		if c := text[i]; !isLetter(c) && (c < '0' || c > '9') && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// bracketedNetloc validates bracketed IPv6 or IPvFuture hosts in netloc.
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

// bracketedHost validates an IPv6 address or IPvFuture literal inside brackets.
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

// normalSafe reports whether NFKC normalization of non-ASCII netloc introduces URL separator characters.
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
