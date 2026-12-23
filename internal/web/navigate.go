package web

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// privateSuffixes lists host suffixes reserved for local or internal networks.
var privateSuffixes = []string{".localhost", ".local", ".lan", ".internal"}

// PrivateName reports whether hostname is localhost or ends with a private-network suffix.
func PrivateName(hostname string) bool {
	hostname = bare(hostname)
	if hostname == "localhost" {
		return true
	}
	return slices.ContainsFunc(privateSuffixes, func(suffix string) bool {
		return strings.HasSuffix(hostname, suffix)
	})
}

// Navigation validates a browser navigation URL against scheme, host presence, the cloud metadata floor,
// private-address policy, and the website blocklist.
func Navigation(cfg *config.Config, raw string, p Policy) *Refusal {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "about:blank" || strings.HasPrefix(trimmed, "about:blank#") {
		return nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" {
		return &Refusal{Reason: "scheme", Message: "Blocked: URL must use http:// or https://"}
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return &Refusal{Reason: "scheme", Message: fmt.Sprintf("Blocked: unsupported URL scheme %q (only http:// and https:// are allowed)", scheme)}
	}
	if parsed.Host == "" {
		return &Refusal{Reason: "empty_host", Message: "Blocked: URL is missing a host"}
	}
	if AlwaysBlocked(trimmed) {
		return &Refusal{Reason: "metadata", Message: "Blocked: URL targets a cloud metadata endpoint"}
	}
	hostname, err := hostOf(trimmed)
	if err != nil || hostname == "" {
		return &Refusal{Reason: "empty_host", Message: "Blocked: URL is missing a host"}
	}
	if !p.Private {
		if PrivateName(hostname) || Judge(cfg, trimmed, p) != nil {
			return &Refusal{Reason: "private", Message: "Blocked: URL targets a private or internal address"}
		}
	}
	if block := Blocked(cfg, trimmed); block != nil {
		return &Refusal{Reason: "blocklist", Message: block.Message, Block: block}
	}
	return nil
}
