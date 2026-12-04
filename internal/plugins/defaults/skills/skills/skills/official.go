package skills

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Archive of the official optional skills of the repository's default branch, which icebath.app publishes: the skills newer than this
	// build are read from it
	OptionalArchive = "https://icebath.app/api/optional-skills.tar.zst"
	// Largest archive read, and the longest its download may take
	optionalArchiveMax  = 64 << 20
	optionalArchiveWait = 30 * time.Second
)

// The official optional skills icebath ships, with those its repository has since added
type official struct {
	r *run

	once sync.Once
	// Files of the archive icebath.app publishes, nil when it could not be had
	published fs.FS
	// Folders of the optional skills of that archive, relative to its root
	remote map[string]bool
}

func (o *official) ID() string { return "official" }

// Skills of the official offered source
func (o *official) offers() []skills.Offer {
	return slices.DeleteFunc(o.r.scope.Offers(), func(offer skills.Offer) bool { return offer.Source.Name != "official" })
}

func officialMeta(rel, name, description string, tags []string) Meta {
	return Meta{Name: name, Description: description, Source: "official", Identifier: "official/" + rel, Trust: "builtin", Tags: tags}
}

// What an offered skill's SKILL.md says of it, false when it can't be read
func offerMeta(offer skills.Offer) (Meta, bool) {
	data, err := fs.ReadFile(offer.Files, offer.Dir+"/SKILL.md")
	if err != nil || !utf8.Valid(data) {
		return Meta{}, false
	}
	fm, _ := skills.Parse(string(data))
	name := path.Base(offer.Dir)
	if v, ok := fm["name"]; ok && v != nil {
		name = fmt.Sprint(v)
	}
	description := ""
	if v, ok := fm["description"]; ok && v != nil {
		description = strs.Head(fmt.Sprint(v), 200)
	}
	return officialMeta(offer.Dir, name, description, tagsOf(fm.Meta()["tags"])), true
}

func (o *official) metas() []Meta {
	var out []Meta
	for _, offer := range o.offers() {
		if m, ok := offerMeta(offer); ok {
			out = append(out, m)
		}
	}
	return out
}

// Skills shipped here matching the query, then those of the repository's default branch not shipped here
func (o *official) Search(ctx context.Context, query string, limit int, _ string) []Meta {
	q := strings.ToLower(query)
	var results []Meta
	local := map[string]bool{}
	for _, m := range o.metas() {
		local[strings.TrimPrefix(m.Identifier, "official/")] = true
		if matches(q, m.Name, m.Description, m.Tags) {
			results = append(results, m)
		}
		if len(results) >= limit {
			break
		}
	}
	if len(results) < limit {
		for _, rel := range slices.Sorted(maps.Keys(o.remoteDirs(ctx))) {
			if local[rel] {
				continue
			}
			m, ok := offerMeta(skills.Offer{Dir: rel, Files: o.published})
			if !ok || !matches(q, rel, m.Name, m.Description, m.Tags) {
				continue
			}
			results = append(results, m)
			if len(results) >= limit {
				break
			}
		}
	}
	return results
}

// Folder of an official identifier, false when it climbs out of the tree
func officialRel(identifier string) (string, bool) {
	rel := path.Clean(strings.TrimPrefix(identifier, "official/"))
	if strings.HasPrefix(rel, "/") || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return rel, true
}

// The skill shipped here at its folder, or of its name. Its upstream when it points at one. Otherwise the repository's copy
func (o *official) Fetch(ctx context.Context, identifier string) *Bundle {
	rel, ok := officialRel(identifier)
	if !ok {
		return nil
	}
	offers := o.offers()
	at := slices.IndexFunc(offers, func(offer skills.Offer) bool { return offer.Dir == rel })
	if at < 0 {
		at = slices.IndexFunc(offers, func(offer skills.Offer) bool { return path.Base(offer.Dir) == path.Base(rel) })
	}
	if at < 0 {
		return o.live(ctx, rel)
	}
	offer := offers[at]
	if data, err := fs.ReadFile(offer.Files, offer.Dir+"/SKILL.md"); err == nil {
		if repo, upstreamPath, ok := upstream(data); ok {
			return o.upstream(ctx, repo, upstreamPath, offer.Dir)
		}
	}
	bundle := &Bundle{Name: path.Base(offer.Dir), Source: "official", Identifier: "official/" + offer.Dir, Trust: "builtin"}
	fs.WalkDir(offer.Files, offer.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := fs.Stat(offer.Files, p); err != nil || !info.Mode().IsRegular() {
			return nil
		}
		rel := strings.TrimPrefix(p, offer.Dir+"/")
		if skipped(rel) {
			return nil
		}
		if data, err := fs.ReadFile(offer.Files, p); err == nil {
			bundle.Files = append(bundle.Files, File{Path: rel, Data: data})
		}
		return nil
	})
	if len(bundle.Files) == 0 {
		return nil
	}
	return bundle
}

// What a skill shipped here says of itself by its name, otherwise the repository's one folder of the name
func (o *official) Inspect(ctx context.Context, identifier string) *Meta {
	name := path.Base(strings.TrimPrefix(identifier, "official/"))
	for _, m := range o.metas() {
		if m.Name == name {
			return &m
		}
	}
	if found := o.remoteMatches(ctx, name); len(found) == 1 {
		if m, ok := offerMeta(skills.Offer{Dir: found[0], Files: o.published}); ok {
			return &m
		}
	}
	return nil
}

func (o *official) Revision(context.Context, string) string { return "" }

