package redact

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Resource bounds for custom redaction patterns: each expression is capped at longestExpr bytes,
// starts with at least two fixed non-space characters, groups alternations after that prefix,
// and avoids nested unbounded quantifiers. Each source is capped at mostPerSource patterns,
// with mostAdded total across all sources.
const (
	longestExpr   = 256
	mostPerSource = 64
	mostAdded     = 512
)

// Pattern defines a redaction regex (Go syntax, including lookarounds and comments),
// a human-readable title, and its originating source (such as an extension name).
type Pattern struct {
	Expr   string
	Title  string
	Source string
}

// Registrant supplies custom redaction patterns read during Refresh.
type Registrant interface {
	Patterns() []Pattern
}

type Registry struct {
	registrants []Registrant
	// Parent Redaction host (nil on the host's own embedded Registry).
	host *Redaction
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the parent Redaction instance for a nested registry.
func (r *Registry) Host() *Redaction {
	return r.host
}

// Patterns returns all patterns from registered registrants in registration order.
func (r *Registry) Patterns() []Pattern {
	var out []Pattern
	for _, registrant := range r.registrants {
		out = append(out, registrant.Patterns()...)
	}
	return out
}

// Listed describes a built-in or extension-added pattern evaluated during the last Refresh.
type Listed struct {
	Pattern
	Builtin bool
	// Rejection reason if inactive, empty when active.
	Refused string
}

// Redaction manages built-in and extension-added token patterns.
// Accepted extension patterns join the vendor prefix matcher and are masked using the same rules
// (split across control characters, bound to identifiers when opaque, and labeled by prefix on reads).
type Redaction struct {
	Registry
	// Serializes Refresh so the active matcher and listed slice stay consistent.
	refreshing sync.Mutex
	mu         sync.Mutex
	listed     []Listed
}

// New creates a Redaction host pre-populated with built-in patterns.
func New() *Redaction {
	r := &Redaction{}
	r.Registry.host = r
	r.Register(carried{})
	return r
}

// Register adds a registrant, linking nested Registry instances back to this host.
func (r *Redaction) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = r
	}
	r.Registry.Register(registrant)
}

// Refresh validates all registered patterns, updates the active token matcher, and records any rejections.
// Duplicate expressions are included once.
func (r *Redaction) Refresh() {
	r.refreshing.Lock()
	defer r.refreshing.Unlock()
	var listed []Listed
	// Added patterns passed to the token matcher and their indices in listed.
	var joined []string
	var at []int
	per := map[string]int{}
	seen := map[string]bool{}
	for _, registrant := range r.registrants {
		if _, ok := registrant.(carried); ok {
			for _, pattern := range registrant.Patterns() {
				listed = append(listed, Listed{Pattern: pattern, Builtin: true})
			}
			continue
		}
		for _, pattern := range registrant.Patterns() {
			entry := Listed{Pattern: pattern}
			expr := strings.TrimFunc(pattern.Expr, strs.Space)
			if !seen[expr] && !slices.Contains(prefixPatterns, expr) {
				entry.Refused = judge(expr)
				switch {
				case entry.Refused != "":
				case per[pattern.Source] >= mostPerSource:
					entry.Refused = fmt.Sprintf("Source exceeds the limit of %d patterns.", mostPerSource)
				case len(joined) >= mostAdded:
					entry.Refused = fmt.Sprintf("Total added patterns exceed the limit of %d.", mostAdded)
				default:
					seen[expr] = true
					per[pattern.Source]++
					joined = append(joined, expr)
					at = append(at, len(listed))
				}
			}
			listed = append(listed, entry)
		}
	}
	for i, why := range joinPrefixes(joined) {
		if why != "" {
			listed[at[i]].Refused = why
		}
	}
	r.mu.Lock()
	r.listed = listed
	r.mu.Unlock()
}

// Listed returns the built-in and extension patterns evaluated during the last Refresh.
func (r *Redaction) Listed() []Listed {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.listed)
}

// judge validates length and leading literal constraints before attempting matcher compilation.
func judge(expr string) string {
	switch {
	case expr == "":
		return "Pattern cannot be empty."
	case len(expr) > longestExpr:
		return fmt.Sprintf("Pattern exceeds %d characters.", longestExpr)
	case strings.ContainsFunc(literal(expr), unicode.IsSpace):
		return "Matches start with whitespace, which is never masked."
	}
	return joinable(expr)
}

// carried registers the built-in patterns for inspection in Listed.
type carried struct{}

func (carried) Patterns() []Pattern {
	var out []Pattern
	for _, expr := range prefixPatterns {
		out = append(out, Pattern{Expr: expr, Title: "Known vendor token starting with " + literal(expr), Source: "icebath"})
	}
	for _, kept := range []struct {
		expr  fmt.Stringer
		title string
	}{
		{privateKey, "Private key"},
		{pgpKey, "PGP private key block"},
		{puttyKey, "PuTTY private key"},
		{ageKey, "age secret key"},
		{zhipu, "Zhipu AI key"},
		{jwt, "JSON web token"},
		{telegram, "Telegram bot token"},
		{envAssign, "Secret environment variable assignment"},
		{jsonField, "Secret JSON field"},
		{yamlAssign, "Secret config key assignment"},
		{reprField, "Secret Python mapping field"},
		{numericField, "Numeric credential field"},
		{cliFlag, "Secret command-line flag value"},
		{cliLogin, "Container registry login password"},
		{dbConnection, "Database URL password"},
		{dsnQuery, "Database URL query password"},
		{webhookURL, "Incoming webhook URL secret"},
		{urlBareToken, "URL userinfo token"},
		{networkPath, "Network path password (strict mode)"},
		{basicPair, "NAME=user:pass credential pair (strict mode)"},
		{webappLink, "icebath web app session ticket"},
		{strictParam, "URL credential query parameter (strict mode)"},
		{phone, "Phone number"},
		{sharedFlag, "Secret command-line flag value (egress)"},
		{sharedCookie, "HTTP cookies (egress)"},
		{sharedEncodedParam, "Percent-encoded URL credential parameter (egress)"},
		{sharedBare, "Bearer or Basic credential (egress)"},
	} {
		out = append(out, Pattern{Expr: kept.expr.String(), Title: kept.title, Source: "icebath"})
	}
	return out
}
