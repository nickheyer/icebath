package skills

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/web"
)

// registries lists the indexed remote registries in output order (excluding well-known sites and official skills).
var registries = []string{"clawhub", "skills.sh", "github", "lobehub", "browse-sh"}

// registryTitles maps registry source IDs to display titles.
var registryTitles = sync.OnceValue(func() map[string]string {
	return map[string]string{"clawhub": "ClawHub", "skills.sh": "skills.sh", "github": "GitHub", "lobehub": "LobeHub",
		"browse-sh": "browse.sh"}
})

// listBudget limits how long a single registry catalog fetch may take during index rebuild.
const listBudget = 25 * time.Minute

// lastWait limits how long fetching the previous published index may take during rebuild.
const lastWait = 2 * time.Minute

// Listed summarizes one registry's contribution to an index rebuild.
type Listed struct {
	// Source ID and display title.
	Source, Title string
	// Total entries included in the rebuilt index.
	Skills int
	// True if the registry returned a complete catalog.
	Whole bool
	// Number of entries preserved from the prior index and which index supplied them.
	Kept int
	From string
}

// Rebuild regenerates the published skills index from all covered registries, preserving prior entries for partial sources.
func Rebuild(ctx context.Context, client *http.Client, token string) ([]byte, []Listed, error) {
	direct := *client
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	at := &reach{follow: client, direct: &direct}
	before, from := lastIndex(ctx, at)
	gh := newGitHub(at, &auth{client: &direct, given: token, refused: map[string]bool{}, refusedMethod: map[string]bool{}})
	fresh := make([][]Meta, len(registries))
	whole := make([]bool, len(registries))
	var listing sync.WaitGroup
	for i, source := range registries {
		listing.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, listBudget)
			defer cancel()
			fresh[i], whole[i] = listRegistry(ctx, source, at, gh)
		})
	}
	listing.Wait()
	held := map[string][]indexEntry{}
	for _, e := range before.Skills {
		held[string(e.Source)] = append(held[string(e.Source)], e)
	}
	var all []indexEntry
	var listed []Listed
	for i, source := range registries {
		entries, kept := merged(fresh[i], whole[i], held[source])
		all = append(all, entries...)
		found := Listed{Source: source, Title: registryTitles()[source], Skills: len(entries), Whole: whole[i], Kept: kept}
		if kept > 0 {
			found.From = from
		}
		listed = append(listed, found)
	}
	document := struct {
		Version   int          `json:"version"`
		Generated string       `json:"generated_at"`
		Count     int          `json:"skill_count"`
		Skills    []indexEntry `json:"skills"`
	}{Version: 1, Generated: time.Now().UTC().Format(time.RFC3339), Count: len(all), Skills: all}
	var data bytes.Buffer
	encoder := json.NewEncoder(&data)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(document); err != nil {
		return nil, nil, err
	}
	if int64(data.Len()) > maxBody {
		return nil, nil, fmt.Errorf("rebuilt index is %d bytes, exceeding hub limit of %d bytes", data.Len(), maxBody)
	}
	if idx := decodeIndex(data.Bytes()); idx == nil || len(idx.Skills) != len(all) {
		return nil, nil, errors.New("rebuilt index failed round-trip validation")
	}
	return data.Bytes(), listed, nil
}

// listRegistry fetches a registry's current catalog and reports whether the response was complete.
func listRegistry(ctx context.Context, source string, at *reach, gh *github) ([]Meta, bool) {
	switch source {
	case "clawhub":
		metas, whole := clawhubCatalog(ctx, at, clawhubBase, 0)
		// The listing API omits owners, and a skill's page address needs one.
		enriched := enrichClawhubOwners(ctx, at, clawhubBase, metas, clawhubOwnerBudget)
		log.Info().Msgf("Enriched %d of %d ClawHub skills with owner handles", enriched, len(metas))
		return metas, whole
	case "skills.sh":
		return skillsShCatalog(ctx, at, skillsShSitemap)
	case "github":
		return tapsCatalog(ctx, gh, defaultTaps())
	case "lobehub":
		return lobeHubCatalog(ctx, at, lobeHubIndex)
	case "browse-sh":
		return browseShCatalog(ctx, at, browseShAPI)
	}
	return nil, false
}

// lastIndex fetches the current published index or falls back to the embedded index.
func lastIndex(ctx context.Context, at *reach) (*index, string) {
	resp, err := at.get(ctx, IndexURL, request{timeout: lastWait, follow: true})
	if err == nil && resp.ok() {
		if idx := decodeIndex(resp.body); idx != nil {
			return idx, "published index"
		}
	}
	raw, err := shippedJSON()
	if idx := decodeIndex(raw); err == nil && idx != nil {
		return idx, "embedded index"
	}
	return &index{}, ""
}

// merged combines fresh entries with prior entries (when !whole) while preserving resolved GitHub IDs.
func merged(fresh []Meta, whole bool, before []indexEntry) ([]indexEntry, int) {
	prior := map[string]indexEntry{}
	for _, e := range before {
		prior[string(e.Identifier)] = e
	}
	out := map[string]indexEntry{}
	for _, m := range dedupe(fresh) {
		e := entryOf(m)
		if p, ok := prior[string(e.Identifier)]; ok {
			e.Resolved = p.Resolved
			// Keep an owner handle the prior index found when this rebuild's enrichment did not reach the entry.
			if owner, had := p.Extra["owner"]; had && e.Extra["owner"] == nil {
				e.Extra["owner"] = owner
			}
		}
		if usable(e) {
			out[string(e.Identifier)] = e
		}
	}
	kept := 0
	if !whole {
		for id, e := range prior {
			if _, listed := out[id]; !listed && usable(e) {
				out[id] = filled(e)
				kept++
			}
		}
	}
	entries := make([]indexEntry, 0, len(out))
	for _, id := range slices.Sorted(maps.Keys(out)) {
		entries = append(entries, out[id])
	}
	return entries, kept
}

// entryOf converts Meta into an indexEntry.
func entryOf(m Meta) indexEntry {
	return filled(indexEntry{Name: web.Text(m.Name), Description: web.Text(m.Description), Source: web.Text(m.Source),
		Identifier: web.Text(m.Identifier), Trust: web.Text(m.Trust), Repo: web.Text(m.Repo), Path: web.Text(m.Path), Tags: web.Texts(m.Tags),
		Extra: m.Extra})
}

// filled ensures Tags and Extra serialize as empty collections rather than null.
func filled(e indexEntry) indexEntry {
	if e.Tags == nil {
		e.Tags = web.Texts{}
	}
	if e.Extra == nil {
		e.Extra = map[string]any{}
	}
	return e
}

// usable reports whether an index entry has non-empty name and identifier.
func usable(e indexEntry) bool {
	return strings.TrimSpace(string(e.Name)) != "" && strings.TrimSpace(string(e.Identifier)) != ""
}
