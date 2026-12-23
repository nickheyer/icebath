package provider

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Endpoint declares an address shape a provider kind knows and what the kind knows about addresses of that shape. An address matches when
// every constraint the declaration sets holds; a declaration that sets none matches nothing.
type Endpoint struct {
	// Hosts lists host names the address host must equal, and Domains lists domains it must equal or sit under.
	Hosts, Domains []string
	// Paths lists lowercase endings, one of which the address path must have (query, fragment and parameters excluded).
	Paths []string
	// Match reports whether address matches, for shapes the other constraints cannot state.
	Match func(address string) bool
	// Mode is the request format matching addresses require, or empty when the declaration says nothing about the format.
	Mode APIMode
	// Only reports that matching addresses serve no format but Mode, so chat-completions routes of the kind switch to Mode.
	Only bool
	// SignIn reports that matching addresses are the kind's sign-in backend, which receives none of the API-key-only headers.
	SignIn bool
	// Base rewrites a matching address into the base URL requests go to, or is nil to send requests to the address as written.
	Base func(address string) string
	// Private reports that the declaration holds only for the kind's own routes: Claim ignores it, so it claims no address for the kind.
	Private bool
}

// claims reports whether e claims the addresses it matches for its kind: it is not private and sets a format or a base.
func (e Endpoint) claims() bool {
	return !e.Private && (e.Mode != "" || e.Base != nil)
}

// keys returns the hosts, domains and path endings e claims, each named for a registration error.
func (e Endpoint) keys() []string {
	if !e.claims() {
		return nil
	}
	var keys []string
	for _, host := range e.Hosts {
		keys = append(keys, "host "+httpx.BaseHost(host))
	}
	for _, domain := range e.Domains {
		keys = append(keys, "domain "+strings.TrimRight(strings.ToLower(strings.TrimSpace(domain)), "."))
	}
	for _, path := range e.Paths {
		keys = append(keys, "path ending "+path)
	}
	return keys
}

// exclusive panics when two kinds of specs claim the same host, domain or path ending, because which of them speaks for the address would
// otherwise depend on the order plugins register in.
func exclusive(specs []Spec) {
	owners := map[string]string{}
	for _, spec := range specs {
		for _, endpoint := range spec.Endpoints {
			for _, key := range endpoint.keys() {
				if owner, taken := owners[key]; taken && owner != spec.Name {
					panic(fmt.Sprintf("provider: kinds %s and %s both claim the %s", owner, spec.Name, key))
				}
				owners[key] = spec.Name
			}
		}
	}
}

// specificity ranks a matching Endpoint: an exact host outranks a domain, a longer domain or path ending outranks a shorter one, and a
// declaration that also needed Match outranks one that did not.
type specificity struct {
	host, domain, path int
	matched            bool
}

// compare orders s against other by specificity.
func (s specificity) compare(other specificity) int {
	return cmp.Or(cmp.Compare(s.host, other.host), cmp.Compare(s.domain, other.domain), cmp.Compare(s.path, other.path),
		cmp.Compare(btoi(s.matched), btoi(other.matched)))
}

// btoi returns 1 for true and 0 for false.
func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// matches reports whether address matches e and how specific the match is.
func (e Endpoint) matches(address string) (specificity, bool) {
	var rank specificity
	if len(e.Hosts) == 0 && len(e.Domains) == 0 && len(e.Paths) == 0 && e.Match == nil {
		return rank, false
	}
	if len(e.Hosts) > 0 || len(e.Domains) > 0 {
		host := httpx.BaseHost(address)
		if host == "" {
			return rank, false
		}
		if slices.ContainsFunc(e.Hosts, func(name string) bool { return httpx.BaseHost(name) == host }) {
			rank.host = 2
		} else {
			for _, domain := range e.Domains {
				rank.domain = max(rank.domain, hostClaim(address, domain))
			}
			if rank.domain == 0 {
				return rank, false
			}
			rank.host = 1
		}
	}
	if len(e.Paths) > 0 {
		path := httpx.BasePath(strings.TrimRight(pyLower(jsonx.PyStrip(address)), "/"))
		for _, ending := range e.Paths {
			if strings.HasSuffix(path, ending) {
				rank.path = max(rank.path, len(ending))
			}
		}
		if rank.path == 0 {
			return rank, false
		}
	}
	if e.Match != nil {
		if !e.Match(address) {
			return rank, false
		}
		rank.matched = true
	}
	return rank, true
}

