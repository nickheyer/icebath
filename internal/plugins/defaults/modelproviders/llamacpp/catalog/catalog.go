// The models a user picks from to run on this computer: each family with its builds, their files and exact sizes, the layer facts that
// price it before a download, its companions and its sampling defaults. Shipped with icebath, published on icebath.app and read from there
// again every few hours
package catalog

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/gguf"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

//go:embed local-runtime-catalog.json
var shipped []byte

const (
	// Where icebath.app publishes the catalog, the address it is read from again
	URL = "https://icebath.app/api/local-runtime-catalog.json"
	// Version of the document this build reads
	Schema = 3
	// How long a catalog read is kept before it is read again
	Fresh = 6 * time.Hour
)

// One file of a download: its path in its repository, its exact size, the name it is kept under, and the repository and revision it comes
// from when they are not the model's own and main
type File struct {
	Path     string `json:"path"`
	Size     int64  `json:"size_bytes"`
	Local    string `json:"local,omitempty"`
	Repo     string `json:"repo,omitempty"`
	Revision string `json:"revision,omitempty"`
}

// What the file is called on this computer
func (f File) Name() string {
	if f.Local != "" {
		return f.Local
	}
	return path.Base(f.Path)
}

// Revision the file is read at, main when the catalog names none
func (f File) At() string {
	if f.Revision != "" {
		return f.Revision
	}
	return "main"
}

// One build of a model, its first file the one the server loads
type Variant struct {
	Quant     string `json:"quant"`
	Files     []File `json:"files"`
	Validated bool   `json:"validated,omitempty"`
	// Bytes of the tensors the engine reads on demand rather than loading
	Lazy int64 `json:"lazy_bytes,omitempty"`
}

// Id the server knows the build by, the stem of its first file with the suffix of a split part taken off
func (v Variant) Model() string {
	return gguf.ModelID(strings.TrimSuffix(path.Base(v.Files[0].Path), ".gguf"))
}

// Bytes of its files
func (v Variant) Size() int64 {
	var total int64
	for _, f := range v.Files {
		total += f.Size
	}
	return total
}

// One sampling default of a model, in the order the catalog lists them
type Setting struct {
	Key, Value string
}

// Sampling defaults in the order the document lists them
type Settings []Setting

func (s *Settings) UnmarshalJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return errors.New("the sampling of a model is not an object")
	}
	*s = nil
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		key, _ := token.(string)
		var value any
		if err := decoder.Decode(&value); err != nil {
			return err
		}
		text, ok := value.(string)
		if !ok {
			text = fmt.Sprint(value)
		}
		*s = append(*s, Setting{Key: key, Value: text})
	}
	return nil
}

