package skills

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	skillsShBase    = "https://skills.sh"
	skillsShSearch  = skillsShBase + "/api/search"
	skillsShSitemap = "https://www.skills.sh/sitemap.xml"
	// Substring shared by sitemap shard URLs containing skill entries.
	skillsShShard = "sitemap-skills"
	// Maximum fetch retries per sitemap shard before falling back to partial results.
	catalogRetries = 5
)

// Patterns that read skills.sh pages and sitemaps, then the identifier prefixes and repository skill directories the source recognizes.
var (
	htmlTag         = lazyRegexp(`<[^>]+>`)
	sitemapLoc      = lazyRegexp(`(?i)<loc>([^<]+)</loc>`)
	sitemapSkill    = lazyRegexp(`(?i)^https?://(?:www\.)?skills\.sh/([^/]+)/([^/]+)/([^/]+)/?$`)
	featuredLink    = lazyRegexp(`href=["']/([^"'/]+/[^"'/]+/[^"'/]+)["']`)
	installCommand  = lazyRegexp(`(?i)npx\s+skills\s+add\s+(https?://github\.com/[^\s<]+|[^\s<]+)(?:\s+--skill\s+([^\s<]+))?`)
	pageHeading     = lazyRegexp(`(?is)<h1[^>]*>(.*?)</h1>`)
	proseHeading    = lazyRegexp(`(?is)<div[^>]*class=["'][^"']*prose[^"']*["'][^>]*>.*?<h1[^>]*>(.*?)</h1>`)
	proseParagraph  = lazyRegexp(`(?is)<div[^>]*class=["'][^"']*prose[^"']*["'][^>]*>.*?<p[^>]*>(.*?)</p>`)
	weeklyInstalls  = lazyRegexp(`(?s)Weekly Installs.*?children\\":\\"([0-9.,Kk]+)\\"`)
	auditVerdict    = lazyRegexp(`(?i)(Pass|Warn|Fail)`)
	tokenSeparators = lazyRegexp(`[^a-z0-9/_-]+`)
	// Recognized identifier prefixes for skills.sh, including common typos.
	skillsShPrefixes = []string{"skills-sh/", "skills.sh/", "skils-sh/", "skils.sh/"}
	// Candidate directories where repositories store skills.
	skillsShBases = []string{"skills/", ".agents/skills/", ".claude/skills/"}
)

// stripHTML removes HTML tags from value.
func stripHTML(value string) string {
	return htmlTag().ReplaceAllString(value, "")
}

func md5hex(text string) string {
	return fmt.Sprintf("%x", md5.Sum([]byte(text)))
}

// skillsSh queries skills.sh listings and fetches their backing GitHub repositories.
type skillsSh struct {
	r *run
}

func (s *skillsSh) ID() string { return "skills-sh" }

// skillsShCanonical strips any skills.sh prefix from identifier.
func skillsShCanonical(identifier string) string {
	return stripPrefix(identifier, skillsShPrefixes)
}

func skillsShWrap(canonical string) string {
	return "skills-sh/" + canonical
}

func skillsShURLs(canonical, repo string) map[string]any {
	return map[string]any{"detail_url": skillsShBase + "/" + canonical, "repo_url": "https://github.com/" + repo}
}

func skillsShMeta(canonical, name, description, path string, extra map[string]any) Meta {
	parts := strings.SplitN(canonical, "/", 3)
	if extra == nil {
		extra = map[string]any{}
	}
	return Meta{Name: name, Description: description, Source: "skills.sh", Identifier: skillsShWrap(canonical), Trust: githubTrust(canonical),
		Repo: strings.Join(parts[:min(2, len(parts))], "/"), Path: path, Tags: []string{}, Extra: extra}
}

