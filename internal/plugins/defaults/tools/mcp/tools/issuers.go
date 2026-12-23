package tools

import (
	"cmp"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
)

// issuers are the authorization servers known to depart from the strict MCP sign-in rules. Each entry is matched against the issuer a
// sign-in discovers, exactly, so a server on any other address keeps the strict rules.
var issuers = []mcp.Issuer{
	// Google's sign-in server advertises iss in its metadata but leaves it out of redirects, grants a refresh token only for an
	// offline request with consent, and serves its token and device endpoints from googleapis.com.
	{URL: "https://accounts.google.com", Unnamed: true, Offline: true, Sites: []string{"googleapis.com"}},
	// Figma's sign-in server advertises iss in its metadata but leaves it out of redirects.
	{URL: "https://api.figma.com", Unnamed: true},
	// monday.com's path-scoped sign-in server names its bare origin as iss in redirects.
	{URL: "https://auth.monday.com/mcp", Origin: true},
	// Microsoft Entra's multi-tenant sign-in servers publish one {tenantid} template as their issuer, redirects name the tenant, and
	// device sign-in asks the person to approve on microsoft.com.
	{URL: "https://login.microsoftonline.com/{tenantid}/v2.0",
		Servers: []string{"https://login.microsoftonline.com/common/v2.0", "https://login.microsoftonline.com/organizations/v2.0"},
		Sites:   []string{"microsoft.com"}},
}

// signin returns the sign-in configuration for s: its own settings, the authorization servers known to depart from the strict rules,
// and for a server of the profile what the shipped or configured catalog entry at the same address declares for each field its settings
// leave open (the client name and scopes the server accepts, and how its client authenticates).
func (p *pool) signin(s *spec) mcp.OAuthConfig {
	signin := s.OAuth
	signin.HTTPTimeout = min(cmp.Or(s.ConnectTimeout, 30*time.Second), 15*time.Second)
	// A server an extension brings signs in only on its own site, unless its OAuth client names the sign-in server it belongs to.
	signin.Sited = s.Extension != ""
	signin.Issuers = issuers
	host := hostname(s.URL)
	if s.Extension != "" || host == "" {
		return signin
	}
	for _, entry := range p.m.catalog.Catalog(p.cfg) {
		if entry.Extension != "" || entry.Problem != "" || entry.Auth.Type != "oauth" || hostname(entry.Launch.URL) != host {
			continue
		}
		declared := func(key string) string {
			if value, ok := entry.Auth.OAuth[key]; ok && value != nil {
				return strings.TrimSpace(fmt.Sprint(value))
			}
			return ""
		}
		if signin.ClientName == "" {
			signin.ClientName = declared("client_name")
		}
		if signin.Scope == "" {
			signin.Scope = declared("scope")
		}
		if method := declared("token_endpoint_auth_method"); method != "" && signin.AuthMethod == "none" && signin.ClientSecret == "" {
			signin.AuthMethod = method
		}
		break
	}
	return signin
}

// hostname returns the lower-cased host of address without a trailing dot, or "" when address has none.
func hostname(address string) string {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
}
