package redact

import (
	"cmp"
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

// Listed describes a built-in, plugin-declared or extension-added pattern evaluated during the last Refresh.
type Listed struct {
	Pattern
	// Builtin is set for a pattern that masks without bounds: a built-in one, or a declared shape the matcher took.
	Builtin bool
	// Declared is set for a token shape a plugin declares for the service it speaks to.
	Declared bool
	// Rejection reason if inactive, empty when active.
	Refused string
}

// Redaction manages built-in, plugin-declared and extension-added token patterns.
// Declared shapes and accepted extension patterns join the prefix matcher and are masked using the same rules
// (split across control characters, bound to identifiers when opaque, and labeled by prefix on reads).
type Redaction struct {
	Registry
	// Serializes Refresh so the active matcher and listed slice stay consistent.
	refreshing sync.Mutex
	mu         sync.Mutex
	listed     []Listed
	// declares returns the token shapes plugins declare for the services they speak to, nil until Declaring.
	declares func() []Shape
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

// Declaring hands over where the token shapes plugins declare come from. Refresh reads them, so the masker knows the keys of every
// service a plugin speaks to and names none of them itself.
func (r *Redaction) Declaring(shapes func() []Shape) {
	r.refreshing.Lock()
	defer r.refreshing.Unlock()
	r.declares = shapes
}

// declaredSource names where a declared token shape comes from in the pattern list.
const declaredSource = "a plugin of icebath"

// Refresh validates the declared shapes and all registered patterns, updates the active token matcher, and records any rejections.
// Duplicate expressions are included once.
func (r *Redaction) Refresh() {
	r.refreshing.Lock()
	defer r.refreshing.Unlock()
	var listed []Listed
	// Declared shapes passed to the token matcher, in the order they are listed.
	var declared []Shape
	if r.declares != nil {
		for _, shape := range r.declares() {
			shape.Expr, shape.Address = strings.TrimFunc(shape.Expr, strs.Space), strings.TrimFunc(shape.Address, strs.Space)
			switch {
			case shape.Mask != nil:
				declared = append(declared, shape)
			case shape.Address != "":
				if !slices.ContainsFunc(declared, func(kept Shape) bool { return kept.Mask == nil && kept.Address == shape.Address }) {
					declared = append(declared, shape)
				}
			case shape.Expr != "" && !slices.Contains(prefixPatterns, shape.Expr) &&
				!slices.ContainsFunc(declared, func(kept Shape) bool { return kept.Mask == nil && kept.Expr == shape.Expr }):
				declared = append(declared, shape)
			}
		}
	}
	// Added patterns passed to the token matcher and their indices in listed.
	var joined []string
	var at []int
	per := map[string]int{}
	seen := map[string]bool{}
	held := func(expr string) bool {
		return slices.Contains(prefixPatterns, expr) ||
			slices.ContainsFunc(declared, func(kept Shape) bool { return kept.Mask == nil && kept.Address == "" && kept.Expr == expr })
	}
	declaredAt := -1
	for _, registrant := range r.registrants {
		if _, ok := registrant.(carried); ok {
			for _, pattern := range registrant.Patterns() {
				listed = append(listed, Listed{Pattern: pattern, Builtin: true})
			}
			// The declared shapes are listed with the built-in ones, which they join.
			declaredAt = len(listed)
			for _, shape := range declared {
				listed = append(listed, Listed{Pattern: Pattern{Expr: cmp.Or(shape.Expr, shape.Address), Title: shapeTitle(shape),
					Source: declaredSource}, Builtin: true, Declared: true})
			}
			continue
		}
		for _, pattern := range registrant.Patterns() {
			entry := Listed{Pattern: pattern}
			expr := strings.TrimFunc(pattern.Expr, strs.Space)
			if !seen[expr] && !held(expr) {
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
	undeclared, refused := joinPrefixes(declared, joined)
	for i, why := range refused {
		if why != "" {
			listed[at[i]].Refused = why
		}
	}
	// A declared shape the matcher cannot take is listed as refused, which /doctor reports: its tokens go unmasked until it is fixed.
	for i, why := range undeclared {
		if why != "" && declaredAt >= 0 {
			listed[declaredAt+i].Builtin, listed[declaredAt+i].Refused = false, why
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

// tokenTitle names a prefixed token shape in the pattern list by the prefix it starts with.
func tokenTitle(expr string) string {
	return "Token starting with " + literal(expr)
}

// shapeTitle names a declared shape in the pattern list: a masker by the title it gives, a URL form as one, a token by its prefix.
func shapeTitle(shape Shape) string {
	switch {
	case shape.Mask != nil:
		return cmp.Or(shape.Title, "Key found by its structure")
	case shape.Address != "":
		return "Address that is itself a credential"
	}
	return tokenTitle(shape.Expr)
}

// carried registers the built-in patterns for inspection in Listed.
type carried struct{}

func (carried) Patterns() []Pattern {
	var out []Pattern
	for _, expr := range prefixPatterns {
		out = append(out, Pattern{Expr: expr, Title: tokenTitle(expr), Source: "icebath"})
	}
	for _, kept := range []struct {
		expr  fmt.Stringer
		title string
	}{
		{privateKey, "Private key"},
		{pgpKey, "PGP private key block"},
		{puttyKey, "PuTTY private key"},
		{ageKey, "age secret key"},
		{jwt, "JSON web token"},
		{envAssign, "Secret environment variable assignment"},
		{jsonField, "Secret JSON field"},
		{yamlAssign, "Secret config key assignment"},
		{reprField, "Secret Python mapping field"},
		{numericField, "Numeric credential field"},
		{cliFlag, "Secret command-line flag value"},
		{cliLogin, "Container registry login password"},
		{dbConnection, "Database URL password"},
		{dsnQuery, "Database URL query password"},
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