// Search queries the skills.sh search API, or returns the sitemap catalog when query is empty.
func (s *skillsSh) Search(ctx context.Context, query string, limit int, _ string) []Meta {
	if strings.TrimSpace(query) == "" {
		return s.catalog(ctx, limit)
	}
	key := "skills_sh_search_" + md5hex(fmt.Sprintf("%s|%d", query, limit))
	var cached []Meta
	if s.r.cached(key, cacheTTL, &cached) {
		return head(cached, limit)
	}
	var data struct {
		Skills []json.RawMessage `json:"skills"`
	}
	if !s.r.getJSON(ctx, skillsShSearch, request{query: url.Values{"q": {query}, "limit": {fmt.Sprint(limit)}}}, &data) {
		return nil
	}
	results := []Meta{}
	for _, item := range head(data.Skills, limit) {
		if m := skillsShItem(item); m != nil {
			results = append(results, *m)
		}
	}
	s.r.keep(key, results)
	return results
}

// skillsShItem parses a search result object, returning nil if owner, repo, or skill path is missing.
func skillsShItem(raw json.RawMessage) *Meta {
	var item struct {
		ID       any             `json:"id"`
		Source   any             `json:"source"`
		SkillID  any             `json:"skillId"`
		Installs json.RawMessage `json:"installs"`
		Name     any             `json:"name"`
	}
	if json.Unmarshal(raw, &item) != nil {
		return nil
	}
	canonical, ok := item.ID.(string)
	if !ok || strings.Count(canonical, "/") < 2 {
		source, ok1 := item.Source.(string)
		skill, ok2 := item.SkillID.(string)
		if !ok1 || !ok2 {
			return nil
		}
		canonical = source + "/" + skill
	}
	repo, path, ok := splitRepo(canonical)
	if !ok {
		return nil
	}
	label := ""
	var installs any
	if len(item.Installs) > 0 {
		json.Unmarshal(item.Installs, &installs)
		if n, err := strconv.ParseInt(strings.TrimSpace(string(item.Installs)), 10, 64); err == nil {
			label = " · " + strs.Count(int(n), "install")
		}
	}
	name := path[strings.LastIndex(path, "/")+1:]
	if text, ok := item.Name.(string); ok && text != "" {
		name = text
	}
	extra := skillsShURLs(canonical, repo)
	extra["installs"] = installs
	m := skillsShMeta(canonical, name, "Indexed by skills.sh from "+repo+label, path, extra)
	return &m
}

// sitemap fetches raw XML from address with a guarded GET request.
func sitemap(ctx context.Context, at *reach, raw string, timeout time.Duration) (string, bool) {
	resp := at.guarded(ctx, raw, request{timeout: timeout})
	if !resp.ok() {
		return "", false
	}
	return string(resp.body), true
}

// catalog returns cached or freshly fetched sitemap entries, caching only full shard responses,
// and falling back to featured homepage skills when the sitemap is empty.
func (s *skillsSh) catalog(ctx context.Context, limit int) []Meta {
	const key = "skills_sh_sitemap_v1"
	trim := func(results []Meta) []Meta {
		if limit > 0 {
			return head(results, limit)
		}
		return results
	}
	var cached []Meta
	if s.r.cached(key, cacheTTL, &cached) {
		return trim(cached)
	}
	results, whole := skillsShCatalog(ctx, &s.r.reach, skillsShSitemap)
	if len(results) == 0 {
		return s.featured(ctx, limit)
	}
	if whole {
		s.r.keep(key, results)
	}
	return trim(results)
}

// skillsShCatalog fetches and parses all skill sitemap shards with retries until ctx is canceled.
// whole reports whether the root index and every shard succeeded.
func skillsShCatalog(ctx context.Context, at *reach, address string) (results []Meta, whole bool) {
	root, ok := sitemap(ctx, at, address, 20*time.Second)
	var shards []string
	for _, match := range sitemapLoc().FindAllStringSubmatch(root, -1) {
		if strings.Contains(match[1], skillsShShard) {
			shards = append(shards, strings.TrimSpace(match[1]))
		}
	}
	if !ok || len(shards) == 0 {
		return nil, false
	}
	seen := map[string]bool{}
	results, whole = []Meta{}, true
	for _, shard := range shards {
		var xml string
		var ok bool
		for attempt := 1; attempt <= catalogRetries; attempt++ {
			if xml, ok = sitemap(ctx, at, shard, 30*time.Second); ok || attempt == catalogRetries {
				break
			}
			if !pause(ctx, time.Duration(min(1<<attempt, 8))*time.Second) {
				break
			}
		}
		if !ok {
			whole = false
			continue
		}
		for _, loc := range sitemapLoc().FindAllStringSubmatch(xml, -1) {
			match := sitemapSkill().FindStringSubmatch(strings.TrimSpace(loc[1]))
			if match == nil {
				continue
			}
			repo, skill := match[1]+"/"+match[2], match[3]
			canonical := repo + "/" + skill
			if !seen[canonical] {
				seen[canonical] = true
				results = append(results, skillsShMeta(canonical, skill, "Indexed by skills.sh from "+repo, skill, skillsShURLs(canonical, repo)))
			}
		}
	}
	return results, whole && len(results) > 0
}

