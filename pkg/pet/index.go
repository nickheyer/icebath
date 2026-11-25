package pet

import (
	"encoding/json"
	"errors"
	"net/url"
	"path"
	"strings"
)

// Address of the index of the pets petdex.dev publishes, read whole with one request
const Index = "https://petdex.dev/api/manifest"

// One pet of the index
type Entry struct {
	// Name of the pet's folder once installed, and what a person calls it
	Name, Title string
	// Kind of thing it is, pet for most, and who sent it in
	Kind, By string
	// Addresses of its sheet, of its pet.json and of a zip of its whole folder; the sheet's is always there
	Sheet, Manifest, Zip string
}

// Whether petdex picked the pet itself, which its sheet's address says by a folder named curated
func (e Entry) Curated() bool { return strings.Contains(e.Sheet, "/curated/") }

// Pets of an index: {"pets": [{"slug", "displayName", "kind", "submittedBy", "spritesheetUrl", "petJsonUrl", "zipUrl"}]}, other fields
// read past, those with no slug or no sheet left out, and stand-ins that show the sheet of another pet; an error for text that holds no
// list of pets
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
		return nil, errors.New("the index of pets is not the JSON it should be")
	}
	if index.Pets == nil {
		return nil, errors.New("the index holds no list of pets")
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

// Entries with the stand-ins left out: of pets that share one sheet, only the one the sheet's address names is kept, the first of them
// when it names none, as petdex lists a few seeds that show the sheet of another pet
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

// Whether a folder of the address's path is named for the pet: its name, or its name with a mark after a dash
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

// Extension the sheet at the address is kept under: .png for an address whose path ends so, .gif for one that ends so, else .webp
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

// Whether the address is of the host the index is on or one below it, the only hosts a pet of the index is fetched from
func Hosted(address, index string) bool {
	at, err := url.Parse(address)
	from, err2 := url.Parse(index)
	if err != nil || err2 != nil || at.Hostname() == "" {
		return false
	}
	host, home := strings.ToLower(at.Hostname()), strings.ToLower(from.Hostname())
	return host == home || strings.HasSuffix(host, "."+home)
}
