package tools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/web/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

const (
	indexFile = "extract-index.json"
	// maxIndexed caps the number of cached pages retained in the index.
	maxIndexed = 500
)

// entry represents a cached page record in the extract index.
type entry struct {
	URL     string  `json:"url"`
	File    string  `json:"file"`
	Title   string  `json:"title"`
	Fetched float64 `json:"fetched_at"`
	SHA256  string  `json:"content_sha256"`
	// Final URL after redirects, if different from URL.
	Final string `json:"final_url,omitempty"`
}

// cacheDir returns and creates the profile's web cache directory.
func cacheDir(cfg *config.Config) (string, error) {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "web")
	return dir, os.MkdirAll(dir, 0o755)
}

// slugChars matches each character a host slug replaces with a dash, compiled on first use.
var slugChars = lazyRegexp(`[^A-Za-z0-9._-]`)

// hostSlug returns a filesystem-safe slug for raw's hostname, defaulting to "page".
func hostSlug(raw string) string {
	host := "page"
	if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
		host = u.Hostname()
	}
	slug := slugChars().ReplaceAllString(strings.ReplaceAll(host, ":", "_"), "-")
	return cmp.Or(strings.Trim(slug[:min(len(slug), 60)], "-"), "page")
}

// cacheable reports whether caching is enabled and raw is neither local/private nor exempt.
func cacheable(cfg *config.Config, raw string) bool {
	return cfg.GetBool(webconfig.CacheEnabled) && !local(raw) && !exempt(cfg, raw)
}

// local reports whether raw targets a local, private, link-local, or reserved host.
func local(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return true
	}
	host := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || !strings.ContainsAny(host, ".:") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || reserved(ip)
}

// reserved reports whether ip falls in the IPv4 240/4 block or a reserved IPv6 prefix.
func reserved(ip netip.Addr) bool {
	if ip.Is4() {
		return ip.As4()[0] >= 240
	}
	for _, block := range []string{"::/8", "100::/8", "200::/7", "400::/6", "800::/5", "1000::/4", "4000::/3", "6000::/3", "8000::/3", "a000::/3",
		"c000::/3", "e000::/4", "f000::/5", "f800::/6", "fe00::/9"} {
		if netip.MustParsePrefix(block).Contains(ip) {
			return true
		}
	}
	return false
}

// exempt reports whether raw's host matches any entry in tools.web.cache_exempt_hosts.
func exempt(cfg *config.Config, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.Trim(strings.ToLower(strings.Trim(u.Hostname(), "[]")), ".")
	return host != "" && slices.ContainsFunc(cfg.GetStringSlice(webconfig.CacheExemptHosts), func(pattern string) bool {
		pattern = strings.TrimPrefix(strings.Trim(strings.ToLower(strings.TrimSpace(pattern)), "."), "*.")
		return pattern != "" && (host == pattern || strings.HasSuffix(host, "."+pattern))
	})
}

// digest computes the cache index key for a URL, format, and backend.
func digest(raw, format, backend string) string {
	sum := sha256.Sum256([]byte(raw + "\n" + cmp.Or(format, "markdown") + "\n" + backend))
	return hex.EncodeToString(sum[:])[:16]
}

// contentSum returns the SHA-256 hex digest of BOM-stripped, LF-normalized content.
func contentSum(content string) string {
	sum := sha256.Sum256([]byte(normalLines(content)))
	return hex.EncodeToString(sum[:])
}

func normalLines(content string) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.TrimPrefix(content, "\uFEFF"), "\r\n", "\n"), "\r", "\n")
}

// loadIndex reads the cache index from dir, returning an empty map if missing or invalid (caller holds index lock).
func (r *registrant) loadIndex(dir string) map[string]entry {
	index := map[string]entry{}
	data, err := os.ReadFile(filepath.Join(dir, indexFile))
	if err != nil || json.Unmarshal([]byte(strings.TrimPrefix(string(data), "\uFEFF")), &index) != nil {
		return map[string]entry{}
	}
	return index
}

