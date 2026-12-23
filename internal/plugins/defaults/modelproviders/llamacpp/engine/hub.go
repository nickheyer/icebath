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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/gguf"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// hub is the Hugging Face base URL.
const hub = "https://huggingface.co"

// roughExtra estimates context and runtime memory overhead when a build header has not been read.
const roughExtra = int64(4) << 30

// hubFresh is the cache TTL for Hugging Face tree responses.
const hubFresh = 5 * time.Minute

// firstRange and largestRange bound HTTP range requests when reading GGUF headers.
const (
	firstRange   = int64(64) << 10
	largestRange = int64(32) << 20
)

// peekers limits concurrent remote GGUF header peeks.
const peekers = 6

// Repo represents a Hugging Face GGUF repository.
type Repo struct {
	ID               string
	Downloads, Likes int64
	Updated          time.Time
	// True if downloading requires accepting repository terms on Hugging Face.
	Gated bool
	// Pipeline task tag on Hugging Face (for example, text-generation), or empty if unspecified.
	Pipeline string
}

// HubFile describes a repository file and its SHA-256 digest.
type HubFile struct {
	Path   string
	Size   int64
	SHA256 string
}

// HubBuild describes a quantized model build in a repository and its hardware fit.
type HubBuild struct {
	Quant string
	Paths []string
	Size  int64
	// Human-readable summary of how the build fits available memory.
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

// hubHeaders returns authorization headers for Hugging Face requests when HF_TOKEN or HUGGING_FACE_HUB_TOKEN is set.
func hubHeaders(cfg *config.Config) map[string]string {
	if token := cmp.Or(cfg.Getenv("HF_TOKEN"), cfg.Getenv("HUGGING_FACE_HUB_TOKEN")); token != "" {
		return map[string]string{"Authorization": "Bearer " + token}
	}
	return nil
}

// hubRequest sends a GET request to Hugging Face, attaching auth headers only for same-origin requests.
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
		return nil, fmt.Errorf("Failed to reach Hugging Face: %w", err)
	}
	return response, nil
}

// hubRefusal converts non-200 Hugging Face HTTP responses into actionable errors.
func hubRefusal(status int, address string) error {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return errors.New("Hugging Face authentication required. Set HF_TOKEN in the profile .env file and accept the model terms on Hugging Face.")
	case http.StatusNotFound:
		return fmt.Errorf("Repository or file not found on Hugging Face: %s.", strings.TrimPrefix(address, hub))
	}
	return fmt.Errorf("Hugging Face returned HTTP %d.", status)
}

// hubGet fetches JSON from address into into and returns the next same-origin pagination URL from the Link header.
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

// nextPage extracts the rel="next" target URL from an HTTP Link header.
func nextPage(link string) string {
	for part := range strings.SplitSeq(link, ",") {
		target, params, ok := strings.Cut(strings.TrimSpace(part), ";")
		if ok && strings.Contains(strings.ReplaceAll(params, " ", ""), `rel="next"`) {
			return strings.Trim(strings.TrimSpace(target), "<>")
		}
	}
	return ""
}

// hubRepo maps expanded fields from the Hugging Face models API.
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

// ggufListing fetches paginated GGUF repositories from Hugging Face sorted by downloads.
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

// Search queries Hugging Face for GGUF repositories matching words, sorted by downloads.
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

// treeEntry maps one file entry from the Hugging Face tree API.
type treeEntry struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	LFS  struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	} `json:"lfs"`
}

// tree returns a repository's file tree at revision, cached for hubFresh.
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

// Card stores repository metadata from the Hugging Face model card API.
type Card struct {
	SHA      string
	Base     []string
	License  string
	Pipeline string
}

// card fetches repository metadata from Hugging Face and caches it for one hour.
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

// texts normalizes a string or string slice field from a model card.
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

// License returns the repository license identifier (for example, apache-2.0), or empty if unavailable.
func (e *Engine) License(ctx context.Context, cfg *config.Config, repo string) string {
	c, _ := e.card(ctx, cfg, repo)
	return c.License
}