// featured returns up to limit featured skills scraped from the skills.sh homepage.
func (s *skillsSh) featured(ctx context.Context, limit int) []Meta {
	const key = "skills_sh_featured"
	var cached []Meta
	if s.r.cached(key, cacheTTL, &cached) {
		return head(cached, limit)
	}
	html, ok := s.r.getText(ctx, skillsShBase, request{})
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	results := []Meta{}
	for _, match := range featuredLink().FindAllStringSubmatch(html, -1) {
		canonical := match[1]
		if seen[canonical] || strings.HasPrefix(canonical, "agents/") || strings.HasPrefix(canonical, "_next/") || strings.HasPrefix(canonical, "api/") {
			continue
		}
		seen[canonical] = true
		if repo, path, ok := splitRepo(canonical); ok {
			results = append(results, skillsShMeta(canonical, path[strings.LastIndex(path, "/")+1:], "Featured on skills.sh from "+repo, path, nil))
			if len(results) >= limit {
				break
			}
		}
	}
	s.r.keep(key, results)
	return results
}

// detail holds parsed metadata from a skill's skills.sh detail page.
type detail struct {
	Repo           string            `json:"repo"`
	InstallSkill   string            `json:"install_skill"`
	PageTitle      string            `json:"page_title"`
	BodyTitle      string            `json:"body_title"`
	BodySummary    string            `json:"body_summary"`
	WeeklyInstalls string            `json:"weekly_installs"`
	InstallCommand string            `json:"install_command"`
	DetailURL      string            `json:"detail_url"`
	RepoURL        string            `json:"repo_url"`
	SecurityAudits map[string]string `json:"security_audits"`
}

// detail fetches and caches parsed metadata for a skills.sh canonical skill page, returning nil on failure.
func (s *skillsSh) detail(ctx context.Context, canonical string) *detail {
	key := "skills_sh_detail_" + md5hex(canonical)
	var cached detail
	if s.r.cached(key, cacheTTL, &cached) {
		return &cached
	}
	html, ok := s.r.getText(ctx, skillsShBase+"/"+canonical, request{})
	if !ok {
		return nil
	}
	d := parseDetail(canonical, html)
	if d != nil {
		s.r.keep(key, d)
	}
	return d
}

// firstMatch returns the trimmed text of re's first capture group with HTML tags stripped.
func firstMatch(re *regexp.Regexp, html string) string {
	if match := re.FindStringSubmatch(html); match != nil {
		return strings.TrimSpace(stripHTML(match[1]))
	}
	return ""
}