// Claim is what the registered provider kinds declare about an address.
type Claim struct {
	// Mode is the request format the address requires, or chat completions, the format a self-hosted OpenAI-compatible server speaks,
	// when no kind declares one.
	Mode APIMode
	// Kind is the provider kind whose declaration set Mode, and Claimed reports whether one did.
	Kind    Spec
	Claimed bool
	// SignIn reports whether a kind declares the address as its sign-in backend.
	SignIn bool
	// Base rewrites the address into the base URL requests go to, or is nil when no kind declares a rewrite.
	Base func(address string) string
}

// Claim folds the Endpoints every registered kind declares for address, leaving out private ones. Each part of the answer comes from the
// most specific matching declaration that sets it. Two kinds never claim the same host, domain or path ending (the registry refuses
// that), and between equally specific declarations of two kinds the kind whose name sorts first speaks, so the order plugins register in
// never changes an answer.
func (r *Registry) Claim(address string) Claim {
	r.kinds()
	claim := Claim{Mode: ModeChatCompletions}
	var moded, based specificity
	var baser string
	for _, spec := range r.Specs() {
		for _, endpoint := range spec.Endpoints {
			if endpoint.Private {
				continue
			}
			rank, ok := endpoint.matches(address)
			if !ok {
				continue
			}
			if endpoint.Mode != "" && (!claim.Claimed || outranks(rank, spec.Name, moded, claim.Kind.Name)) {
				claim.Mode, claim.Kind, claim.Claimed, moded = endpoint.Mode, spec, true, rank
			}
			if endpoint.Base != nil && (claim.Base == nil || outranks(rank, spec.Name, based, baser)) {
				claim.Base, based, baser = endpoint.Base, rank, spec.Name
			}
			claim.SignIn = claim.SignIn || endpoint.SignIn
		}
	}
	return claim
}

// outranks reports whether the declaration of kind with rank speaks over the one of other with best: the more specific one does, and of
// two equally specific declarations of different kinds, the kind whose name sorts first. Of one kind's own, the first declared speaks.
func outranks(rank specificity, kind string, best specificity, other string) bool {
	if order := rank.compare(best); order != 0 {
		return order > 0
	}
	return kind < other
}

// only returns the format s declares as the only one address serves, or empty when it declares none.
func (s Spec) only(address string) APIMode {
	var mode APIMode
	var best specificity
	for _, endpoint := range s.Endpoints {
		if !endpoint.Only || endpoint.Mode == "" {
			continue
		}
		if rank, ok := endpoint.matches(address); ok && (mode == "" || rank.compare(best) > 0) {
			mode, best = endpoint.Mode, rank
		}
	}
	return mode
}

// signIn reports whether s declares address as its sign-in backend.
func (s Spec) signIn(address string) bool {
	return slices.ContainsFunc(s.Endpoints, func(endpoint Endpoint) bool {
		if !endpoint.SignIn {
			return false
		}
		_, ok := endpoint.matches(address)
		return ok
	})
}

// KnownMode reports whether mode is a supported API mode setting value.
func KnownMode(mode string) bool {
	switch APIMode(mode) {
	case ModeChatCompletions, ModeAnthropicMessages, ModeCodexResponses, ModeGeminiNative, ModeBedrockConverse, ModeCodexAppServer:
		return true
	}
	return false
}

// pyLower lowercases text like Python's str.lower, mapping the dotted capital I to i followed by a combining dot.
func pyLower(text string) string {
	return strings.ToLower(strings.ReplaceAll(text, "\u0130", "i\u0307"))
}