// indexWait caps how long an index update waits for the cross-process lock.
const indexWait = 5 * time.Second

// lockIndex acquires both in-process and file locks for dir, returning false if the lock times out.
func (r *registrant) lockIndex(dir string) (func(), bool) {
	r.index.Lock()
	release, err := fsx.Lock(context.Background(), filepath.Join(dir, indexFile+".lock"), indexWait)
	if err != nil {
		r.index.Unlock()
		return nil, false
	}
	return func() {
		release()
		r.index.Unlock()
	}, true
}

// saveIndex evicts the oldest entries above maxIndexed and writes the index (caller holds index lock).
func (r *registrant) saveIndex(dir string, index map[string]entry) {
	if len(index) > maxIndexed {
		keys := make([]string, 0, len(index))
		for key := range index {
			keys = append(keys, key)
		}
		slices.SortStableFunc(keys, func(a, b string) int { return cmp.Compare(index[b].Fetched, index[a].Fetched) })
		for _, key := range keys[maxIndexed:] {
			delete(index, key)
		}
	}
	data, err := json.Marshal(index)
	if err != nil {
		return
	}
	fsx.Write(filepath.Join(dir, indexFile), data, 0o600)
}

// cached returns a fresh, checksum-verified cached page if present and redirect targets remain allowed.
func (r *registrant) cached(cfg *config.Config, raw, format, backend string) *web.Page {
	if !cacheable(cfg, raw) {
		return nil
	}
	dir, err := cacheDir(cfg)
	if err != nil {
		return nil
	}
	r.index.Lock()
	page, ok := r.loadIndex(dir)[digest(raw, format, backend)]
	r.index.Unlock()
	if !ok || time.Since(time.Unix(0, int64(page.Fetched*1e9))) >= ttl(cfg) || page.File == "" {
		return nil
	}
	file, err := fsx.Real(page.File)
	if err != nil {
		return nil
	}
	root, err := fsx.Real(dir)
	if err != nil || !fsx.Below(file, root) {
		return nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	content := normalLines(string(data))
	if page.SHA256 != contentSum(content) {
		return nil
	}
	if final := page.Final; final != "" && final != raw && (web.Blocked(cfg, final) != nil || !web.SafeURL(cfg, final)) {
		return nil
	}
	return &web.Page{URL: raw, Title: page.Title, Content: content}
}

// store writes content to the cache and updates the index, returning true on success.
func (r *registrant) store(cfg *config.Config, raw, content, title, format, backend string) bool {
	if content == "" || !cacheable(cfg, raw) || len([]rune(content)) > maxStored {
		return false
	}
	dir, err := cacheDir(cfg)
	if err != nil {
		return false
	}
	key := digest(raw, format, backend)
	file := filepath.Join(dir, hostSlug(raw)+"-"+key+".cache.md")
	if fsx.Write(file, []byte(content), 0o600) != nil {
		return false
	}
	unlock, ok := r.lockIndex(dir)
	if !ok {
		return false
	}
	defer unlock()
	index := r.loadIndex(dir)
	index[key] = entry{URL: raw, File: file, Title: title, Fetched: float64(time.Now().UnixNano()) / 1e9, SHA256: contentSum(content)}
	r.saveIndex(dir, index)
	return true
}

// redirected records the final post-redirect URL on an existing cache entry.
func (r *registrant) redirected(cfg *config.Config, raw, final, content, format, backend string) {
	dir, err := cacheDir(cfg)
	if err != nil {
		return
	}
	unlock, ok := r.lockIndex(dir)
	if !ok {
		return
	}
	defer unlock()
	index := r.loadIndex(dir)
	key := digest(raw, format, backend)
	page, ok := index[key]
	if !ok || page.SHA256 != contentSum(content) {
		return
	}
	page.Final = final
	index[key] = page
	r.saveIndex(dir, index)
}
