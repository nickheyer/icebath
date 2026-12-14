package tools

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/web"
)

var privateSuffixes = []string{".localhost", ".local", ".lan", ".internal"}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// urlBody matches the remainder of a URL literal up to its terminating quote, bracket, or whitespace.
const urlBody = "(?=[^\\s'\"`)\\]<>])(?:[^\\s'\"`)\\[\\]<>]*\\[[^\\s'\"`)\\[\\]<>]*\\])?[^\\s'\"`)\\]<>]*"

var (
	jsURLLiteral   = regexp2.MustCompile(`https?://`+urlBody, regexp2.IgnoreCase)
	urlOrRelative  = regexp2.MustCompile(`(?:https?://|(?<![\w:/\\])[/\\]{2,}(?=[^/\\\s]))`+urlBody, regexp2.IgnoreCase)
	urlBodyAt      = regexp2.MustCompile(`\G`+urlBody, regexp2.None)
	userinfoTailAt = regexp2.MustCompile("\\G[^\\s'\"`/?#\\\\]*@", regexp2.None)
	literalHead    = regexp.MustCompile(`^(?i:(?:https?:)?[/\\]+)`)
)

// policyError constructs a blocked URL error result with optional metadata.
func policyError(message string, extra map[string]any) map[string]any {
	out := map[string]any{"success": false, "error": message}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// privateIP reports whether host is a private, loopback, link-local, or CGNAT IP address, excluding local DNS proxy fake IPs.
func privateIP(cfg *config.Config, host string) (private, ok bool) {
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return false, false
	}
	ip = ip.Unmap()
	if web.FakeIP(cfg, ip) {
		return false, true
	}
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.Is4() && cgnat.Contains(ip), true
}

