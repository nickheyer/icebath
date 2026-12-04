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

	"github.com/nickheyer/icebath/v2/internal/web"
)

// Registries the index icebath.app publishes covers, as its entries name their source, in the order the index writes them; well-known
// sites are left out, as a user names each one, and the official skills too, which the official source answers for
var registries = []string{"clawhub", "skills.sh", "github", "lobehub", "browse-sh"}

// Names of the registries of the index as a user reads them
var registryTitles = map[string]string{"clawhub": "ClawHub", "skills.sh": "skills.sh", "github": "GitHub", "lobehub": "LobeHub",
	"browse-sh": "browse.sh"}

// Longest one registry gets to list itself at a rebuild of the index, the registries listing at once
const listBudget = 25 * time.Minute

// Longest the index icebath.app publishes now takes to read at a rebuild
const lastWait = 2 * time.Minute

// What a rebuild of the index found of one registry
type Listed struct {
	// Registry as the index names it, and as a user reads it
	Source, Title string
	// Skills of it the index holds now
	Skills int
	// It answered whole, so the index holds what it lists now and nothing else of it
	Whole bool
	// Skills held as the index before had them, which it did not list now, and which index that was
	Kept int
	From string
}

// The index icebath.app publishes, rebuilt now from the registries it covers, each listed over HTTP through the client at once within
// ctx and its budget, GitHub read with the token when one is given. A registry that does not answer whole keeps, beside what it listed,
// what the index published now held of it, or the index icebath ships when the published one can't be read. Every entry is one the reader
// of the index takes, none repeated, ordered by registry then identifier. The index read back by that reader before it is given. Also what
// was found of each registry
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
		found := Listed{Source: source, Title: registryTitles[source], Skills: len(entries), Whole: whole[i], Kept: kept}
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
		return nil, nil, fmt.Errorf("The index rebuilt is %d bytes, more than the %d the hub reads, so it was not given.", data.Len(), maxBody)
	}
	if idx := decodeIndex(data.Bytes()); idx == nil || len(idx.Skills) != len(all) {
		return nil, nil, errors.New("The index rebuilt does not read back as the index it is, so it was not given.")
	}
	return data.Bytes(), listed, nil
}

// What the registry lists now over HTTP, and whether it answered whole
func listRegistry(ctx context.Context, source string, at *reach, gh *github) ([]Meta, bool) {
	switch source {
	case "clawhub":
		return clawhubCatalog(ctx, at, clawhubBase, 0)
	case "skills.sh":
		return skillsShCatalog(ctx, at, skillsShSitemap)
	case "github":
		return tapsCatalog(ctx, gh, defaultTaps)
	case "lobehub":
		return lobeHubCatalog(ctx, at, lobeHubIndex)
	case "browse-sh":
		return browseShCatalog(ctx, at, browseShAPI)
	}
	return nil, false
}

// The index icebath.app publishes now, otherwise the one icebath ships, otherwise none. And which it is in words
func lastIndex(ctx context.Context, at *reach) (*index, string) {
	resp, err := at.get(ctx, IndexURL, request{timeout: lastWait, follow: true})
	if err == nil && resp.ok() {
		if idx := decodeIndex(resp.body); idx != nil {
			return idx, "the index icebath.app publishes"
		}
	}
	raw, err := shippedJSON()
	if idx := decodeIndex(raw); err == nil && idx != nil {
		return idx, "the index icebath ships"
	}
	return &index{}, ""
}

// Entries of one registry by identifier: what it lists now, each keeping the GitHub identifier the index before resolved for it, and while
// it did not answer whole, what the index before held of it that it did not list now. Every one an entry the reader takes. Also how many
// came from the index before alone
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

// A skill a registry lists as an entry of the index
func entryOf(m Meta) indexEntry {
	return filled(indexEntry{Name: web.Text(m.Name), Description: web.Text(m.Description), Source: web.Text(m.Source),
		Identifier: web.Text(m.Identifier), Trust: web.Text(m.Trust), Repo: web.Text(m.Repo), Path: web.Text(m.Path), Tags: web.Texts(m.Tags),
		Extra: m.Extra})
}

// The entry with empty lists and maps written as such rather than as null
func filled(e indexEntry) indexEntry {
	if e.Tags == nil {
		e.Tags = web.Texts{}
	}
	if e.Extra == nil {
		e.Extra = map[string]any{}
	}
	return e
}

// Whether the reader of the index can offer the entry: it has a name and an identifier
func usable(e indexEntry) bool {
	return strings.TrimSpace(string(e.Name)) != "" && strings.TrimSpace(string(e.Identifier)) != ""
}
