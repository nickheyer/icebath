package redact

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
)

// Bounds of what a pattern added to the redaction may cost. Go's regular expressions take time in step with the text and never backtrack;
// a pattern is refused when it is longer than longestExpr, compiles to more than mostSteps steps, or does not start every match with at
// least leastLiteral fixed characters, which are looked for before the pattern runs, so a text that holds none costs one search of the
// text per distinct start. A match is masked only from leastMatch to mostMatch bytes and holding no space, so no pattern hides whole lines.
// A source adds at most mostPerSource patterns, and all sources together mostAdded
const (
	longestExpr   = 256
	mostSteps     = 2000
	leastLiteral  = 3
	leastMatch    = 8
	mostMatch     = 512
	mostPerSource = 64
	mostAdded     = 512
)

// A pattern of what the redaction masks: a regular expression of Go's syntax, what it masks as a person reads it, and where it comes from,
// such as the extension that added it; the patterns of one source count together against the most one may add
type Pattern struct {
	Expr   string
	Title  string
	Source string
}

// Registrant that adds patterns to what is masked, besides those the redaction carries; read quickly, whenever the host refreshes
type Registrant interface {
	Patterns() []Pattern
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Redaction
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, which a registrant whose patterns changed asks to refresh
func (r *Registry) Host() *Redaction {
	return r.host
}

// Every pattern some registrant adds, in the order they were registered
func (r *Registry) Patterns() []Pattern {
	var out []Pattern
	for _, registrant := range r.registrants {
		out = append(out, registrant.Patterns()...)
	}
	return out
}

// A pattern as the host judged it as it last refreshed: carried by icebath and masked by its own code, in force, or refused and why
type Listed struct {
	Pattern
	Builtin bool
	// Why it is not in force, a sentence; empty when it is
	Refused string
}

// The one redaction's host of patterns: those it carries, listed, and those its registrants add, put in force for every text the package
// masks, after what it carries, so an added pattern only ever masks more
type Redaction struct {
	Registry
	mu     sync.Mutex
	listed []Listed
}

// The host, the patterns the redaction carries its first registrant
func New() *Redaction {
	r := &Redaction{}
	r.Register(carried{})
	return r
}

// Adds a registrant; a registry nested in the host reaches it through Host
func (r *Redaction) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = r
	}
	r.Registry.Register(registrant)
}

// Puts in force what the registrants add now, each pattern judged against the bounds of what one may cost and those refused listed with
// why: every text the package masks from then on is masked with them too
func (r *Redaction) Refresh() {
	var listed []Listed
	var in []compiled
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
			made, why := judge(pattern.Expr)
			switch {
			case why != "":
				entry.Refused = why
			case per[pattern.Source] >= mostPerSource:
				entry.Refused = fmt.Sprintf("Its source adds more than %d patterns, the most one may.", mostPerSource)
			case seen[pattern.Expr]:
			case len(in) >= mostAdded:
				entry.Refused = fmt.Sprintf("More than %d patterns are added in all, the most icebath masks with.", mostAdded)
			default:
				in = append(in, made)
				seen[pattern.Expr] = true
				per[pattern.Source]++
			}
			listed = append(listed, entry)
		}
	}
	added.Store(newMatcher(in))
	r.mu.Lock()
	r.listed = listed
	r.mu.Unlock()
}

// Every pattern as the host last judged them: those it carries first, then those added, in the order their registrants were registered
func (r *Redaction) Listed() []Listed {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.listed)
}

// A pattern compiled, with the fixed characters every match of it starts with
type compiled struct {
	re     *regexp.Regexp
	prefix string
}

