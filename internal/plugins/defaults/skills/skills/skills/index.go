package skills

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

const (
	// IndexURL is the centralized skills index rebuilt periodically by icebath.app.
	IndexURL = "https://icebath.app/api/skills-index.json"
	indexTTL = 6 * time.Hour
)

// Embedded fallback index used when the live index is unavailable.
//
//go:embed skills-index.json.zst
var shippedArchive []byte

type index struct {
	Skills []indexEntry `json:"skills"`
}

type indexEntry struct {
	Name        web.Text       `json:"name"`
	Description web.Text       `json:"description"`
	Source      web.Text       `json:"source"`
	Identifier  web.Text       `json:"identifier"`
	Trust       web.Text       `json:"trust_level"`
	Repo        web.Text       `json:"repo"`
	Path        web.Text       `json:"path"`
	Tags        web.Texts      `json:"tags"`
	Extra       map[string]any `json:"extra"`
	// Resolved GitHub identifier discovered for the skill.
	Resolved web.Text `json:"resolved_github_id,omitempty"`
}

// provider returns the lowercase provider name from Extra, or empty if absent.
func (e indexEntry) provider() string {
	if v, ok := e.Extra["provider"]; ok && v != nil {
		return strings.ToLower(fmt.Sprint(v))
	}
	return ""
}

func (e indexEntry) meta() Meta {
	return Meta{Name: string(e.Name), Description: string(e.Description), Source: cmp.Or(string(e.Source), "skills-index"),
		Identifier: string(e.Identifier), Trust: cmp.Or(string(e.Trust), "community"), Repo: string(e.Repo), Path: string(e.Path),
		Tags: append([]string{}, e.Tags...), Extra: e.Extra}
}

// decodeIndex parses an index JSON payload, filtering out official skills (served directly by the official source).
func decodeIndex(data []byte) *index {
	var doc struct {
		Skills *[]indexEntry `json:"skills"`
	}
	if json.Unmarshal(data, &doc) != nil || doc.Skills == nil {
		return nil
	}
	return &index{Skills: slices.DeleteFunc(*doc.Skills, func(e indexEntry) bool { return e.Source == "official" })}
}

// shippedJSON decompresses the embedded zstd skills index.
func shippedJSON() ([]byte, error) {
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer decoder.Close()
	return decoder.DecodeAll(shippedArchive, nil)
}

// shippedIndex decodes and caches the embedded skills index.
func (h *Hub) shippedIndex() *index {
	h.loading.Lock()
	defer h.loading.Unlock()
	if h.shipped == nil {
		h.shipped = &index{}
		raw, err := shippedJSON()
		if idx := decodeIndex(raw); err == nil && idx != nil {
			h.shipped = idx
		} else if err != nil {
			log.Warn().Err(err).Msg("Failed to read embedded skills index")
		}
	}
	return h.shipped
}

// loadIndex returns the skills index from a fresh local cache, the live endpoint, a stale local cache, or the embedded fallback.
func (r *run) loadIndex(ctx context.Context) *index {
	file := filepath.Join(r.cacheDir(), "skills-index.json")
	if info, err := os.Stat(file); err == nil && time.Since(info.ModTime()) <= indexTTL {
		if idx := r.hub.indexFile(file); idx != nil {
			return idx
		}
	}
	resp, err := r.get(ctx, IndexURL, request{timeout: 15 * time.Second, follow: true})
	switch {
	case err != nil:
		log.Debug().Err(err).Msg("Skills index fetch failed")
	case !resp.ok():
		log.Debug().Msgf("Skills index fetch returned %d", resp.status)
	default:
		if idx := decodeIndex(resp.body); idx != nil {
			if err := fsx.Write(file, resp.body, 0o644); err != nil {
				log.Debug().Err(err).Msg("Failed to cache skills index")
			}
			return idx
		}
	}
	if idx := r.hub.indexFile(file); idx != nil {
		return idx
	}
	return r.hub.shippedIndex()
}

// keptIndex caches a parsed index alongside the file version reported by fsx.Settled.
type keptIndex struct {
	file    string
	version string
	idx     *index
}

