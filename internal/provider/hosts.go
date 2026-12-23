package provider

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// ByHost returns the first registered Spec claiming host (checking Hostnames, Claims, BaseURL, then MetadataHostnames, preferring the
// longest matching domain).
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

// closest returns the first Spec matching host by the longest domain suffix.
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

// hostClaim returns the length of domain if it matches host, or 0 otherwise.
func hostClaim(host, domain string) int {
	if !httpx.BaseHostMatches(host, domain) {
		return 0
	}
	return len(strings.TrimRight(strings.TrimSpace(domain), "."))
}