// parseDetail extracts repository, install command, headings, install counts, and security audits from a detail page.
func parseDetail(canonical, html string) *detail {
	repo, skill, ok := splitRepo(canonical)
	if !ok {
		return nil
	}
	d := &detail{Repo: repo, InstallSkill: skill}
	if match := installCommand().FindStringSubmatch(html); match != nil {
		d.InstallCommand = strings.TrimSpace(match[0])
		if match[2] != "" {
			d.InstallSkill = match[2]
		}
		d.InstallSkill = strings.TrimSpace(d.InstallSkill)
		parts := strings.Split(strings.Trim(strings.TrimPrefix(strings.TrimSpace(match[1]), "https://github.com/"), "/"), "/")
		if len(parts) >= 2 {
			d.Repo = parts[0] + "/" + parts[1]
		}
	}
	d.PageTitle, d.BodyTitle, d.BodySummary = firstMatch(pageHeading(), html), firstMatch(proseHeading(), html), firstMatch(proseParagraph(), html)
	if match := weeklyInstalls().FindStringSubmatch(html); match != nil {
		d.WeeklyInstalls = match[1]
	}
	d.DetailURL, d.RepoURL = skillsShBase+"/"+canonical, "https://github.com/"+d.Repo
	d.SecurityAudits = map[string]string{}
	for _, audit := range []string{"agent-trust-hub", "socket", "snyk"} {
		at := strings.Index(html, "/security/"+audit)
		if at < 0 {
			continue
		}
		// Search within 500 bytes after the audit link to pick up the nearby verdict badge.
		if match := auditVerdict().FindStringSubmatch(strs.Head(html[at:], 500)); match != nil {
			d.SecurityAudits[audit] = strs.Capital(strings.ToLower(match[1]))
		}
	}
	return d
}

// skillsShCandidates builds ordered GitHub path candidates starting with the exact identifier.
func skillsShCandidates(canonical string) []string {
	repo, path, ok := splitRepo(canonical)
	if !ok {
		return []string{canonical}
	}
	path = strings.TrimLeft(path, "/")
	out := []string{repo + "/" + path}
	for _, base := range skillsShBases {
		if candidate := repo + "/" + base + path; candidate != out[0] {
			out = append(out, candidate)
		}
	}
	return out
}

// Fetch downloads a skills.sh skill from the first matching GitHub candidate or repository discovery path.
func (s *skillsSh) Fetch(ctx context.Context, identifier string) *Bundle {
	canonical := skillsShCanonical(identifier)
	d := s.detail(ctx, canonical)
	relabel := func(github string) *Bundle {
		if github == "" {
			return nil
		}
		bundle := s.r.gh.fetch(ctx, github)
		if bundle == nil {
			return nil
		}
		bundle.Source, bundle.Identifier = "skills.sh", skillsShWrap(canonical)
		if bundle.Name == "skills" {
			trimmed := strings.TrimRight(canonical, "/")
			bundle.Name = trimmed[strings.LastIndex(trimmed, "/")+1:]
		}
		if bundle.Metadata == nil {
			bundle.Metadata = map[string]any{}
		}
		maps.Copy(bundle.Metadata, skillsShMetadata(canonical, d))
		return bundle
	}
	for _, candidate := range skillsShCandidates(canonical) {
		if bundle := relabel(candidate); bundle != nil {
			return bundle
		}
	}
	return relabel(s.discover(ctx, canonical, d))
}

// Inspect retrieves GitHub skill metadata merged with summary and install counts from skills.sh.
func (s *skillsSh) Inspect(ctx context.Context, identifier string) *Meta {
	canonical := skillsShCanonical(identifier)
	d := s.detail(ctx, canonical)
	var m *Meta
	for _, candidate := range skillsShCandidates(canonical) {
		if m = s.r.gh.inspect(ctx, candidate); m != nil {
			break
		}
	}
	if m == nil {
		if resolved := s.discover(ctx, canonical, d); resolved != "" {
			m = s.r.gh.inspect(ctx, resolved)
		}
	}
	if m == nil {
		return nil
	}
	m.Source, m.Identifier, m.Trust = "skills.sh", skillsShWrap(canonical), githubTrust(canonical)
	extra := maps.Clone(m.Extra)
	if extra == nil {
		extra = map[string]any{}
	}
	maps.Copy(extra, skillsShMetadata(canonical, d))
	m.Extra = extra
	if d != nil {
		switch {
		case d.BodySummary != "":
			m.Description = d.BodySummary
		case m.Description != "" && d.WeeklyInstalls != "":
			m.Description = fmt.Sprintf("%s · %s weekly installs on skills.sh", m.Description, d.WeeklyInstalls)
		}
	}
	return m
}

func (s *skillsSh) Revision(context.Context, string) string { return "" }