// indexFile reads and caches a skills index file while its settled file version remains unchanged.
func (h *Hub) indexFile(file string) *index {
	version, settled := fsx.Settled(file)
	if version == "" {
		return nil
	}
	h.listing.Lock()
	known := h.cachedIndex
	h.listing.Unlock()
	if known != nil && settled && known.file == file && known.version == version {
		return known.idx
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	idx := decodeIndex(data)
	if idx != nil && settled {
		h.listing.Lock()
		h.cachedIndex = &keptIndex{file: file, version: version, idx: idx}
		h.listing.Unlock()
	}
	return idx
}

// indexSource searches and fetches skills from the centralized skills index.
type indexSource struct {
	r       *run
	once    sync.Once
	entries []indexEntry
}

func (x *indexSource) ID() string { return "skills-index" }

func (x *indexSource) skills(ctx context.Context) []indexEntry {
	x.once.Do(func() { x.entries = x.r.loadIndex(ctx).Skills })
	return x.entries
}

// available reports whether the index contains at least one skill.
func (x *indexSource) available(ctx context.Context) bool {
	return len(x.skills(ctx)) > 0
}

// Search filters the index by provider and ranks matches by exact name, prefix, provider, word match, name substring, and general substring.
func (x *indexSource) Search(ctx context.Context, query string, limit int, provider string) []Meta {
	entries := x.skills(ctx)
	if want := strings.ToLower(strings.TrimSpace(provider)); want != "" {
		entries = slices.DeleteFunc(slices.Clone(entries), func(e indexEntry) bool { return e.provider() != want })
	}
	var out []Meta
	if strings.TrimSpace(query) == "" {
		for _, e := range head(entries, limit) {
			out = append(out, e.meta())
		}
		return out
	}
	q := strings.ToLower(query)
	type hit struct {
		rank, at int
	}
	var hits []hit
	for i, e := range entries {
		name, provider := strings.ToLower(string(e.Name)), e.provider()
		hay := strings.Join([]string{name, strings.ToLower(string(e.Description)), strings.ToLower(strings.Join(e.Tags, " ")),
			strings.ToLower(string(e.Identifier)), provider}, " ")
		if !strings.Contains(hay, q) {
			continue
		}
		ranks := []bool{name == q, strings.HasPrefix(name, q), provider == q,
			slices.Contains(strings.Fields(name), q) || slices.Contains(strings.Fields(provider), q), strings.Contains(name, q), true}
		hits = append(hits, hit{slices.Index(ranks, true), i})
	}
	slices.SortStableFunc(hits, func(a, b hit) int { return cmp.Or(a.rank-b.rank, a.at-b.at) })
	for _, h := range head(hits, limit) {
		out = append(out, entries[h.at].meta())
	}
	return out
}

// indexPrefixes lists source prefixes stripped when matching index and registry identifiers.
var indexPrefixes = []string{"skills-sh/", "skills.sh/", "official/", "github/", "clawhub/"}

func stripPrefix(value string, prefixes []string) string {
	for _, p := range prefixes {
		if rest, ok := strings.CutPrefix(value, p); ok {
			return rest
		}
	}
	return value
}

// find locates an index entry by exact identifier or stripped-prefix fallback.
func (x *indexSource) find(ctx context.Context, identifier string) *indexEntry {
	entries := x.skills(ctx)
	for i := range entries {
		if string(entries[i].Identifier) == identifier {
			return &entries[i]
		}
	}
	normalized := stripPrefix(identifier, indexPrefixes)
	for i := range entries {
		if stripPrefix(string(entries[i].Identifier), indexPrefixes) == normalized {
			return &entries[i]
		}
	}
	return nil
}

// Fetch downloads a skill from GitHub using its resolved ID, repo/path, or skills.sh repository discovery.
func (x *indexSource) Fetch(ctx context.Context, identifier string) *Bundle {
	entry := x.find(ctx, identifier)
	if entry == nil {
		return nil
	}
	repo, path := string(entry.Repo), string(entry.Path)
	trimmed := strings.TrimRight(path, "/")
	slug := trimmed[strings.LastIndex(trimmed, "/")+1:]
	fromSkillsSh := entry.Source == "skills.sh" || entry.Source == "skills-sh"
	candidates := []string{string(entry.Resolved)}
	if repo != "" && path != "" {
		candidates = append(candidates, repo+"/"+path)
	}
	var bundle *Bundle
	for _, candidate := range candidates {
		if candidate != "" {
			if bundle = x.r.gh.fetch(ctx, candidate); bundle != nil {
				break
			}
		}
	}
	if bundle == nil {
		if !fromSkillsSh || repo == "" || slug == "" {
			return nil
		}
		found := x.r.gh.findSkill(ctx, repo, slug)
		if found == "" {
			found = x.r.gh.rootSkill(ctx, repo)
		}
		if found == "" {
			return nil
		}
		if bundle = x.r.gh.fetch(ctx, found); bundle == nil {
			return nil
		}
	}
	if fromSkillsSh && bundle.Name == "skills" {
		bundle.Name = slug
	}
	bundle.Source, bundle.Identifier = cmp.Or(string(entry.Source), "skills-index"), identifier
	return bundle
}

func (x *indexSource) Inspect(ctx context.Context, identifier string) *Meta {
	if entry := x.find(ctx, identifier); entry != nil {
		m := entry.meta()
		return &m
	}
	return nil
}

func (x *indexSource) Revision(context.Context, string) string { return "" }
