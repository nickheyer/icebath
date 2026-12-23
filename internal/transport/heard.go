package transport

import (
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// heard indexes the error wording registered provider kinds declare, by the failure each piece reports.
type heard struct {
	phrases map[provider.Reason][]string
	codes   map[provider.Reason]map[string]bool
	details map[provider.Reason]map[string]bool
	// Phrases that also arrive with failures of another kind.
	unverified []string
}

// hear folds the wording the kinds of registry declare. A nil registry declares none.
func hear(registry *provider.Registry) heard {
	h := heard{phrases: map[provider.Reason][]string{}, codes: map[provider.Reason]map[string]bool{},
		details: map[provider.Reason]map[string]bool{}}
	if registry == nil {
		return h
	}
	for _, wording := range registry.Wording() {
		h.phrases[wording.Reason] = append(h.phrases[wording.Reason], wording.Phrases...)
		for _, code := range wording.Codes {
			if h.codes[wording.Reason] == nil {
				h.codes[wording.Reason] = map[string]bool{}
			}
			h.codes[wording.Reason][strings.ToLower(code)] = true
		}
		for _, detail := range wording.Details {
			if h.details[wording.Reason] == nil {
				h.details[wording.Reason] = map[string]bool{}
			}
			h.details[wording.Reason][detail] = true
		}
		if wording.Unverified {
			h.unverified = append(h.unverified, wording.Phrases...)
		}
	}
	return h
}

// says reports whether the message holds one of phrases, or a phrase a registered kind declares for reason.
func (c *classing) says(reason provider.Reason, phrases []string) bool {
	return c.has(phrases) || c.has(c.heard.phrases[reason])
}

// coded reports whether the error code is one of codes, or one a registered kind declares for reason.
func (c *classing) coded(reason provider.Reason, codes map[string]bool) bool {
	return c.code != "" && (codes[c.code] || c.heard.codes[reason][c.code])
}

// walled reports whether text holds one of phrases or billing wording a registered kind declares.
func (c *classing) walled(text string, phrases []string) bool {
	return containsAny(text, phrases...) || containsAny(text, c.heard.phrases[provider.ReasonBilling]...)
}

// detailed reports whether an entry of the error body's details list gives a reason a registered kind declares for reason.
func (c *classing) detailed(reason provider.Reason) bool {
	details, _ := errorObject(c.body)["details"].([]any)
	for _, detail := range details {
		if entry, ok := detail.(map[string]any); ok && c.heard.details[reason][Text(entry["reason"])] {
			return true
		}
	}
	return false
}

// declared returns the verdict for any other code or phrase a registered kind declares, trying reasons in name order so the answer never
// depends on the order plugins register in.
func (c *classing) declared() (verdict, bool) {
	for _, reason := range slices.Sorted(maps.Keys(c.heard.codes)) {
		if c.code != "" && c.heard.codes[reason][c.code] {
			return verdictOf(reason), true
		}
	}
	for _, reason := range slices.Sorted(maps.Keys(c.heard.phrases)) {
		if c.has(c.heard.phrases[reason]) {
			return verdictOf(reason), true
		}
	}
	return verdict{}, false
}