// Folders of the repository's optional skills whose name is the one given
func (o *official) remoteMatches(ctx context.Context, name string) []string {
	var out []string
	for rel := range o.remoteDirs(ctx) {
		if path.Base(rel) == name {
			out = append(out, rel)
		}
	}
	slices.Sort(out)
	return out
}

// Folders of the optional skills on the repository's default branch, read once per operation from the archive icebath.app publishes;
// none offline
func (o *official) remoteDirs(ctx context.Context) map[string]bool {
	o.once.Do(func() {
		o.remote = map[string]bool{}
		if o.published = o.archive(ctx); o.published == nil {
			return
		}
		err := fs.WalkDir(o.published, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && path.Base(p) == "SKILL.md" && path.Dir(p) != "." && !skills.Excluded(p) {
				o.remote[path.Dir(p)] = true
			}
			return nil
		})
		if err != nil {
			log.Warn().Err(err).Msg("The archive of the optional skills icebath.app publishes can't be read")
			o.published, o.remote = nil, map[string]bool{}
		}
	})
	return o.remote
}

// Files of the archive of the official optional skills icebath.app publishes: the copy kept in the last six hours, otherwise the one there
// now, otherwise the kept copy however old. nil when none can be had
func (o *official) archive(ctx context.Context) fs.FS {
	file := filepath.Join(o.r.cacheDir(), "optional-skills.tar.zst")
	if info, err := os.Stat(file); err == nil && time.Since(info.ModTime()) <= indexTTL {
		if data, err := os.ReadFile(file); err == nil {
			return skills.Archive(data)
		}
	}
	resp, err := o.r.get(ctx, OptionalArchive, request{timeout: optionalArchiveWait, follow: true, limit: optionalArchiveMax})
	switch {
	case err != nil:
		log.Debug().Err(err).Msg("The archive of the optional skills could not be fetched")
	case !resp.ok():
		log.Debug().Msgf("The archive of the optional skills was answered with %d", resp.status)
	default:
		if err := fsx.Write(file, resp.body, 0o644); err != nil {
			log.Debug().Err(err).Msg("Could not keep the archive of the optional skills")
		}
		return skills.Archive(resp.body)
	}
	if data, err := os.ReadFile(file); err == nil {
		return skills.Archive(data)
	}
	return nil
}

// The repository's copy of an optional skill this build does not ship, found by its folder's name when no category matches
func (o *official) live(ctx context.Context, rel string) *Bundle {
	var parts []string
	for _, part := range strings.Split(strings.Trim(rel, "/"), "/") {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 || slices.Contains(parts, "..") {
		return nil
	}
	rel = strings.Join(parts, "/")
	if !o.remoteDirs(ctx)[rel] {
		found := o.remoteMatches(ctx, parts[len(parts)-1])
		if len(found) != 1 {
			return nil
		}
		rel = found[0]
	}
	bundle := &Bundle{Name: path.Base(rel), Source: "official", Identifier: "official/" + rel, Trust: "builtin"}
	err := fs.WalkDir(o.published, rel, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		file := strings.TrimPrefix(p, rel+"/")
		if skipped(file) {
			return nil
		}
		data, err := fs.ReadFile(o.published, p)
		if err != nil {
			return err
		}
		bundle.set(file, data)
		return nil
	})
	if err != nil {
		log.Warn().Err(err).Msg("The optional skill " + rel + " can't be read from the archive icebath.app publishes")
		return nil
	}
	data, ok := bundle.file("SKILL.md")
	if !ok {
		return nil
	}
	if repo, upstreamPath, ok := upstream(data); ok {
		return o.upstream(ctx, repo, upstreamPath, rel)
	}
	log.Info().Msgf("Optional skill '%s' read from the archive icebath.app publishes (not shipped with this build)", rel)
	return bundle
}

// Repository and path a catalog entry's SKILL.md points at through metadata.icebath.upstream, false for a skill kept here whole
func upstream(content []byte) (string, string, bool) {
	if !utf8.Valid(content) {
		return "", "", false
	}
	fm, _ := skills.Parse(string(content))
	pointer, _ := fm.Meta()["upstream"].(map[string]any)
	if pointer == nil {
		return "", "", false
	}
	field := func(key string) string {
		if v, ok := pointer[key]; ok && v != nil {
			return strings.Trim(strings.TrimSpace(fmt.Sprint(v)), "/")
		}
		return ""
	}
	repo, upstreamPath := field("repo"), field("path")
	if repo == "" || strings.Count(repo, "/") != 1 || upstreamPath == "" {
		return "", "", false
	}
	var parts []string
	for _, part := range strings.Split(upstreamPath, "/") {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 || slices.Contains(parts, "..") {
		return "", "", false
	}
	return repo, strings.Join(parts, "/"), true
}

// A skill its upstream maintains, fetched from GitHub and kept as an official one of trusted rather than built in trust
func (o *official) upstream(ctx context.Context, repo, upstreamPath, rel string) *Bundle {
	b := o.r.gh.fetch(ctx, repo+"/"+upstreamPath)
	if b == nil {
		log.Warn().Msgf("Upstream fetch failed for optional skill %s (%s:%s)", rel, repo, upstreamPath)
		return nil
	}
	metadata := maps.Clone(b.Metadata)
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["upstream_repo"], metadata["upstream_path"] = repo, upstreamPath
	return &Bundle{Name: b.Name, Files: b.Files, Source: "official", Identifier: "official/" + rel, Trust: "trusted", Metadata: metadata}
}
