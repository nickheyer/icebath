package redact

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Bounds of what a pattern added to the redaction may cost: it is no longer than longestExpr, and the token matcher it joins takes it only
// when it compiles there, its matches all start with two fixed characters or more, which are looked for before any pattern runs, holding
// no blank, its alternatives stay inside a group after that start, and it repeats no group that itself repeats without bound. A source
// adds at most mostPerSource patterns, and all sources together mostAdded
const (
	longestExpr   = 256
	mostPerSource = 64
	mostAdded     = 512
)

// A pattern of what the redaction masks: a regular expression of Go's syntax, lookarounds and comments read too, what it masks as a user
// reads it, and where it comes from, such as the extension that added it. The patterns of one source count together against the most one
// may add
type Pattern struct {
	Expr   string
	Title  string
	Source string
}

// Registrant that adds patterns to what is masked, besides those the redaction carries. Read quickly, whenever the host refreshes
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
	// Why it is not in force, a sentence. Empty when it is
	Refused string
}

// The one redaction's host of patterns: those it carries, listed, and those its registrants add, which join the vendor tokens it carries
// in its token matcher, so a token an added pattern matches is masked as a vendor token is: split by control characters too, glued to an
// identifier when its body is opaque, and labelled by its fixed start where a file read keeps nothing of it. An added pattern only ever
// masks more
type Redaction struct {
	Registry
	// Held through a refresh, so the token matcher in force and the patterns listed come from the same reading of the registrants
	refreshing sync.Mutex
	mu         sync.Mutex
	listed     []Listed
}

// The host, the patterns the redaction carries its first registrant
func New() *Redaction {
	r := &Redaction{}
	r.Registry.host = r
	r.Register(carried{})
	return r
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (r *Redaction) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = r
	}
	r.Registry.Register(registrant)
}

// Puts in force what the registrants add now: each pattern, its blanks around it taken off, judged against the bounds of what one may
// cost, then joined to the token matcher, which refuses those it can't take, and every refused one listed with why. Every text the
// package masks from then on is masked with them too. A pattern equal to one in force already, carried or added before it, is in force
// once and listed so
func (r *Redaction) Refresh() {
	r.refreshing.Lock()
	defer r.refreshing.Unlock()
	var listed []Listed
	// The added patterns the token matcher is given, and the index in listed of each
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
					entry.Refused = fmt.Sprintf("Its source adds more than the limit of %d patterns.", mostPerSource)
				case len(joined) >= mostAdded:
					entry.Refused = fmt.Sprintf("More than %d patterns are added in all, the most icebath masks with.", mostAdded)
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

// Every pattern as the host last judged them: those it carries first, then those added, in the order their registrants were registered
func (r *Redaction) Listed() []Listed {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.listed)
}

// Why a pattern can't be added, a sentence, empty when it can: it must hold something and be no longer than longestExpr, the fixed start
// of its matches must hold no blank, as a match holding one is never masked, and the token matcher must be able to take it
func judge(expr string) string {
	switch {
	case expr == "":
		return "It is empty."
	case len(expr) > longestExpr:
		return fmt.Sprintf("It is longer than %d characters.", longestExpr)
	case strings.ContainsFunc(literal(expr), unicode.IsSpace):
		return "Its matches start with a space, and a match holding one is never masked."
	}
	return joinable(expr)
}

// The patterns the redaction carries, the first registrant of its host: listed for a person to see, masked by its own code
type carried struct{}

func (carried) Patterns() []Pattern {
	var out []Pattern
	for _, expr := range prefixPatterns {
		out = append(out, Pattern{Expr: expr, Title: "Known vendor token, starting " + literal(expr), Source: "icebath"})
	}
	for _, kept := range []struct {
		expr  fmt.Stringer
		title string
	}{
		{privateKey, "Private key"},
		{pgpKey, "PGP private key block"},
		{puttyKey, "PuTTY private key"},
		{ageKey, "Secret key of age"},
		{zhipu, "Zhipu AI key"},
		{jwt, "JSON web token"},
		{telegram, "Telegram bot token"},
		{envAssign, "Value of a variable whose name says it is secret, in text that holds secrets"},
		{jsonField, "Value of a JSON field whose key names a credential, in text that holds secrets"},
		{yamlAssign, "Value of a config key whose name says it is secret, in text that holds secrets"},
		{reprField, "Credential field of a Python mapping"},
		{numericField, "Number under a key that names a credential"},
		{cliFlag, "Value of a command line flag that carries a secret"},
		{cliLogin, "Password a container registry login is given"},
		{dbConnection, "Password in a database address"},
		{dsnQuery, "Password in the query of a database address"},
		{webhookURL, "Secret of an incoming webhook address"},
		{urlBareToken, "Token in an address"},
		{networkPath, "Password of a network path, at a boundary that never hands back a secret"},
		{basicPair, "Password of a NAME=user:pass pair, at a boundary that never hands back a secret"},
		{webappLink, "Ticket in a link to icebath's web app"},
		{strictParam, "Credential parameter of an address, in text nobody follows a link of"},
		{phone, "Phone number"},
		{sharedFlag, "Secret command line flag value, in what leaves this computer"},
		{sharedCookie, "Cookies, in what leaves this computer"},
		{sharedEncodedParam, "Percent encoded credential parameter of an address, in what leaves this computer"},
		{sharedBare, "Bearer or basic credential, in what leaves this computer"},
	} {
		out = append(out, Pattern{Expr: kept.expr.String(), Title: kept.title, Source: "icebath"})
	}
	return out
}