func (s Settings) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, setting := range s {
		if i > 0 {
			b.WriteByte(',')
		}
		key, _ := json.Marshal(setting.Key)
		value, _ := json.Marshal(setting.Value)
		b.Write(key)
		b.WriteByte(':')
		b.Write(value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// One model a user may download, with what prices it before a download and what loads beside it
type Entry struct {
	ID          string    `json:"id"`
	Name        string    `json:"display_name"`
	Description string    `json:"description"`
	Repo        string    `json:"repo"`
	Variants    []Variant `json:"variants"`
	// Window it was trained for, its full attention, recurrent and sliding window layers, the f16 cache bytes of one layer for each token
	Trained         int   `json:"n_ctx_train"`
	FullLayers      int   `json:"full_layers"`
	RecurrentLayers int   `json:"recurrent_layers"`
	PerLayer        int64 `json:"per_layer_f16"`
	SlidingLayers   int   `json:"swa_layers,omitempty"`
	SlidingWindow   int   `json:"swa_window,omitempty"`
	MoE             bool  `json:"moe,omitempty"`
	// It drafts tokens with heads of its own, and how many ahead
	MTP          bool   `json:"mtp,omitempty"`
	MTPDepth     *int   `json:"mtp_draft_depth,omitempty"`
	Vocab        int64  `json:"n_vocab,omitempty"`
	Architecture string `json:"architecture,omitempty"`
	// Companions: the projector of images, a draft model, a head that drafts tokens for it
	Projector *File `json:"mmproj,omitempty"`
	Draft     *File `json:"draft,omitempty"`
	MTPHead   *File `json:"mtp_head,omitempty"`
	// How the draft drafts, how far ahead, and the oldest engine that runs it
	DraftKind      string   `json:"draft_spec_type,omitempty"`
	DraftDepth     *int     `json:"draft_depth,omitempty"`
	DraftMinEngine string   `json:"draft_min_engine,omitempty"`
	Sampling       Settings `json:"sampling,omitempty"`
	// Oldest engine that runs it, as b and the build's number
	MinEngine string `json:"min_engine,omitempty"`
	// How good it is among the others, out of 100, and the share of its bytes each token reads
	Quality        int      `json:"quality,omitempty"`
	DecodeFraction *float64 `json:"decode_fraction,omitempty"`
	// Offered as the pick for a computer, true unless it says otherwise
	Recommend *bool `json:"recommend,omitempty"`
}

// Tokens it drafts ahead with heads of its own
func (e Entry) Depth() int {
	if e.MTPDepth != nil {
		return *e.MTPDepth
	}
	return 3
}

// How its draft model drafts, draft-dspark unless it says
func (e Entry) DraftSpec() string {
	if e.DraftKind != "" {
		return e.DraftKind
	}
	return "draft-dspark"
}

// Tokens its draft model drafts ahead
func (e Entry) DraftAhead() int {
	if e.DraftDepth != nil {
		return *e.DraftDepth
	}
	return 3
}

// Share of its bytes each token reads, all of them unless it says
func (e Entry) Decode() float64 {
	if e.DecodeFraction != nil {
		return *e.DecodeFraction
	}
	return 1.0
}

// Whether it is offered as the pick for a computer
func (e Entry) Recommended() bool {
	return e.Recommend == nil || *e.Recommend
}

// It drafts tokens with heads built in or one shipped beside it
func (e Entry) Drafts() bool {
	return e.MTP || e.MTPHead != nil
}

// It sees images
func (e Entry) Sees() bool {
	return e.Projector != nil
}

// Bytes of the companions loaded beside its weights: the projector and the drafting head
func (e Entry) CompanionBytes() int64 {
	var total int64
	for _, f := range []*File{e.Projector, e.MTPHead} {
		if f != nil {
			total += f.Size
		}
	}
	return total
}

// Files a download of the variant fetches: its own, then the projector, the draft model and the drafting head
func (e Entry) Downloads(v Variant) []File {
	out := slices.Clone(v.Files)
	for _, f := range []*File{e.Projector, e.Draft, e.MTPHead} {
		if f != nil {
			out = append(out, *f)
		}
	}
	return out
}

// Bytes of a download of the variant
func (e Entry) DownloadSize(v Variant) int64 {
	var total int64
	for _, f := range e.Downloads(v) {
		total += f.Size
	}
	return total
}

// Repository a companion comes from, the model's own when it names none
func (e Entry) RepoOf(f File) string {
	if f.Repo != "" {
		return f.Repo
	}
	return e.Repo
}

// The catalog document
type Document struct {
	Schema int     `json:"schema_version"`
	Models []Entry `json:"models"`
}

// The catalog shipped with this build, as the site publishes it
func Shipped() []byte {
	return slices.Clone(shipped)
}

// Models of a catalog document, an error naming what is wrong with one this build can't use: another version, a model without an id, a
// repository or builds, a build without files, a file without a path or a size, an id given twice
func Parse(data []byte) ([]Entry, error) {
	var doc Document
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("The catalog of local models does not read: %w", err)
	}
	if doc.Schema != Schema {
		return nil, fmt.Errorf("The catalog of local models is of version %d, and this build of icebath reads version %d.", doc.Schema, Schema)
	}
	seen := map[string]bool{}
	for _, entry := range doc.Models {
		switch {
		case entry.ID == "" || entry.Repo == "" || entry.Name == "":
			return nil, errors.New("A model of the catalog has no id, name or repository.")
		case seen[entry.ID]:
			return nil, fmt.Errorf("The catalog lists the model %s twice.", entry.ID)
		case len(entry.Variants) == 0:
			return nil, fmt.Errorf("The model %s of the catalog has no build.", entry.ID)
		case entry.Trained <= 0:
			return nil, fmt.Errorf("The model %s of the catalog says no window it was trained for.", entry.ID)
		}
		seen[entry.ID] = true
		for _, variant := range entry.Variants {
			if len(variant.Files) == 0 || variant.Quant == "" {
				return nil, fmt.Errorf("A build of %s in the catalog has no files or no quantization.", entry.ID)
			}
			for _, f := range entry.Downloads(variant) {
				if f.Path == "" || f.Size <= 0 {
					return nil, fmt.Errorf("A file of %s in the catalog has no path or no size.", entry.ID)
				}
			}
		}
	}
	return doc.Models, nil
}

// Nil when a catalog document is one this build reads, which the site checks before it publishes one
func Check(data []byte) error {
	_, err := Parse(data)
	return err
}

// The catalog in use: the one read last from icebath.app, kept in a folder every icebath of the computer shares, otherwise the shipped one
type Catalog struct {
	// File the catalog read from the site is kept in
	file string
	mu   sync.Mutex
	// Models in use, the version of the file they came from (fsx.Settled), empty for none or one read while it changed a moment ago, and
	// when the site was last asked
	entries []Entry
	version string
	asked   time.Time
}

// The catalog kept in the folder, the shipped one until the site was read
func New(dir string) *Catalog {
	entries, err := Parse(shipped)
	if err != nil {
		panic("catalog: the shipped catalog of local models does not read: " + err.Error())
	}
	return &Catalog{file: filepath.Join(dir, "catalog.json"), entries: entries}
}

// Models of the catalog in use, the file kept read again once its version moved, as another icebath wrote it, and on each call while it
// changed a moment ago, as a change right after it may keep its version
func (c *Catalog) Entries() []Entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if version, settled := fsx.Settled(c.file); version != "" && (version != c.version || !settled) {
		if data, err := os.ReadFile(c.file); err == nil {
			if entries, err := Parse(data); err == nil {
				c.entries, c.version = entries, ""
				if settled {
					c.version = version
				}
			}
		}
	}
	return slices.Clone(c.entries)
}

