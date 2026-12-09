package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/gguf"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// hub is Hugging Face, which serves the models.
const hub = "https://huggingface.co"

// roughExtra is the bytes a model's window and the runtime take beside its weights, for a build with an unread header.
const roughExtra = int64(4) << 30

// hubFresh is how long a repository's Hugging Face answer is used before Hugging Face is asked again.
const hubFresh = 5 * time.Minute

// firstRange is the size of the first ranged read of a file's header, and largestRange the size limit for the reads after it.
const (
	firstRange   = int64(64) << 10
	largestRange = int64(32) << 20
)

// peekers is how many files' headers are read from Hugging Face at a time.
const peekers = 6

// Repo is a Hugging Face repository that ships models in the GGUF format.
type Repo struct {
	ID               string
	Downloads, Likes int64
	Updated          time.Time
	// Gated reports that the repository asks the user to accept its terms on Hugging Face before a download.
	Gated bool
	// Pipeline is the repository's task on Hugging Face, such as text-generation. It is empty when the repository does not state a task.
	Pipeline string
}

// HubFile is one repository file: its path, size and the sha256 Hugging Face stores for its bytes.
type HubFile struct {
	Path   string
	Size   int64
	SHA256 string
}

// HubBuild is one build of a repository: its quantization, its files with the parts of a split together, their size, and how it fits this
// computer.
type HubBuild struct {
	Quant string
	Paths []string
	Size  int64
	// Fit says in words whether it fits on the graphics, with the computer's memory, or not at all.
	Fit  string
	Fits bool
}

var hubHeld struct {
	mu    sync.Mutex
	trees map[string]heldTree
	cards map[string]heldCard
}

type heldTree struct {
	at    time.Time
	files map[string]HubFile
}

type heldCard struct {
	at   time.Time
	card Card
	err  error
}

// hubHeaders returns the headers for every request to Hugging Face in the profile's environment: the HF_TOKEN token when the environment
// sets it, which a gated or private repository requires for its files and its listing.
func hubHeaders(cfg *config.Config) map[string]string {
	if token := cmp.Or(cfg.Getenv("HF_TOKEN"), cfg.Getenv("HUGGING_FACE_HUB_TOKEN")); token != "" {
		return map[string]string{"Authorization": "Bearer " + token}
	}
	return nil
}

// hubRequest sends a request to Hugging Face in the profile's environment, with the environment's token when it sets one and the address
// is on Hugging Face's origin, so an address an answer names on another origin never gets the token.
func hubRequest(ctx context.Context, cfg *config.Config, address string, extra map[string]string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", provider.UserAgent("icebath-local-models"))
	if httpx.SameBaseOrigin(hub, address) {
		for name, value := range hubHeaders(cfg) {
			request.Header.Set(name, value)
		}
	}
	for name, value := range extra {
		request.Header.Set(name, value)
	}
	response, err := httpx.Client(cfg.Getenv, 0).Do(request)
	if err != nil {
		return nil, fmt.Errorf("Hugging Face could not be reached: %w", err)
	}
	return response, nil
}

// hubRefusal returns the error for a Hugging Face answer that is not a success.
func hubRefusal(status int, address string) error {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return errors.New("Hugging Face requires a sign-in to read this. Put your account's token in HF_TOKEN in the profile's .env, " +
			"and accept the model's terms on its page.")
	case http.StatusNotFound:
		return fmt.Errorf("Hugging Face has no repository or file at %s.", strings.TrimPrefix(address, hub))
	}
	return fmt.Errorf("Hugging Face answered with HTTP status %d.", status)
}

