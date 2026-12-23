package web

import (
	"cmp"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Block describes why the website blocklist rejected a URL.
type Block struct {
	URL  string
	Host string
	Rule string
	// Rule origin ("config" or the blocklist file path)
	Source  string
	Message string
}

// rule pairs a normalized domain pattern with its source and unexpanded display text.
type rule struct {
	pattern, source, shown string
}

// Blocked returns the blocklist rule matching raw, or nil if allowed or disabled. Unreadable shared files are skipped.
func Blocked(cfg *config.Config, raw string) *Block {
	if !cfg.GetBool(webconfig.BlocklistEnabled) {
		return nil
	}
	host := urlHost(raw)
	if host == "" {
		return nil
	}
	for _, rule := range rules(cfg) {
		if matches(host, rule.pattern) {
			return &Block{URL: raw, Host: host, Rule: rule.shown, Source: rule.source,
				Message: fmt.Sprintf("Blocked by website policy: '%s' matched rule '%s' from %s", host, rule.shown, rule.source)}
		}
	}
	return nil
}

// rules collects unique rules from config domains followed by shared files, preserving ${VAR} placeholders for display.
func rules(cfg *config.Config) []rule {
	var out []rule
	add := func(pattern, source, shown string) {
		pattern = siteOf(pattern)
		if pattern == "" || slices.ContainsFunc(out, func(r rule) bool { return r.pattern == pattern && r.source == source }) {
			return
		}
		out = append(out, rule{pattern, source, cmp.Or(shown, pattern)})
	}
	domains, writtenDomains := cfg.GetStringSlice(webconfig.BlocklistDomains), writtenItems(cfg, webconfig.BlocklistDomains)
	for i, domain := range domains {
		shown := ""
		if len(writtenDomains) == len(domains) && config.Referencing(writtenDomains[i]) {
			shown = strings.TrimSpace(writtenDomains[i])
		}
		add(domain, "config", shown)
	}
	files, writtenFiles := cfg.GetStringSlice(webconfig.BlocklistSharedFiles), writtenItems(cfg, webconfig.BlocklistSharedFiles)
	for i, file := range files {
		if file = strings.TrimSpace(file); file == "" {
			continue
		}
		source := fsx.ExpandHome(file)
		if len(writtenFiles) == len(files) && config.Referencing(writtenFiles[i]) {
			source = strings.TrimSpace(writtenFiles[i])
		}
		data, err := os.ReadFile(fsx.ExpandHome(file))
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(strings.TrimPrefix(string(data), "\uFEFF"), "\n") {
			add(strings.TrimRight(line, "\r"), source, "")
		}
	}
	return out
}

// writtenItems returns the unexpanded string slice configured for key.
func writtenItems(cfg *config.Config, key string) []string {
	return cast.ToStringSlice(cfg.Written(key))
}

// siteOf normalizes a domain, host/path, or URL rule to a lowercase hostname without "www.". Returns empty for blank or comment lines.
func siteOf(entry string) string {
	value := strings.ToLower(strings.TrimSpace(entry))
	if value == "" || strings.HasPrefix(value, "#") {
		return ""
	}
	if strings.Contains(value, "://") {
		_, netloc, rest, _, _ := cut(value)
		value = cmp.Or(netloc, rest)
	}
	host, _, _ := strings.Cut(value, "/")
	return strings.TrimPrefix(strings.TrimRight(strings.TrimSpace(host), "."), "www.")
}

// matches reports whether host satisfies pattern (glob for "*." prefixes, exact host or subdomain otherwise).
func matches(host, pattern string) bool {
	if strings.HasPrefix(pattern, "*.") {
		ok, err := path.Match(pattern, host)
		return err == nil && ok
	}
	return host == pattern || strings.HasSuffix(host, "."+pattern)
}

// urlHost extracts the normalized hostname from a URL or bare host/path.
func urlHost(raw string) string {
	host, _ := hostOf(raw)
	if host == "" && !strings.Contains(raw, "://") {
		host, _ = hostOf("//" + raw)
	}
	return bare(host)
}