// The catalog's model of the id, false for one it lists none of
func (c *Catalog) Entry(id string) (Entry, bool) {
	for _, entry := range c.Entries() {
		if entry.ID == id {
			return entry, true
		}
	}
	return Entry{}, false
}

// Entry and build a model id of the server names, false for a model no build of the catalog is
func (c *Catalog) Owner(model string) (Entry, Variant, bool) {
	for _, entry := range c.Entries() {
		for _, variant := range entry.Variants {
			if variant.Model() == model {
				return entry, variant, true
			}
		}
	}
	return Entry{}, Variant{}, false
}

// Reads the catalog from icebath.app again unless it was asked within the hours it is kept, or forced, through the proxy of the
// environment. One that reads is kept for every icebath of the computer. Whether it changed what is in use
func (c *Catalog) Refresh(ctx context.Context, env httpx.Env, force bool) (bool, error) {
	c.mu.Lock()
	if !force && time.Since(c.asked) < Fresh {
		c.mu.Unlock()
		return false, nil
	}
	c.asked = time.Now()
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, URL, nil)
	if err != nil {
		return false, err
	}
	response, err := httpx.Client(env, 0).Do(request)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return false, fmt.Errorf("icebath.app answered the catalog of local models with HTTP status %d.", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return false, err
	}
	entries, err := Parse(data)
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	before, _ := json.Marshal(c.entries)
	after, _ := json.Marshal(entries)
	if err := fsx.Write(c.file, data, 0o644); err != nil {
		return false, err
	}
	// The file just written is read again until it settles, so a write of another icebath right after this one is never missed
	c.entries, c.version = entries, ""
	return !bytes.Equal(before, after), nil
}