// hubGet decodes the JSON answer from Hugging Face's API into the value given, and returns the next page's address from the answer's
// links, a relative link read against the address that answered. The address is empty when the answer does not link a next page, and
// when the link leaves the origin of the address asked, so a listing never follows a link to another origin.
func hubGet(ctx context.Context, cfg *config.Config, address string, into any) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	response, err := hubRequest(ctx, cfg, address, nil)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK {
		return "", hubRefusal(response.StatusCode, address)
	}
	next := ""
	if link, err := url.Parse(nextPage(response.Header.Get("Link"))); err == nil && link.String() != "" {
		if page := response.Request.URL.ResolveReference(link).String(); httpx.SameBaseOrigin(address, page) {
			next = page
		}
	}
	return next, json.Unmarshal(data, into)
}

// nextPage returns the next page's address from a Link header. It is empty when the header does not give a next page.
func nextPage(link string) string {
	for part := range strings.SplitSeq(link, ",") {
		target, params, ok := strings.Cut(strings.TrimSpace(part), ";")
		if ok && strings.Contains(strings.ReplaceAll(params, " ", ""), `rel="next"`) {
			return strings.Trim(strings.TrimSpace(target), "<>")
		}
	}
	return ""
}

// hubRepo is one repository in Hugging Face's models listing, with the fields icebath asks the listing to expand.
type hubRepo struct {
	ID        string   `json:"id"`
	Downloads int64    `json:"downloads"`
	Likes     int64    `json:"likes"`
	Modified  string   `json:"lastModified"`
	Gated     any      `json:"gated"`
	Pipeline  string   `json:"pipeline_tag"`
	Tags      []string `json:"tags"`
}

func (l hubRepo) repo() Repo {
	updated, _ := time.Parse(time.RFC3339, l.Modified)
	gated := false
	switch t := l.Gated.(type) {
	case bool:
		gated = t
	case string:
		gated = t != "" && t != "false"
	}
	return Repo{ID: l.ID, Downloads: l.Downloads, Likes: l.Likes, Updated: updated, Gated: gated, Pipeline: l.Pipeline}
}

// ggufListing returns GGUF library repositories in Hugging Face's own order, most downloaded first, read page by page up to the page
// count. query adds the listing's own filters, such as search or filter.
func ggufListing(ctx context.Context, cfg *config.Config, query url.Values, pages int) ([]hubRepo, error) {
	query.Set("library", "gguf")
	query.Set("sort", "downloads")
	query.Set("direction", "-1")
	query.Set("limit", "30")
	for _, field := range []string{"downloads", "likes", "lastModified", "gated", "pipeline_tag", "tags"} {
		query.Add("expand[]", field)
	}
	address := hub + "/api/models?" + query.Encode()
	var out []hubRepo
	for page := 0; page < pages && address != ""; page++ {
		var found []hubRepo
		next, err := hubGet(ctx, cfg, address, &found)
		if err != nil {
			if page > 0 {
				return out, nil
			}
			return nil, err
		}
		out = append(out, found...)
		address = next
	}
	return out, nil
}

// Search returns the repositories of GGUF models that match the words, most downloaded first.
func (e *Engine) Search(ctx context.Context, cfg *config.Config, words string) ([]Repo, error) {
	found, err := ggufListing(ctx, cfg, url.Values{"search": {strings.TrimSpace(words)}}, 2)
	if err != nil {
		return nil, err
	}
	out := make([]Repo, 0, len(found))
	for _, l := range found {
		out = append(out, l.repo())
	}
	return out, nil
}

// treeEntry is one entry in a repository's file tree on Hugging Face.
type treeEntry struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	LFS  struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	} `json:"lfs"`
}

