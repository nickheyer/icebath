package pet

import (
	"encoding/json"
	"errors"
	"net/url"
	"path"
	"strings"
)

// Index is the URL for the petdex.dev pet catalog manifest.
const Index = "https://petdex.dev/api/manifest"

// Entry describes a pet listed in the remote catalog index.
type Entry struct {
	// Target directory name and display title.
	Name, Title string
	// Category (defaults to "pet") and author.
	Kind, By string
	// Asset URLs for the sprite sheet, manifest, and archive. Sheet is always populated.
	Sheet, Manifest, Zip string
}

// Curated reports whether the entry comes from the curated catalog directory.
func (e Entry) Curated() bool { return strings.Contains(e.Sheet, "/curated/") }

// ParseIndex decodes a petdex catalog JSON payload, skipping invalid entries and deduplicating shared sprite sheets.
func ParseIndex(data []byte) ([]Entry, error) {
	var index struct {
		Pets []struct {
			Slug           string `json:"slug"`
			DisplayName    string `json:"displayName"`
			Kind           string `json:"kind"`
			SubmittedBy    string `json:"submittedBy"`
			SpritesheetURL string `json:"spritesheetUrl"`
			PetJSONURL     string `json:"petJsonUrl"`
			ZipURL         string `json:"zipUrl"`
		} `json:"pets"`
	}
	if err := json.Unmarshal(data, &index); err != nil {
		return nil, errors.New("pet index is not valid JSON")
	}
	if index.Pets == nil {
		return nil, errors.New("pet index is missing a pets list")
	}
	entries := make([]Entry, 0, len(index.Pets))
	for _, pet := range index.Pets {
		name, sheet := strings.TrimSpace(pet.Slug), strings.TrimSpace(pet.SpritesheetURL)
		if name == "" || sheet == "" || !Valid(name) {
			continue
		}
		entry := Entry{Name: name, Title: strings.TrimSpace(pet.DisplayName), Kind: strings.TrimSpace(pet.Kind), By: strings.TrimSpace(pet.SubmittedBy),
			Sheet: sheet, Manifest: strings.TrimSpace(pet.PetJSONURL), Zip: strings.TrimSpace(pet.ZipURL)}
		if entry.Title == "" {
			entry.Title = name
		}
		if entry.Kind == "" {
			entry.Kind = "pet"
		}
		entries = append(entries, entry)
	}
	return withoutStandIns(entries), nil
}

// withoutStandIns deduplicates entries sharing a Sheet URL, preferring the entry with Name in the URL path.
func withoutStandIns(entries []Entry) []Entry {
	sharing := map[string][]int{}
	for i, e := range entries {
		sharing[e.Sheet] = append(sharing[e.Sheet], i)
	}
	out := make([]Entry, 0, len(entries))
	for i, e := range entries {
		shared := sharing[e.Sheet]
		owner := shared[0]
		for _, j := range shared {
			if names(entries[j].Sheet, entries[j].Name) {
				owner = j
				break
			}
		}
		if i == owner {
			out = append(out, e)
		}
	}
	return out
}

// names reports whether any directory segment in address matches name or "<name>-*".
func names(address, name string) bool {
	at, err := url.Parse(address)
	if err != nil {
		return false
	}
	name = strings.ToLower(name)
	for _, folder := range strings.Split(strings.ToLower(path.Dir(at.Path)), "/") {
		if folder == name || strings.HasPrefix(folder, name+"-") {
			return true
		}
	}
	return false
}

// SheetExt infers the image file extension (.png, .gif, or .webp) from a URL path.
func SheetExt(address string) string {
	at, err := url.Parse(address)
	if err != nil {
		return ".webp"
	}
	switch ext := strings.ToLower(path.Ext(at.Path)); ext {
	case ".png", ".gif":
		return ext
	}
	return ".webp"
}

// Hosted reports whether address shares the same host or parent domain as index.
func Hosted(address, index string) bool {
	at, err := url.Parse(address)
	from, err2 := url.Parse(index)
	if err != nil || err2 != nil || at.Hostname() == "" {
		return false
	}
	host, home := strings.ToLower(at.Hostname()), strings.ToLower(from.Hostname())
	return host == home || strings.HasSuffix(host, "."+home)
}
