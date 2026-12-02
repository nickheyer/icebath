package web

import (
	"cmp"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Why the website blocklist refuses a URL
type Block struct {
	URL  string
	Host string
	Rule string
	// Where the rule comes from: config, or the file that holds it
	Source  string
	Message string
}

// Rule of the blocklist: the site it matches, where it comes from, and the rule as a person is told it, which is the entry of the settings
// as they write it, ${NAME} and all, where that names a variable
type rule struct {
	pattern, source, shown string
}

// Rule of the blocklist refusing the URL, nil when it is allowed or the blocklist is off. A shared file that cannot be read adds no rules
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

// Rules of the settings, then of each shared file, each once. An entry of the settings and a file they name are told as the settings write
// them, never with the value of a variable they name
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

// Items of the list setting under the key as the settings write them
func writtenItems(cfg *config.Config, key string) []string {
	return cast.ToStringSlice(cfg.Written(key))
}

// Site a rule names, a host, a URL, or a host and path, as a lower case host without www. Empty for a blank line or a comment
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

// Whether a host falls under a rule: a *. rule as a glob, a site and every subdomain of it otherwise
func matches(host, pattern string) bool {
	if strings.HasPrefix(pattern, "*.") {
		ok, err := path.Match(pattern, host)
		return err == nil && ok
	}
	return host == pattern || strings.HasSuffix(host, "."+pattern)
}

// Host of a URL, or of a bare host and path
func urlHost(raw string) string {
	host, _ := hostOf(raw)
	if host == "" && !strings.Contains(raw, "://") {
		host, _ = hostOf("//" + raw)
	}
	return bare(host)
}