// Why a pattern can't be added, empty when it can, and the pattern compiled
func judge(expr string) (compiled, string) {
	switch {
	case strings.TrimSpace(expr) == "":
		return compiled{}, "It is empty."
	case len(expr) > longestExpr:
		return compiled{}, fmt.Sprintf("It is longer than %d characters.", longestExpr)
	}
	parsed, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return compiled{}, "It is no regular expression icebath reads: " + err.Error() + "."
	}
	program, err := syntax.Compile(parsed.Simplify())
	if err != nil {
		return compiled{}, "It is no regular expression icebath reads: " + err.Error() + "."
	}
	if len(program.Inst) > mostSteps {
		return compiled{}, fmt.Sprintf("It compiles to more than %d steps.", mostSteps)
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return compiled{}, "It is no regular expression icebath reads: " + err.Error() + "."
	}
	prefix, _ := re.LiteralPrefix()
	switch {
	case len(prefix) < leastLiteral:
		return compiled{}, fmt.Sprintf("Its matches don't all start with the same %d characters or more, which icebath looks for first.",
			leastLiteral)
	case strings.ContainsFunc(prefix, unicode.IsSpace):
		return compiled{}, "Its matches start with a space, and a match holding one is never masked."
	}
	return compiled{re: re, prefix: prefix}, ""
}

// Patterns in force by the fixed start of their matches, each start looked for once
type matcher struct {
	starts []start
}

// The patterns whose matches start with the same characters
type start struct {
	prefix   string
	patterns []*regexp.Regexp
}

// Added patterns in force, nil for none
var added atomic.Pointer[matcher]

func newMatcher(in []compiled) *matcher {
	if len(in) == 0 {
		return nil
	}
	m := &matcher{}
	for _, made := range in {
		at := slices.IndexFunc(m.starts, func(s start) bool { return s.prefix == made.prefix })
		if at < 0 {
			m.starts = append(m.starts, start{prefix: made.prefix})
			at = len(m.starts) - 1
		}
		m.starts[at].patterns = append(m.starts[at].patterns, made.re)
	}
	return m
}

// Whether a match is one the added patterns mask: of a length a secret has, holding no space
func fits(match string) bool {
	return len(match) >= leastMatch && len(match) <= mostMatch && !strings.ContainsFunc(match, unicode.IsSpace)
}

// Text with what the added patterns match masked by the mask given
func (m *matcher) apply(text string, with func(string) string) string {
	if m == nil {
		return text
	}
	for _, s := range m.starts {
		if !strings.Contains(text, s.prefix) {
			continue
		}
		for _, re := range s.patterns {
			text = replace(text, scan(re, text, func(loc []int) bool { return fits(text[loc[0]:loc[1]]) }),
				func(loc []int) string { return with(text[loc[0]:loc[1]]) })
		}
	}
	return text
}

// Whether an added pattern masks something of the text
func (m *matcher) holds(text string) bool {
	if m == nil {
		return false
	}
	for _, s := range m.starts {
		if !strings.Contains(text, s.prefix) {
			continue
		}
		for _, re := range s.patterns {
			if len(scan(re, text, func(loc []int) bool { return fits(text[loc[0]:loc[1]]) })) > 0 {
				return true
			}
		}
	}
	return false
}

// The patterns the redaction carries, the first registrant of its host: listed for a person to see, masked by its own code
type carried struct{}

func (carried) Patterns() []Pattern {
	var out []Pattern
	for _, expr := range prefixPatterns {
		out = append(out, Pattern{Expr: expr, Title: "Token of a known vendor, starting " + literal(expr), Source: "icebath"})
	}
	for _, kept := range []struct {
		re    *regexp.Regexp
		title string
	}{
		{zhipu, "Key of Zhipu AI"},
		{jwt, "JSON web token"},
		{privateKey, "Private key"},
		{telegram, "Bot token of Telegram"},
		{authHeader, "Value of an authorization header"},
		{secretHeader, "Value of a header that carries a key or a token"},
		{dbConnection, "Password in the address of a database"},
		{urlBareToken, "Token in an address"},
		{webappLink, "Ticket of a link to icebath's web app"},
		{phone, "Phone number"},
		{envAssign, "Value of a variable whose name says it is secret, in text that holds secrets"},
		{flagValue, "Value of a secret flag of a command line, in what leaves this computer"},
		{cookieHeader, "Cookies, in what leaves this computer"},
		{bareCredential, "Bearer or basic credential, in what leaves this computer"},
	} {
		out = append(out, Pattern{Expr: kept.re.String(), Title: kept.title, Source: "icebath"})
	}
	return out
}
