package provider

import (
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// ByHost returns the kind that claims the host, given as a host name or an address: the kind whose Hostnames hold the host or a domain
// above it, else the kind whose Claims says the host is its own, else the kind whose own address is there, else the kind whose
// MetadataHostnames are. The closest domain wins, then the kind registered first. false when no kind claims the host
func (r *Registry) ByHost(host string) (Spec, bool) {
	host = httpx.BaseHost(host)
	if host == "" {
		return Spec{}, false
	}
	specs := r.Specs()
	if spec, ok := closest(specs, host, func(spec Spec) []string { return spec.Hostnames }); ok {
		return spec, true
	}
	for _, spec := range specs {
		if spec.Claims != nil && spec.Claims(host) {
			return spec, true
		}
	}
	steps := []func(spec Spec) []string{
		func(spec Spec) []string {
			if spec.Own() {
				return nil
			}
			return []string{httpx.BaseHost(spec.BaseURL)}
		},
		func(spec Spec) []string { return spec.MetadataHostnames },
	}
	for _, domains := range steps {
		if spec, ok := closest(specs, host, domains); ok {
			return spec, true
		}
	}
	return Spec{}, false
}

// closest returns the kind with the domain closest to the host among the domains each kind gives that hold it, the kind registered first
// on a tie. false when none holds the host
func closest(specs []Spec, host string, domains func(spec Spec) []string) (Spec, bool) {
	best, near := -1, 0
	for i, spec := range specs {
		for _, domain := range domains(spec) {
			if n := hostClaim(host, domain); n > near {
				best, near = i, n
			}
		}
	}
	if best < 0 {
		return Spec{}, false
	}
	return specs[best], true
}

// hostClaim returns how close a domain is to a host it holds, the length of the domain, and 0 when the domain does not hold the host.
func hostClaim(host, domain string) int {
	if !httpx.BaseHostMatches(host, domain) {
		return 0
	}
	return len(strings.TrimRight(strings.TrimSpace(domain), "."))
}
