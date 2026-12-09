package provider

import (
	"cmp"
	"strings"
	"unicode"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Billing returns where the route's account adds credit: the vendor for the route's kind, otherwise the vendor that any kind lists for the
// route's host. Otherwise it returns only the provider's name as the label, without a page
func (r *Registry) Billing(route Route) Billing {
	host := httpx.BaseHost(route.BaseURL)
	matches := func(spec Spec, entry Billing) bool {
		if len(entry.Hosts) == 0 {
			return host != "" && host == httpx.BaseHost(spec.BaseURL)
		}
		for _, claimed := range entry.Hosts {
			if httpx.BaseHostMatches(route.BaseURL, claimed) {
				return true
			}
		}
		return false
	}
	own, _ := r.RouteSpec(route)
	for _, entry := range own.Billing {
		if len(entry.Hosts) == 0 || matches(own, entry) {
			return entry
		}
	}
	for _, spec := range r.Specs() {
		for _, entry := range spec.Billing {
			if matches(spec, entry) {
				return entry
			}
		}
	}
	words := strings.Fields(strings.NewReplacer("_", " ", "-", " ").Replace(cmp.Or(route.Provider, route.Spec)))
	for i, word := range words {
		runes := []rune(word)
		runes[0] = unicode.ToUpper(runes[0])
		words[i] = string(runes)
	}
	return Billing{Label: cmp.Or(strings.Join(words, " "), "your provider")}
}
