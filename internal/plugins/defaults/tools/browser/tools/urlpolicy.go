package tools

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

// cgnat returns 100.64.0.0/10, the shared address space of carrier-grade NAT.
func cgnat() netip.Prefix { return netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64, 0, 0}), 10) }

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// lazyRegexp2 compiles expr with regexp2 and options the first time it is asked for and returns that regexp on every call.
func lazyRegexp2(expr string, options regexp2.RegexOptions) func() *regexp2.Regexp {
	return sync.OnceValue(func() *regexp2.Regexp { return regexp2.MustCompile(expr, options) })
}

// urlBody matches the remainder of a URL literal up to its terminating quote, bracket, or whitespace.
const urlBody = "(?=[^\\s'\"`)\\]<>])(?:[^\\s'\"`)\\[\\]<>]*\\[[^\\s'\"`)\\[\\]<>]*\\])?[^\\s'\"`)\\]<>]*"

// The patterns urlLiterals reads URL literals with. Outside the RE2 and ECMAScript modes regexp2 keeps \s and \w as categories, so
// case folding walks only the few single characters of each class.
var (
	jsURLLiteral   = lazyRegexp2(`https?://`+urlBody, regexp2.IgnoreCase)
	urlOrRelative  = lazyRegexp2(`(?:https?://|(?<![\w:/\\])[/\\]{2,}(?=[^/\\\s]))`+urlBody, regexp2.IgnoreCase)
	urlBodyAt      = lazyRegexp2(`\G`+urlBody, regexp2.None)
	userinfoTailAt = lazyRegexp2("\\G[^\\s'\"`/?#\\\\]*@", regexp2.None)
	literalHead    = lazyRegexp(`^(?i:(?:https?:)?[/\\]+)`)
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
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.Is4() && cgnat().Contains(ip), true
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
	if web.PrivateName(hostname) {
		return true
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

// policyError checks URL scheme, cloud metadata, private address restrictions, and configured website policies for raw.
func (r *registrant) policyError(cfg *config.Config, raw string, local bool) map[string]any {
	localBackend := r.localBackend(cfg)
	refused := web.Navigation(cfg, raw, web.Policy{
		Private: local || localBackend || privateURLs(cfg),
		Remote:  !local && !localBackend,
	})
	if refused == nil {
		return nil
	}
	var extra map[string]any
	if refused.Block != nil {
		extra = map[string]any{"blocked_by_policy": map[string]any{"host": refused.Block.Host, "rule": refused.Block.Rule, "source": refused.Block.Source}}
	}
	return policyError(refused.Message, extra)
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

// navChecker returns a URL policy checker bound to cfg and the route's local flag.
func (r *registrant) navChecker(cfg *config.Config, local bool) func(string) map[string]any {
	return func(raw string) map[string]any {
		return r.urlSafety(cfg, raw, local)
	}
}

// guardActive reports whether the private-network CDP guard applies (remote/cloud backend with private URLs disallowed).
func (r *registrant) guardActive(cfg *config.Config) bool {
	return !r.localBackend(cfg) && !privateURLs(cfg)
}

// blocked reports whether raw targets cloud metadata or fails the private-address check.
func blocked(cfg *config.Config, raw string) bool {
	if web.AlwaysBlocked(raw) {
		return true
	}
	if privateURLs(cfg) {
		return false
	}
	if u, err := url.Parse(strings.TrimSpace(raw)); err == nil && web.PrivateName(u.Hostname()) {
		return true
	}
	return web.Judge(cfg, raw, web.Policy{Private: false, Remote: true}) != nil
}

// urlLiterals extracts HTTP/HTTPS literals (and optionally scheme-relative ones) from text, stripping userinfo when present.
func urlLiterals(text string, relative bool) []string {
	pattern := jsURLLiteral
	if relative {
		pattern = urlOrRelative
	}
	re := pattern()
	lead, tailAt, bodyAt := literalHead(), userinfoTailAt(), urlBodyAt()
	runes := []rune(text)
	var found []string
	m, _ := re.FindRunesMatch(runes)
	for m != nil {
		lit := m.String()
		found = append(found, lit)
		head := lead.FindString(lit)
		end := m.RuneIndex + m.RuneLength
		if !strings.ContainsAny(lit[len(head):], `/?#\`) {
			if tail, _ := tailAt.FindRunesMatchStartingAt(runes, end); tail != nil {
				if host, _ := bodyAt.FindRunesMatchStartingAt(runes, tail.RuneIndex+tail.RuneLength); host != nil {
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