// skillsShMetadata builds install metadata fields from a skills.sh canonical path and detail record.
func skillsShMetadata(canonical string, d *detail) map[string]any {
	out := map[string]any{"detail_url": skillsShBase + "/" + canonical}
	if parts := strings.SplitN(canonical, "/", 3); len(parts) >= 2 {
		out["repo_url"] = "https://github.com/" + parts[0] + "/" + parts[1]
	}
	if d == nil {
		return out
	}
	for key, value := range map[string]string{"weekly_installs": d.WeeklyInstalls, "install_command": d.InstallCommand, "repo_url": d.RepoURL,
		"detail_url": d.DetailURL} {
		if value != "" {
			out[key] = value
		}
	}
	if len(d.SecurityAudits) > 0 {
		audits := map[string]any{}
		for k, v := range d.SecurityAudits {
			audits[k] = v
		}
		out["security_audits"] = audits
	}
	return out
}

// discover locates a skill's GitHub path across standard folders, repo tree search, root skill,
// or top-level subdirectories, returning an empty string if not found.
func (s *skillsSh) discover(ctx context.Context, canonical string, d *detail) string {
	repo, path, ok := splitRepo(canonical)
	if !ok {
		return ""
	}
	if d != nil && d.Repo != "" {
		repo = d.Repo
	}
	token := path[strings.LastIndex(path, "/")+1:]
	tokens := []string{token}
	if d != nil {
		tokens = append(tokens, d.InstallSkill, d.PageTitle, d.BodyTitle)
	}
	in := func(base string) string {
		for _, m := range s.r.gh.list(ctx, repo, base, "") {
			if sameSkill(m, tokens) {
				return m.Identifier
			}
		}
		return ""
	}
	for _, base := range skillsShBases {
		if found := in(base); found != "" {
			return found
		}
	}
	if found := s.r.gh.findSkill(ctx, repo, token); found != "" {
		return found
	}
	if found := s.r.gh.rootSkill(ctx, repo); found != "" {
		return found
	}
	var entries []struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if !s.r.gh.json(ctx, githubAPI+"/"+repo+"/contents/", nil, 15*time.Second, &entries) {
		return ""
	}
	for _, entry := range entries {
		name := entry.Name
		if entry.Type != "dir" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "skills" {
			continue
		}
		if m := s.r.gh.inspect(ctx, repo+"/"+name+"/"+token); m != nil {
			return m.Identifier
		}
		if found := in(name + "/"); found != "" {
			return found
		}
	}
	return ""
}

// sameSkill reports whether any normalized token matches the skill's name, path, or identifier tail.
func sameSkill(m Meta, tokens []string) bool {
	candidates := map[string]bool{}
	tail := ""
	if m.Identifier != "" {
		parts := strings.SplitN(m.Identifier, "/", 3)
		tail = parts[len(parts)-1]
	}
	for _, value := range []string{m.Name, m.Path, tail} {
		maps.Copy(candidates, spellings(value))
	}
	for _, token := range tokens {
		for spelling := range spellings(token) {
			if candidates[spelling] {
				return true
			}
		}
	}
	return false
}

// spellings returns lowercase normalized variants of value with punctuation and delimiter variations.
func spellings(value string) map[string]bool {
	out := map[string]bool{}
	plain := strings.ToLower(strings.Trim(strings.TrimSpace(stripHTML(value)), "/"))
	if plain == "" {
		return out
	}
	base := plain[strings.LastIndex(plain, "/")+1:]
	sanitized := strings.Trim(tokenSeparators().ReplaceAllString(plain, "-"), "-")
	tail := strings.TrimLeft(base, "@")
	for _, v := range []string{plain, strings.ReplaceAll(plain, "_", "-"), strings.ReplaceAll(plain, "/", "-"), base, strings.ReplaceAll(base, "_", "-"),
		sanitized, strings.ReplaceAll(sanitized, "/", "-"), sanitized[strings.LastIndex(sanitized, "/")+1:], tail, strings.ReplaceAll(tail, "_", "-")} {
		if v != "" {
			out[v] = true
		}
	}
	return out
}
