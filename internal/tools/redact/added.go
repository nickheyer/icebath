package redact

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	// shaped puts the built-in and declared shapes in force once, on the first use of a host that refreshes lazily (ready).
	shaped sync.Once
}

// waiting holds the host whose first full Refresh waits for the first use of the masker (Lazily, inForce).
var waiting atomic.Pointer[Redaction]

// Lazily makes the first use of the masker refresh it, instead of a Refresh at once: the first text masked, or the first Listed. Until
// then nothing is read, so a process that masks nothing never reads the patterns extensions added. A Refresh made before that use does
// the same work, and the first use then has nothing left to do.
func (r *Redaction) Lazily() {
	waiting.Store(r)
}

// ready completes the first refresh of a host that refreshes lazily. The built-in and declared shapes go in force first, and every
// concurrent first use waits for them: putting them in force reads nothing and logs nothing, so no use can come back into it. The full
// Refresh, which reads the patterns extensions added, follows on the first use that gets there. Reading them takes the locks of the
// hosts it reads from and may log, so no other use of the masker ever waits for it: a text masked meanwhile, whether a line that Refresh
// logs itself or a line another goroutine logs while it holds one of those locks, uses the shapes already in force.
func (r *Redaction) ready() {
	r.shaped.Do(func() { r.refresh(false) })
	if waiting.CompareAndSwap(r, nil) {
		r.refresh(true)
	}
}

// Settle completes the first refresh of a host that refreshes lazily when it is still to come, and does nothing otherwise. A registrant
// that reads its patterns under a guard of its own settles the host before it takes that guard outside Patterns, so a line logged
// during that read is never the first use of the masker and cannot come back into the read through Patterns.
func (r *Redaction) Settle() {
	if waiting.Load() == r {
		r.ready()
	}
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
// Duplicate expressions are included once. It also completes the first refresh of a host that refreshes lazily, with the built-in and
// declared shapes in force before the patterns are read as on a lazy first use, and it takes the place of any other host still waiting
// for its first use: the matcher of the latest Refresh stays in force until the next Refresh or Lazily.
func (r *Redaction) Refresh() {
	if waiting.Load() == r {
		r.shaped.Do(func() { r.refresh(false) })
	}
	waiting.Store(nil)
	r.refresh(true)
}

// refresh is Refresh, with the patterns registrants add when added is set, and with only the built-in and declared shapes otherwise.
// The second puts nothing in force once a full refresh has begun, so it never replaces a fuller matcher.
func (r *Redaction) refresh(added bool) {
	r.refreshing.Lock()
	defer r.refreshing.Unlock()
	if !added && waiting.Load() != r {
		return
	}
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
		if !added {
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

// Listed returns the built-in and extension patterns evaluated during the last Refresh, refreshing first on the first use of a host
// that refreshes lazily.
func (r *Redaction) Listed() []Listed {
	r.Settle()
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

// Patterns lists the prefixed token shapes, then the other built-in patterns by the text each one compiles (source for the standard
// library, source2 for regexp2), which is also its String. Listing compiles none of them.
func (carried) Patterns() []Pattern {
	var out []Pattern
	for _, expr := range prefixPatterns {
		out = append(out, Pattern{Expr: expr, Title: tokenTitle(expr), Source: "icebath"})
	}
	for _, kept := range []struct{ expr, title string }{
		{source(privateKeyExpr), "Private key"},
		{source(pgpKeyExpr), "PGP private key block"},
		{source2(puttyKeyExpr, regexp2.ExplicitCapture), "PuTTY private key"},
		{source(ageKeyExpr), "age secret key"},
		{source(jwtExpr), "JSON web token"},
		{source2(envAssignExpr, regexp2.None), "Secret environment variable assignment"},
		{source2(jsonFieldExpr, regexp2.IgnoreCase), "Secret JSON field"},
		{source2(yamlAssignExpr, regexp2.IgnoreCase|regexp2.Multiline), "Secret config key assignment"},
		{source2(reprFieldExpr, regexp2.None), "Secret Python mapping field"},
		{source2(numericFieldExpr, regexp2.None), "Numeric credential field"},
		{source2(cliFlagExpr, regexp2.IgnoreCase), "Secret command-line flag value"},
		{source2(cliLoginExpr, regexp2.None), "Container registry login password"},
		{source2(dbConnectionExpr, regexp2.IgnoreCase), "Database URL password"},
		{source2(dsnQueryExpr, regexp2.IgnoreCase), "Database URL query password"},
		{source2(urlBareTokenExpr, regexp2.IgnoreCase), "URL userinfo token"},
		{source2(networkPathExpr, regexp2.None), "Network path password (strict mode)"},
		{source2(basicPairExpr, regexp2.None), "NAME=user:pass credential pair (strict mode)"},
		{source2(webappLinkExpr, regexp2.None), "icebath web app session ticket"},
		{source2(strictParamExpr, regexp2.None), "URL credential query parameter (strict mode)"},
		{source2(phoneExpr, regexp2.None), "Phone number"},
		{source(sharedFlagExpr), "Secret command-line flag value (egress)"},
		{source(sharedCookieExpr), "HTTP cookies (egress)"},
		{source(sharedEncodedParamExpr), "Percent-encoded URL credential parameter (egress)"},
		{source(sharedBareExpr), "Bearer or Basic credential (egress)"},
	} {
		out = append(out, Pattern{Expr: kept.expr, Title: kept.title, Source: "icebath"})
	}
	return out
}