// tree returns a repository's files at a revision with each file's sha256, cached for a few minutes.
func (e *Engine) tree(ctx context.Context, cfg *config.Config, repo, revision string) (map[string]HubFile, error) {
	key := repo + "@" + revision
	hubHeld.mu.Lock()
	if hubHeld.trees == nil {
		hubHeld.trees = map[string]heldTree{}
	}
	held, ok := hubHeld.trees[key]
	hubHeld.mu.Unlock()
	if ok && time.Since(held.at) < hubFresh {
		return held.files, nil
	}
	var entries []treeEntry
	address := fmt.Sprintf("%s/api/models/%s/tree/%s?recursive=true", hub, repo, url.PathEscape(revision))
	for address != "" {
		var page []treeEntry
		next, err := hubGet(ctx, cfg, address, &page)
		if err != nil {
			return nil, err
		}
		entries = append(entries, page...)
		address = next
	}
	files := map[string]HubFile{}
	for _, f := range entries {
		if f.Type != "file" {
			continue
		}
		file := HubFile{Path: f.Path, Size: f.Size}
		if f.LFS.OID != "" {
			file.SHA256, file.Size = strings.ToLower(f.LFS.OID), cmp.Or(f.LFS.Size, f.Size)
		}
		files[f.Path] = file
	}
	hubHeld.mu.Lock()
	hubHeld.trees[key] = heldTree{at: time.Now(), files: files}
	hubHeld.mu.Unlock()
	return files, nil
}

// Card is the repository facts Hugging Face states: the revision, the base models on its card, its licence and its task.
type Card struct {
	SHA      string
	Base     []string
	License  string
	Pipeline string
}

// card returns the repository facts Hugging Face states, cached for an hour.
func (e *Engine) card(ctx context.Context, cfg *config.Config, repo string) (Card, error) {
	hubHeld.mu.Lock()
	if hubHeld.cards == nil {
		hubHeld.cards = map[string]heldCard{}
	}
	held, ok := hubHeld.cards[repo]
	hubHeld.mu.Unlock()
	if ok && time.Since(held.at) < time.Hour {
		return held.card, held.err
	}
	var answer struct {
		SHA      string `json:"sha"`
		Pipeline string `json:"pipeline_tag"`
		Card     struct {
			License     any    `json:"license"`
			LicenseName string `json:"license_name"`
			Base        any    `json:"base_model"`
		} `json:"cardData"`
		Tags []string `json:"tags"`
	}
	_, err := hubGet(ctx, cfg, fmt.Sprintf("%s/api/models/%s", hub, repo), &answer)
	c := Card{SHA: answer.SHA, Pipeline: answer.Pipeline, Base: texts(answer.Card.Base), License: first(texts(answer.Card.License))}
	if c.License == "other" && answer.Card.LicenseName != "" {
		c.License = answer.Card.LicenseName
	}
	for _, tag := range answer.Tags {
		if rest, ok := strings.CutPrefix(tag, "license:"); ok && c.License == "" {
			c.License = rest
		}
	}
	hubHeld.mu.Lock()
	hubHeld.cards[repo] = heldCard{at: time.Now(), card: c, err: err}
	hubHeld.mu.Unlock()
	return c, err
}

