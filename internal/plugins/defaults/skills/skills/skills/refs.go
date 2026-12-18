package skills

import (
	"net/url"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"
)

// supportFolders lists subdirectories containing referenced files that are fetched alongside SKILL.md.
var supportFolders = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"references": true, "templates": true, "scripts": true, "assets": true, "examples": true}
})

// Patterns that find and vet support folder and sibling file links in SKILL.md.
var (
	localLink = lazyRegexp("(?m)(?:\\]\\(|`|(?:^|[\\s\"']))((?:references|templates|scripts|assets|examples)/[^\\s)`\"'<>]+)")
	// Path into a support folder containing parent traversal.
	climbing    = lazyRegexp("(?:references|templates|scripts|assets|examples)/(?:[^\\s)`\"'<>]*/)?\\.\\.(?:/|$)")
	flagOnly    = lazyRegexp(`^(?:[A-Za-z0-9_~-]|%[0-9A-Fa-f]{2})+$`)
	sameDirLink = lazyRegexp(`\]\(([^)\s"'<>]+)`)
	sameDirName = lazyRegexp(`^(?:\./)?[A-Za-z0-9][A-Za-z0-9._-]*$`)
	globChars   = lazyRegexp(`[*?<>]`)
	alnumEnd    = lazyRegexp(`[A-Za-z0-9]$`)
)

// splitLink separates URL path and query string, stripping any fragment.
func splitLink(link string) (string, string) {
	link, _, _ = strings.Cut(link, "#")
	path, query, _ := strings.Cut(link, "?")
	return path, query
}

// unescape decodes percent-escapes, returning text unchanged if malformed.
func unescape(text string) string {
	if decoded, err := url.PathUnescape(text); err == nil {
		return decoded
	}
	return text
}

// concrete reports whether query uses key=value or flag syntax rather than prose wildcards.
func concrete(query string) bool {
	for _, part := range strings.Split(query, "&") {
		if key, _, ok := strings.Cut(part, "="); ok && key != "" {
			continue
		}
		if !flagOnly().MatchString(part) {
			return false
		}
	}
	return true
}

// referenced extracts relative support and sibling file paths linked from skillMD, rejecting parent traversal and case collisions.
func referenced(skillMD string) (map[string]bool, bool) {
	text := strings.ReplaceAll(skillMD, `\`, "/")
	if climbing().MatchString(text) {
		return nil, false
	}
	paths := map[string]bool{}
	for _, match := range localLink().FindAllStringSubmatch(text, -1) {
		candidate := strings.TrimRight(match[1], ".,;:")
		path, query := splitLink(candidate)
		raw := unescape(path)
		if strings.HasSuffix(candidate, "?") || strings.ContainsAny(raw, "*?[]") || query != "" && !concrete(query) {
			continue
		}
		safe, err := bundlePath(raw)
		if err != nil {
			return nil, false
		}
		base := safe[strings.LastIndex(safe, "/")+1:]
		if supportFolders()[strings.SplitN(safe, "/", 2)[0]] && !globChars().MatchString(safe) && alnumEnd().MatchString(base) {
			paths[safe] = true
		}
	}
	for _, match := range sameDirLink().FindAllStringSubmatch(text, -1) {
		raw := strings.TrimRight(match[1], ".,;:")
		path, _ := splitLink(raw)
		name := strings.TrimPrefix(unescape(path), "./")
		if name == "" || strings.Contains(raw, "://") || strings.HasPrefix(raw, "mailto:") || strings.HasPrefix(raw, "#") || strings.HasPrefix(raw, "/") {
			continue
		}
		if strings.HasPrefix(name, "..") {
			log.Warn().Str("link", raw).Msg("SKILL.md links outside the skill directory; installing without it")
			continue
		}
		if strings.Contains(name, "/") || strings.ToLower(name) == "skill.md" || !strings.Contains(strings.TrimLeft(name, "."), ".") || !sameDirName().MatchString(name) {
			continue
		}
		safe, err := bundlePath(name)
		if err != nil {
			return nil, false
		}
		paths[safe] = true
	}
	folded := map[string][]string{}
	for p := range paths {
		folded[strings.ToLower(p)] = append(folded[strings.ToLower(p)], p)
	}
	for _, group := range folded {
		if len(group) > 1 {
			for _, p := range group {
				delete(paths, p)
			}
		}
	}
	return paths, true
}