// resolve builds the Hugging Face download URL for file at revision.
func resolve(repo, revision, file string) string {
	parts := strings.Split(file, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return fmt.Sprintf("%s/%s/resolve/%s/%s", hub, repo, url.PathEscape(revision), strings.Join(parts, "/"))
}

// ranged streams a remote file using exponentially growing HTTP range requests to minimize header transfer.
type ranged struct {
	ctx     context.Context
	cfg     *config.Config
	address string
	at      int64
	chunk   int64
	body    io.ReadCloser
	// whole is true when the server ignored Range and returned the full body.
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
		return fmt.Errorf("GGUF header in %s exceeded 64 range requests.", r.address)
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

// remoteHeader reads a remote GGUF header (peeking metadata or decoding the full header and tensor table).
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

// Head summarizes model identity and quantization parsed from the start of a GGUF header.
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

// Sketch caches full header metadata and memory profile for a model build.
type Sketch struct {
	Head    Head       `json:"head"`
	Profile Profile    `json:"profile"`
	Facts   gguf.Facts `json:"facts"`
	// Vocab is the vocabulary digest, NextN is MTP layer count, and Repos lists upstream repositories.
	Vocab string   `json:"vocab,omitempty"`
	NextN int64    `json:"next_n,omitempty"`
	Repos []string `json:"repos,omitempty"`
	// Total byte size across all build files.
	Size int64 `json:"size"`
}

func sketchOf(h *gguf.Header, size int64) Sketch {
	facts := h.Facts()
	facts.Template = ""
	return Sketch{Head: headOf(h), Profile: ProfileOf(h), Facts: facts, Vocab: h.VocabDigest(), NextN: h.NextN(), Repos: h.Repos(), Size: size}
}

// headerCache stores remote GGUF header metadata indexed by SHA-256 in the profile cache directory.
type headerCache struct {
	Heads    map[string]Head   `json:"heads,omitempty"`
	Sketches map[string]Sketch `json:"sketches,omitempty"`
}

var headersFile sync.Mutex

// cacheFile returns a path inside the profile cache directory.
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

// remoteFile groups a single or multi-part remote GGUF build.
type remoteFile struct {
	Repo     string
	Revision string
	Paths    []string
	Digests  []string
	Size     int64
	Head     Head
}

// key returns the cache key for f (first part SHA-256 or repo/revision/path).
func (f remoteFile) key() string {
	if len(f.Digests) > 0 && f.Digests[0] != "" {
		return f.Digests[0] + fmt.Sprintf("/%d", len(f.Paths))
	}
	return f.Repo + "@" + f.Revision + "/" + f.Paths[0]
}

// Model returns the server model ID derived from the first file path.
func (f remoteFile) Model() string {
	return gguf.ModelOf(f.Paths[0])
}

// Study classifies a repository's GGUF files into main builds, vision projectors, and auxiliary models.
type Study struct {
	Repo, Revision string
	Files          map[string]HubFile
	Builds         []remoteFile
	Projectors     []remoteFile
	Others         []remoteFile
}

// study inspects a repository tree and peeks each GGUF file header to classify builds.
func (e *Engine) study(ctx context.Context, cfg *config.Config, repo string) (*Study, error) {
	files, err := e.tree(ctx, cfg, repo, "main")
	if err != nil {
		return nil, err
	}
	splits := map[string]*remoteFile{}
	var all []*remoteFile
	parts := gguf.SplitPart()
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
		if m := parts.FindStringSubmatchIndex(p); m != nil {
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

// Projector selects the preferred image projector file (16-bit, then 32-bit, then 8-bit, largest first), or nil if none.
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

// sketch fetches and caches the full header Sketch for f.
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
	// Catalog fits read the kept sketches, so a build read for the first time sharpens the fit of its model.
	e.restock()
	return s, nil
}

// priced returns the cached Profile for f, or scales network's Profile proportionally.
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

// fitText formats a human-readable fit summary for plan.
func fitText(plan Plan) (string, bool) {
	switch {
	case plan.Decision == nil:
		return "Exceeds available GPU and system memory", false
	case plan.Decision.Spilled():
		return fmt.Sprintf("Fits with system RAM spill at %dK context (slower)", plan.Decision.Window/1024), true
	}
	return fmt.Sprintf("Fits on GPU at %dK context", plan.Decision.Window/1024), true
}

// Files lists a repository's main model builds sorted largest first with hardware fit summaries.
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
				build.Fit, build.Fits = "Fits on GPU", true
			case need <= b.Usable+b.RAM:
				build.Fit, build.Fits = "Fits with system RAM spill (slower)", true
			default:
				build.Fit = "Exceeds available GPU and system memory"
			}
		}
		builds = append(builds, build)
	}
	return builds, nil
}

// projectorBytes returns the byte size of the repository's selected projector, or 0.
func (e *Engine) projectorBytes(s *Study) int64 {
	if p := s.Projector(); p != nil {
		return p.Size
	}
	return 0
}

// networkSketch returns a cached Sketch for a build on the main network, or fetches one for roughPick.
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

// roughPick selects the largest build fitting on GPU, or in total memory if none fits on GPU, or the smallest build.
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

// related returns other GGUF repositories sharing any base model in bases, sorted by downloads.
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

// generation extracts sampling defaults from generation_config.json when do_sample is enabled.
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