// texts returns a card value that is a string or a list of strings as a list.
func texts(value any) []string {
	switch t := value.(type) {
	case string:
		if t = strings.TrimSpace(t); t != "" {
			return []string{t}
		}
	case []any:
		var out []string
		for _, item := range t {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	}
	return nil
}

func first(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// License returns the licence on a repository's card, such as apache-2.0. It is empty when the card does not state a licence or Hugging
// Face does not answer.
func (e *Engine) License(ctx context.Context, cfg *config.Config, repo string) string {
	c, _ := e.card(ctx, cfg, repo)
	return c.License
}

// resolve returns the download address for a repository file at a revision.
func resolve(repo, revision, file string) string {
	parts := strings.Split(file, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return fmt.Sprintf("%s/%s/resolve/%s/%s", hub, repo, url.PathEscape(revision), strings.Join(parts, "/"))
}

// ranged reads a Hugging Face file from its start, one range of bytes at a time, each range twice as large as the previous range, so a
// header read fetches little more than the header.
type ranged struct {
	ctx     context.Context
	cfg     *config.Config
	address string
	at      int64
	chunk   int64
	body    io.ReadCloser
	// whole reports that the server sent the rest of the file in one answer.
	whole, done bool
	asked       int
}

func (r *ranged) Read(p []byte) (int, error) {
	for {
		if r.done {
			return 0, io.EOF
		}
		if r.body == nil {
			if err := r.open(); err != nil {
				return 0, err
			}
			continue
		}
		n, err := r.body.Read(p)
		r.at += int64(n)
		if errors.Is(err, io.EOF) {
			r.body.Close()
			r.body = nil
			r.done = r.whole
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (r *ranged) open() error {
	if r.asked >= 64 {
		return fmt.Errorf("%s did not end its header within 64 reads.", r.address)
	}
	r.asked++
	response, err := hubRequest(r.ctx, r.cfg, r.address, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", r.at, r.at+r.chunk-1)})
	if err != nil {
		return err
	}
	switch response.StatusCode {
	case http.StatusPartialContent:
		r.body = response.Body
		r.chunk = min(r.chunk*2, largestRange)
	case http.StatusOK:
		if _, err := io.CopyN(io.Discard, response.Body, r.at); err != nil {
			response.Body.Close()
			return err
		}
		r.body, r.whole = response.Body, true
	case http.StatusRequestedRangeNotSatisfiable:
		response.Body.Close()
		r.done = true
	default:
		response.Body.Close()
		return hubRefusal(response.StatusCode, r.address)
	}
	return nil
}

func (r *ranged) Close() {
	if r.body != nil {
		r.body.Close()
		r.body = nil
	}
}

// remoteHeader reads a repository file's header with ranged reads: up to its first tokenizer key when peeking, otherwise its metadata and
// tensor table.
func remoteHeader(ctx context.Context, cfg *config.Config, repo, revision, file string, peek bool) (*gguf.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	r := &ranged{ctx: ctx, cfg: cfg, address: resolve(repo, revision, file), chunk: firstRange}
	defer r.Close()
	if peek {
		return gguf.Peek(r, file)
	}
	return gguf.Decode(r, file)
}

// Head is the facts at the start of a model file: its network, name and quantization, and whether the file is an image projector.
type Head struct {
	Architecture string `json:"architecture,omitempty"`
	Network      string `json:"network,omitempty"`
	Name         string `json:"name,omitempty"`
	Quant        string `json:"quant,omitempty"`
	FileType     string `json:"file_type,omitempty"`
	Projector    bool   `json:"projector,omitempty"`
}

func headOf(h *gguf.Header) Head {
	return Head{Architecture: h.Architecture(), Network: h.Network(), Name: h.Text("general.name"), Quant: h.Quant(), FileType: h.FileType(),
		Projector: h.Projector()}
}

// Sketch is the facts in a build's full header, saved so a build is priced, described and paired without another read.
type Sketch struct {
	Head    Head       `json:"head"`
	Profile Profile    `json:"profile"`
	Facts   gguf.Facts `json:"facts"`
	// Vocab is the digest of the vocabulary, NextN the layers that draft tokens past the next, and Repos the repositories the file states
	// it comes from.
	Vocab string   `json:"vocab,omitempty"`
	NextN int64    `json:"next_n,omitempty"`
	Repos []string `json:"repos,omitempty"`
	// Size is the bytes of the build's files.
	Size int64 `json:"size"`
}

func sketchOf(h *gguf.Header, size int64) Sketch {
	facts := h.Facts()
	facts.Template = ""
	return Sketch{Head: headOf(h), Profile: ProfileOf(h), Facts: facts, Vocab: h.VocabDigest(), NextN: h.NextN(), Repos: h.Repos(), Size: size}
}

// headerCache is the header facts read from Hugging Face files, by each file's sha256, saved in the profile's cache folder. A file with a
// sha256 never changes.
type headerCache struct {
	Heads    map[string]Head   `json:"heads,omitempty"`
	Sketches map[string]Sketch `json:"sketches,omitempty"`
}

var headersFile sync.Mutex

// cacheFile returns a file's path in the profile's cache folder.
func cacheFile(cfg *config.Config, name string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", name)
}

func readHeaders(cfg *config.Config) headerCache {
	var c headerCache
	if data, err := os.ReadFile(cacheFile(cfg, "local_models_headers.json")); err == nil {
		_ = json.Unmarshal(data, &c)
	}
	return c
}

func keepHeaders(cfg *config.Config, change func(c *headerCache)) {
	headersFile.Lock()
	defer headersFile.Unlock()
	_ = fsx.UpdateJSON(cacheFile(cfg, "local_models_headers.json"), 0o644, func(c *headerCache) error {
		if c.Heads == nil {
			c.Heads = map[string]Head{}
		}
		if c.Sketches == nil {
			c.Sketches = map[string]Sketch{}
		}
		change(c)
		return nil
	})
}

// remoteFile is one repository model file, with a split's parts together, and the facts at its start.
type remoteFile struct {
	Repo     string
	Revision string
	Paths    []string
	Digests  []string
	Size     int64
	Head     Head
}

// key returns what the file's reads are kept under: the sha256 of its first part, otherwise its place in its repository.
func (f remoteFile) key() string {
	if len(f.Digests) > 0 && f.Digests[0] != "" {
		return f.Digests[0] + fmt.Sprintf("/%d", len(f.Paths))
	}
	return f.Repo + "@" + f.Revision + "/" + f.Paths[0]
}

// Model returns the id the server knows the file by.
func (f remoteFile) Model() string {
	return gguf.ModelOf(f.Paths[0])
}

// Study is a repository's model files, told apart by their headers: the builds of the repository's main network, the image projectors, and
// the files with other networks, such as draft models.
type Study struct {
	Repo, Revision string
	Files          map[string]HubFile
	Builds         []remoteFile
	Projectors     []remoteFile
	Others         []remoteFile
}

// study reads a repository's files and the start of each model file's header, then tells its files apart.
func (e *Engine) study(ctx context.Context, cfg *config.Config, repo string) (*Study, error) {
	files, err := e.tree(ctx, cfg, repo, "main")
	if err != nil {
		return nil, err
	}
	splits := map[string]*remoteFile{}
	var all []*remoteFile
	for _, p := range slices.Sorted(func(yield func(string) bool) {
		for p := range files {
			if !yield(p) {
				return
			}
		}
	}) {
		if !strings.HasSuffix(strings.ToLower(p), ".gguf") {
			continue
		}
		f := files[p]
		if m := gguf.SplitPart.FindStringSubmatchIndex(p); m != nil {
			stem := p[:m[0]]
			group, ok := splits[stem]
			if !ok {
				group = &remoteFile{Repo: repo, Revision: "main"}
				splits[stem] = group
				all = append(all, group)
			}
			group.Paths, group.Digests, group.Size = append(group.Paths, p), append(group.Digests, f.SHA256), group.Size+f.Size
			continue
		}
		all = append(all, &remoteFile{Repo: repo, Revision: "main", Paths: []string{p}, Digests: []string{f.SHA256}, Size: f.Size})
	}
	held := readHeaders(cfg)
	learned := map[string]Head{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, peekers)
	for _, f := range all {
		if head, ok := held.Heads[f.key()]; ok {
			f.Head = head
			continue
		}
		wg.Add(1)
		go func(f *remoteFile) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			h, err := remoteHeader(ctx, cfg, repo, "main", f.Paths[0], true)
			if err != nil {
				return
			}
			mu.Lock()
			f.Head = headOf(h)
			learned[f.key()] = f.Head
			mu.Unlock()
		}(f)
	}
	wg.Wait()
	if len(learned) > 0 {
		keepHeaders(cfg, func(c *headerCache) {
			for key, head := range learned {
				c.Heads[key] = head
			}
		})
	}
	s := &Study{Repo: repo, Revision: "main", Files: files}
	counts := map[string]int{}
	sizes := map[string]int64{}
	for _, f := range all {
		if f.Head.Network != "" && !f.Head.Projector {
			counts[f.Head.Network]++
			sizes[f.Head.Network] += f.Size
		}
	}
	main := ""
	for network := range counts {
		if main == "" || counts[network] > counts[main] || counts[network] == counts[main] && sizes[network] > sizes[main] {
			main = network
		}
	}
	for _, f := range all {
		switch {
		case f.Head.Network == "":
		case f.Head.Projector:
			s.Projectors = append(s.Projectors, *f)
		case f.Head.Network == main:
			if f.Head.Quant == "" {
				f.Head.Quant = gguf.QuantOfName(path.Base(f.Paths[0]))
			}
			s.Builds = append(s.Builds, *f)
		default:
			s.Others = append(s.Others, *f)
		}
	}
	slices.SortStableFunc(s.Builds, func(x, y remoteFile) int { return cmp.Compare(y.Size, x.Size) })
	return s, nil
}

// Projector returns the projector of images the repository ships, 16 bit ones first, then 32 bit, then 8 bit, then the largest. It is
// nil when the repository ships none.
func (s *Study) Projector() *remoteFile {
	if len(s.Projectors) == 0 {
		return nil
	}
	rank := func(f remoteFile) int {
		if i := slices.Index([]string{"BF16", "F16", "F32", "Q8_0"}, cmp.Or(f.Head.FileType, f.Head.Quant)); i >= 0 {
			return i
		}
		return 9
	}
	sorted := slices.Clone(s.Projectors)
	slices.SortStableFunc(sorted, func(x, y remoteFile) int { return cmp.Or(cmp.Compare(rank(x), rank(y)), cmp.Compare(y.Size, x.Size)) })
	return &sorted[0]
}

// sketch returns the facts in a build's full header, read from Hugging Face once and saved by its sha256.
func (e *Engine) sketch(ctx context.Context, cfg *config.Config, f remoteFile) (Sketch, error) {
	if held, ok := readHeaders(cfg).Sketches[f.key()]; ok {
		return held, nil
	}
	parts := make([]*gguf.Header, 0, len(f.Paths))
	for i, p := range f.Paths {
		h, err := remoteHeader(ctx, cfg, f.Repo, f.Revision, p, false)
		if err != nil {
			if i == 0 {
				return Sketch{}, err
			}
			continue
		}
		parts = append(parts, h)
	}
	joined := gguf.Join(parts)
	joined.Path = f.Paths[0]
	s := sketchOf(joined, f.Size)
	keepHeaders(cfg, func(c *headerCache) { c.Sketches[f.key()] = s })
	return s, nil
}

// priced returns a build's profile: from its own header after a read, otherwise another build's profile on the same network, scaled to
// the build's size. ok is false when no build on the network was read.
func priced(f remoteFile, read map[string]Sketch, network Sketch, known bool) (Profile, bool) {
	if s, ok := read[f.key()]; ok {
		return s.Profile, true
	}
	if !known {
		return Profile{}, false
	}
	p := network.Profile.Scaled(f.Size, network.Size)
	p.Name = f.Model()
	return p, true
}

// fitText says in words how a build's plan fits this computer.
func fitText(plan Plan) (string, bool) {
	switch {
	case plan.Decision == nil:
		return "Needs more memory than this computer has", false
	case plan.Decision.Spilled():
		return fmt.Sprintf("Fits with the computer's memory at a window of %dK, slower", plan.Decision.Window/1024), true
	}
	return fmt.Sprintf("Fits on the graphics at a window of %dK", plan.Decision.Window/1024), true
}

// Files returns the builds of a repository's model, largest first, each priced for this computer from a header on the hub. Projectors and
// files with other networks, such as draft models, are left out.
func (e *Engine) Files(ctx context.Context, cfg *config.Config, repo string) ([]HubBuild, error) {
	s, err := e.study(ctx, cfg, repo)
	if err != nil {
		return nil, err
	}
	b := e.Budget(true)
	network, known := e.networkSketch(ctx, cfg, s, b)
	read := readHeaders(cfg).Sketches
	archs := e.Architectures()
	builds := make([]HubBuild, 0, len(s.Builds))
	for _, f := range s.Builds {
		build := HubBuild{Quant: cmp.Or(f.Head.Quant, path.Base(f.Paths[0])), Paths: f.Paths, Size: f.Size}
		if p, ok := priced(f, read, network, known); ok {
			plan := PlanLaunch(Loaded(withArch(p, archs), b), b, false, Overhead+e.projectorBytes(s), 0)
			build.Fit, build.Fits = fitText(plan)
		} else {
			need := f.Size + roughExtra
			switch {
			case need <= b.Usable:
				build.Fit, build.Fits = "Fits on the graphics", true
			case need <= b.Usable+b.RAM:
				build.Fit, build.Fits = "Fits with the computer's memory, slower", true
			default:
				build.Fit = "Needs more memory than this computer has"
			}
		}
		builds = append(builds, build)
	}
	return builds, nil
}

// projectorBytes returns the size of the image projector that a download from the repository brings beside the model.
func (e *Engine) projectorBytes(s *Study) int64 {
	if p := s.Projector(); p != nil {
		return p.Size
	}
	return 0
}

// networkSketch returns the full header facts for one build on the repository's main network: a build read earlier, otherwise the build
// that a rough estimate picks for this computer, read now. ok is false when no build can be read.
func (e *Engine) networkSketch(ctx context.Context, cfg *config.Config, s *Study, b Budget) (Sketch, bool) {
	if len(s.Builds) == 0 {
		return Sketch{}, false
	}
	read := readHeaders(cfg).Sketches
	for _, f := range s.Builds {
		if held, ok := read[f.key()]; ok {
			return held, true
		}
	}
	pick := roughPick(s.Builds, b)
	got, err := e.sketch(ctx, cfg, pick)
	return got, err == nil
}

// roughPick returns the largest build that fits on the graphics with the rough extra, otherwise the largest build that fits with the
// computer's memory, otherwise the smallest build.
func roughPick(builds []remoteFile, b Budget) remoteFile {
	for _, limit := range []int64{b.Usable, b.Usable + b.RAM} {
		for _, f := range builds {
			if f.Size+roughExtra <= limit {
				return f
			}
		}
	}
	return builds[len(builds)-1]
}

// related returns the GGUF repositories with one of the models as their base, most downloaded first, without the repository itself.
func related(ctx context.Context, cfg *config.Config, repo string, bases []string) []string {
	var out []string
	for _, base := range bases {
		found, err := ggufListing(ctx, cfg, url.Values{"filter": {"base_model:" + base}}, 1)
		if err != nil {
			continue
		}
		for _, l := range found {
			if l.ID != repo && !slices.Contains(out, l.ID) {
				out = append(out, l.ID)
			}
		}
	}
	return out
}

// generation returns the sampling defaults a repository's generation config states, as preset keys. It is nil when the repository has no
// generation config or the config does not sample.
func generation(ctx context.Context, cfg *config.Config, repo string) []gguf.Setting {
	var stated map[string]any
	if _, err := hubGet(ctx, cfg, resolve(repo, "main", "generation_config.json"), &stated); err != nil {
		return nil
	}
	if sample, ok := stated["do_sample"].(bool); ok && !sample {
		return nil
	}
	var out []gguf.Setting
	for _, name := range []string{"temperature", "top_p", "top_k", "min_p", "repetition_penalty", "presence_penalty"} {
		key := strings.Replace(name, "repetition_penalty", "repeat_penalty", 1)
		if s, ok := gguf.SamplingSetting(key, stated[name]); ok {
			out = append(out, s)
		}
	}
	return out
}
