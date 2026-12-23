package skills

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
)

// urlSource resolves a standalone SKILL.md URL and its same-host referenced files.
type urlSource struct {
	r *run
}

func (u *urlSource) ID() string { return "url" }

// installableName matches a lowercase skill identifier made of letters, digits, underscores, and dashes.
var installableName = lazyRegexp(`^[a-z][a-z0-9_-]*$`)

// installable reports whether name is a valid, non-generic skill identifier.
func installable(name string) bool {
	candidate := strings.ToLower(strings.TrimSpace(name))
	switch candidate {
	case "", "skill", "readme", "index", "unnamed-skill":
		return false
	}
	return installableName().MatchString(candidate)
}

// claims reports whether identifier is an HTTP(S) markdown URL handled here rather than by well-known discovery.
func (u *urlSource) claims(identifier string) bool {
	ident := strings.TrimSpace(identifier)
	lower := strings.ToLower(ident)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") || strings.Contains(ident, wellKnownPath+"/") ||
		strings.HasSuffix(strings.TrimRight(ident, "/"), "/index.json") {
		return false
	}
	parsed, err := url.Parse(ident)
	return err == nil && strings.HasSuffix(strings.ToLower(parsed.Path), ".md")
}

// urlName derives a skill name from frontmatter, a parent SKILL.md directory, or the markdown filename.
func urlName(fm skills.Frontmatter, raw string) string {
	if name, ok := fm["name"].(string); ok && installable(name) {
		return strings.TrimSpace(name)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	var parts []string
	for _, part := range strings.Split(parsed.Path, "/") {
		if part != "" {
			parts = append(parts, part)
		}
	}
	if len(parts) >= 2 && strings.ToLower(parts[len(parts)-1]) == "skill.md" && installable(parts[len(parts)-2]) {
		return parts[len(parts)-2]
	}
	if len(parts) == 0 {
		return ""
	}
	last := parts[len(parts)-1]
	if strings.HasSuffix(strings.ToLower(last), ".md") {
		last = last[:len(last)-3]
	}
	if installable(last) {
		return last
	}
	return ""
}

func (u *urlSource) Search(context.Context, string, int, string) []Meta { return nil }

// load fetches and parses a claimed markdown URL along with its resolved skill name.
func (u *urlSource) load(ctx context.Context, identifier string) (string, string, skills.Frontmatter, string, bool) {
	if !u.claims(identifier) {
		return "", "", nil, "", false
	}
	target := strings.TrimSpace(identifier)
	data, ok := u.r.fetch(ctx, target)
	if !ok {
		return "", "", nil, "", false
	}
	text := string(data)
	fm, _ := skills.Parse(text)
	return target, text, fm, urlName(fm, target), true
}

func (u *urlSource) Inspect(ctx context.Context, identifier string) *Meta {
	target, _, fm, name, ok := u.load(ctx, identifier)
	if !ok {
		return nil
	}
	description := ""
	if v := fm["description"]; config.Truthy(v) {
		description = fmt.Sprint(v)
	}
	return &Meta{Name: name, Description: description, Source: "url", Identifier: target, Trust: "community", Path: name,
		Tags: tagsOf(fm.Meta()["tags"]), Extra: map[string]any{"url": target, "awaiting_name": name == ""}}
}

// Fetch downloads SKILL.md and any same-host supporting files, skipping unfetchable optional files with a warning.
func (u *urlSource) Fetch(ctx context.Context, identifier string) *Bundle {
	target, text, _, name, ok := u.load(ctx, identifier)
	if !ok {
		return nil
	}
	named, ok := referenced(text)
	if !ok {
		return nil
	}
	origin, err := url.Parse(target)
	if err != nil {
		return nil
	}
	bundle := &Bundle{Files: []File{{Path: "SKILL.md", Data: []byte(text)}}, Source: "url", Identifier: target, Trust: "community"}
	for _, rel := range slices.Sorted(maps.Keys(named)) {
		ref, err := origin.Parse(escapePath(rel))
		if err != nil || ref.Host != origin.Host {
			return nil
		}
		data, ok := u.r.fetch(ctx, ref.String())
		if !ok {
			log.Warn().Msgf("URL skill %s: referenced support file %q could not be fetched from %s; skipping it", target, rel, ref)
			continue
		}
		bundle.Files = append(bundle.Files, File{Path: rel, Data: data})
	}
	if name != "" {
		safe, err := skillName(name)
		if err != nil {
			log.Warn().Msgf("URL skill %s produced unsafe skill name: %q", target, name)
			return nil
		}
		bundle.Name = safe
	}
	bundle.Metadata = map[string]any{"url": target, "source_url": target, "awaiting_name": bundle.Name == ""}
	return bundle
}

func (u *urlSource) Revision(context.Context, string) string { return "" }