// urlPrivate reports whether raw's host is or resolves to a private, LAN, loopback, or CGNAT address.
func urlPrivate(cfg *config.Config, raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		log.Debug().Str("url", raw).Err(err).Msg("URL-privacy check failed")
		return false
	}
	hostname := strings.TrimRight(strings.ToLower(u.Hostname()), ".")
	if hostname == "" {
		return false
	}
	if private, ok := privateIP(cfg, hostname); ok {
		return private
	}
	if hostname == "localhost" {
		return true
	}
	for _, suffix := range privateSuffixes {
		if strings.HasSuffix(hostname, suffix) {
			return true
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	addresses, err := net.DefaultResolver.LookupHost(ctx, hostname)
	if err != nil {
		return false
	}
	for _, address := range addresses {
		if private, _ := privateIP(cfg, address); private {
			return true
		}
	}
	return false
}

// localBackend reports whether both the browser and terminal run locally without an attached CDP endpoint.
func (r *registrant) localBackend(cfg *config.Config) bool {
	if r.overrideRaw(cfg) != "" {
		return false
	}
	if cloud, err := r.browser.Cloud(cfg); err != nil || cloud != nil {
		return false
	}
	backend := strings.ToLower(strings.TrimSpace(cfg.GetString(terminalconfig.Backend)))
	return backend == "local" || backend == ""
}

// routesLocally reports whether a private URL should route to the local sidecar browser alongside a cloud browser.
func (r *registrant) routesLocally(cfg *config.Config, raw string) (bool, error) {
	if r.overrideRaw(cfg) != "" {
		return false, nil
	}
	cloud, err := r.browser.Cloud(cfg)
	if err != nil {
		return false, err
	}
	return cloud != nil && localForPrivate(cfg) && urlPrivate(cfg, raw), nil
}

// secretURL blocks URLs containing an API key, token, or stored profile secret.
func secretURL(cfg *config.Config, raw string) map[string]any {
	if web.CarriesSecret(cfg, raw) {
		return policyError("Blocked: URL contains what appears to be an API key or token. Secrets must not be sent in URLs.", nil)
	}
	return nil
}

func allowedBrowserScheme(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "about:blank" || strings.HasPrefix(trimmed, "about:blank#") {
		return "about", true
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return scheme, false
	}
	if u.Host == "" {
		return "", false
	}
	return scheme, true
}

// policyError checks URL scheme, cloud metadata, private address restrictions, and configured website policies for raw.
func (r *registrant) policyError(cfg *config.Config, raw string, local bool) map[string]any {
	scheme, ok := allowedBrowserScheme(raw)
	if !ok {
		if scheme == "" {
			return policyError("Blocked: URL must use http:// or https://", nil)
		}
		return policyError(fmt.Sprintf("Blocked: unsupported URL scheme %q (only http:// and https:// are allowed)", scheme), nil)
	}
	if scheme == "about" {
		return nil
	}
	if web.AlwaysBlocked(raw) {
		return policyError("Blocked: URL targets a cloud metadata endpoint", nil)
	}
	if !r.localBackend(cfg) && !local && !privateURLs(cfg) && !web.SafeFor(cfg, raw, false) {
		return policyError("Blocked: URL targets a private or internal address", nil)
	}
	if block := web.Blocked(cfg, raw); block != nil {
		return policyError(block.Message, map[string]any{"blocked_by_policy": map[string]any{"host": block.Host, "rule": block.Rule, "source": block.Source}})
	}
	return nil
}

// urlSafety validates raw against secret and URL policies, relaxing only private-address checks when local is true.
func (r *registrant) urlSafety(cfg *config.Config, raw string, local bool) map[string]any {
	refused := secretURL(cfg, raw)
	if refused == nil {
		raw = web.NormalizeURL(raw)
		refused = secretURL(cfg, raw)
	}
	if refused != nil {
		return refused
	}
	return r.policyError(cfg, raw, local)
}

// guardActive reports whether the private-network CDP guard applies (remote/cloud backend with private URLs disallowed).
func (r *registrant) guardActive(cfg *config.Config) bool {
	return !r.localBackend(cfg) && !privateURLs(cfg)
}

// blocked reports whether raw targets cloud metadata or fails the private-address check.
func blocked(cfg *config.Config, raw string) bool {
	return web.AlwaysBlocked(raw) || !web.SafeFor(cfg, raw, privateURLs(cfg))
}

// urlLiterals extracts HTTP/HTTPS literals (and optionally scheme-relative ones) from text, stripping userinfo when present.
func urlLiterals(text string, relative bool) []string {
	re := jsURLLiteral
	if relative {
		re = urlOrRelative
	}
	runes := []rune(text)
	var found []string
	m, _ := re.FindRunesMatch(runes)
	for m != nil {
		lit := m.String()
		found = append(found, lit)
		head := literalHead.FindString(lit)
		end := m.RuneIndex + m.RuneLength
		if !strings.ContainsAny(lit[len(head):], `/?#\`) {
			if tail, _ := userinfoTailAt.FindRunesMatchStartingAt(runes, end); tail != nil {
				if host, _ := urlBodyAt.FindRunesMatchStartingAt(runes, tail.RuneIndex+tail.RuneLength); host != nil {
					found = append(found, head+host.String())
				}
			}
		}
		m, _ = re.FindNextMatch(m)
	}
	out := make([]string, len(found))
	for i, lit := range found {
		out[i] = strings.TrimRight(lit, ".,;")
	}
	return out
}

// metadataLiteral reports whether literal targets a cloud metadata endpoint.
func metadataLiteral(literal string) bool {
	if !strings.HasPrefix(literal, "/") && !strings.HasPrefix(literal, `\`) {
		return web.AlwaysBlocked(literal)
	}
	return web.MetadataLiteral(literal)
}

// scriptTargets returns the first HTTP/HTTPS literal in expression rejected by refused, or "".
func scriptTargets(expression string, refused func(string) bool) string {
	for _, candidate := range urlLiterals(expression, false) {
		if refused(candidate) {
			return candidate
		}
	}
	return ""
}
