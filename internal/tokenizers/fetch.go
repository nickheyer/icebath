package tokenizers

import (
	"cmp"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/power"
	tokenizersconfig "github.com/lotekrelay/icebath/v2/internal/tokenizers/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	tokenize "github.com/lotekrelay/icebath/v2/pkg/tokenizers"
	"github.com/lotekrelay/icebath/v2/pkg/tokenizers/chat"
	"github.com/lotekrelay/icebath/v2/pkg/tokenizers/tiktoken"
)

// repoName matches a Hugging Face repository ID (owner/name) with an optional @revision suffix.
var repoName = lazyRegexp(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*(@[A-Za-z0-9._/-]+)?$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// sourceOf resolves a tokenizer name into a local path, tiktoken encoding, or hub repository source.
func sourceOf(name string) (Source, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Source{}, errors.New("No tokenizer specified.")
	}
	if _, err := os.Stat(name); err == nil {
		abs, err := filepath.Abs(name)
		if err != nil {
			abs = name
		}
		return Source{Path: abs}, nil
	}
	if s, ok := encodingSource(name); ok {
		return s, nil
	}
	if repo, revision, ok := hubRepo(name); ok {
		return Source{Repo: repo, Revision: revision}, nil
	}
	return Source{}, fmt.Errorf("%s is not a local file, tiktoken encoding, or model hub repository (expected owner/name[@revision]).", name)
}

// Folder returns the shared directory under icebath's config root where downloaded tokenizers are cached.
func (t *Tokenizers) Folder() string {
	return filepath.Join(t.config.Dir(), "cache", "tokenizers")
}

// held returns the loaded Model for source s, or nil if not loaded.
func (t *Tokenizers) held(s Source) *Model {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.loaded[s.key()]
}

// start begins loading s in the background unless it is loaded, already loading, or recently failed.
// It returns true when the tokenizer is loaded or loading so callers wait instead of falling back.
func (t *Tokenizers) start(cfg *config.Config, s Source) bool {
	key := s.key()
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.loaded[key]; ok {
		return true
	}
	if _, ok := t.loading[key]; ok {
		return true
	}
	if f, ok := t.failed[key]; ok && time.Since(f.at) < retryAfter {
		return false
	}
	done := make(chan struct{})
	t.loading[key] = done
	agreed := t.agreed[key]
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		// Only approved sources may download, while others load from local cache as counts are estimated.
		if agreed {
			ctx = agreedTo(ctx)
		}
		// Uncached downloads pause on battery according to the power policy, while cached tokenizers load immediately.
		what := "Tokenizer for " + s.Name()
		held := power.Held(cfg, power.Downloads, what)
		if _, err := t.finish(ctx, key, done, cfg, s, held); !held || !errors.Is(err, errNotKept) {
			power.Release(power.Downloads, what)
		}
	}()
	return true
}

// errNotKept indicates that a tokenizer is not cached locally and downloading was not permitted.
var errNotKept = errors.New("Tokenizer is not cached locally yet.")

// errLoading indicates that another goroutine is currently loading or downloading the tokenizer.
var errLoading = errors.New("Tokenizer is still loading.")

// finish runs the load for s, records the result, and wakes any waiting callers.
// Missing local files without download permission do not record a failure when the context already has approval.
func (t *Tokenizers) finish(ctx context.Context, key string, done chan struct{}, cfg *config.Config, s Source, offline bool) (*Model, error) {
	m, err := t.load(ctx, cfg, s, offline)
	t.mu.Lock()
	switch {
	case err == nil:
		t.loaded[key] = m
		delete(t.failed, key)
	case errors.Is(err, errNotKept) && !agreedIn(ctx):
		// Cache misses without session approval retry after retryAfter, or immediately once approved via Offer.
		t.failed[key] = failure{err: err, at: time.Now()}
	case errors.Is(err, errNotKept), ctx.Err() != nil:
	default:
		t.failed[key] = failure{err: err, at: time.Now()}
		log.Debug().Err(err).Str("tokenizer", s.Name()).Msg("tokenizer did not load")
	}
	delete(t.loading, key)
	t.mu.Unlock()
	close(done)
	return m, err
}

// wait returns the loaded Model for s, loading it or waiting for an in-flight load.
// When offline is true, it skips downloads, avoids blocking on in-flight loads, and respects recent failures.
func (t *Tokenizers) wait(ctx context.Context, cfg *config.Config, s Source, offline bool) (*Model, error) {
	key := s.key()
	for {
		t.mu.Lock()
		if m, ok := t.loaded[key]; ok {
			t.mu.Unlock()
			return m, nil
		}
		if f, ok := t.failed[key]; ok && offline && time.Since(f.at) < retryAfter {
			t.mu.Unlock()
			return nil, f.err
		}
		running, ok := t.loading[key]
		if !ok {
			done := make(chan struct{})
			t.loading[key] = done
			t.mu.Unlock()
			return t.finish(ctx, key, done, cfg, s, offline)
		}
		t.mu.Unlock()
		if offline {
			return nil, errLoading
		}
		select {
		case <-running:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// load loads a Model from a tiktoken encoding, a hub repository (downloading if allowed and not offline), or a local path.
func (t *Tokenizers) load(ctx context.Context, cfg *config.Config, s Source, offline bool) (*Model, error) {
	switch {
	case s.Encoding != "":
		return t.encoding(ctx, cfg, s, offline)
	case s.Repo != "":
		folder, err := t.hub(ctx, cfg, s.Repo, s.Revision, offline)
		if err != nil {
			return nil, err
		}
		snapshot, err := tokenize.Load(tokenize.Dir(folder))
		if err != nil {
			return nil, err
		}
		return modelOf(s.Name(), snapshot, s.Chat), nil
	case s.Path != "":
		return t.path(ctx, cfg, s, offline)
	}
	return nil, errors.New("Tokenizer has no source configured.")
}

// path loads a tokenizer from a local snapshot directory, tokenizer file, or GGUF file.
func (t *Tokenizers) path(ctx context.Context, cfg *config.Config, s Source, offline bool) (*Model, error) {
	info, err := os.Stat(s.Path)
	if err != nil {
		return nil, fmt.Errorf("Cannot read tokenizer at %s: %w", s.Path, err)
	}
	if info.IsDir() {
		snapshot, err := tokenize.Load(tokenize.Dir(s.Path))
		if err != nil {
			return nil, err
		}
		return modelOf(s.Name(), snapshot, s.Chat), nil
	}
	if !strings.EqualFold(filepath.Ext(s.Path), ".gguf") {
		snapshot, err := tokenize.Load(tokenize.Dir(filepath.Dir(s.Path)))
		if err != nil {
			return nil, err
		}
		return modelOf(s.Name(), snapshot, s.Chat), nil
	}
	g, err := tokenize.ReadGGUFFile(s.Path)
	if err != nil {
		return nil, err
	}
	snapshot, err := g.Tokenizer()
	if err == nil {
		return modelOf(s.Name(), snapshot, s.Chat), nil
	}
	// If the GGUF tokenizer relies on an external pre-tokenizer or a format only supported by a GGUF runtime, fetch the tokenizer from
	// its source repository while keeping the GGUF chat template. A byte-level BPE file keeps its own vocabulary, merges, and special
	// tokens and takes only the pre-tokenizer and model settings from the repository's tokenizer.json, which are learned for later files
	// stating the same pre-tokenizer.
	stated := g.StatedPre()
	notKept := false
	for _, repo := range g.Repos() {
		folder, fetchErr := t.hub(ctx, cfg, repo, "", offline)
		if fetchErr != nil {
			notKept = notKept || errors.Is(fetchErr, errNotKept)
			continue
		}
		if exact, ok := t.withPreOf(g, stated, repo, folder); ok {
			return modelOf(repo, exact, s.Chat), nil
		}
		from, loadErr := tokenize.Load(tokenize.Dir(folder))
		if loadErr != nil {
			continue
		}
		if template := g.ChatTemplate(); template != "" {
			from.Templates = map[string]string{"default": template}
		}
		return modelOf(repo, from, s.Chat), nil
	}
	// A pre-tokenizer learned from the repository of another file stating the same one tokenizes this file's vocabulary exactly.
	if stated != "" {
		if pre, ok := t.learned(stated); ok {
			if exact, withErr := g.TokenizerWith(pre); withErr == nil {
				return modelOf(s.Name(), exact, s.Chat), nil
			}
		}
	}
	if notKept {
		return nil, fmt.Errorf("%w %w", err, errNotKept)
	}
	// Fall back to the generic default byte-level BPE split when no repository is reachable and nothing was learned.
	if fallback, fbErr := g.DefaultTokenizer(); fbErr == nil {
		return modelOf(s.Name(), fallback, s.Chat), nil
	}
	return nil, err
}

// withPreOf builds the tokenizer of a byte-level BPE GGUF file stating stated from its own vocabulary and the pre-tokenizer and model
// settings of the tokenizer.json in folder, which holds repo, and learns them for later files stating the same pre-tokenizer. When the
// file has no chat template, the repository's templates apply. It reports false when the file states none or the folder holds no
// byte-level BPE tokenizer.json.
func (t *Tokenizers) withPreOf(g *tokenize.GGUF, stated, repo, folder string) (*tokenize.Snapshot, bool) {
	if stated == "" {
		return nil, false
	}
	data, err := os.ReadFile(filepath.Join(folder, "tokenizer.json"))
	if err != nil {
		return nil, false
	}
	pre, err := tokenize.PreOf(stated, data)
	if err != nil {
		log.Debug().Err(err).Str("tokenizer", repo).Msg("tokenizer.json does not describe the GGUF pre-tokenizer")
		return nil, false
	}
	exact, err := g.TokenizerWith(pre)
	if err != nil {
		log.Debug().Err(err).Str("tokenizer", repo).Msg("GGUF vocabulary does not build with the repository's pre-tokenizer")
		return nil, false
	}
	t.learn(repo, pre)
	if _, ok := exact.Templates["default"]; !ok {
		if from, err := tokenize.Load(tokenize.Dir(folder)); err == nil {
			exact.Templates = from.Templates
		}
	}
	return exact, true
}

// modelOf builds a Model from a loaded snapshot, parsing its Hugging Face chat template and special token map.
func modelOf(name string, snapshot *tokenize.Snapshot, framing Chat) *Model {
	m := &Model{name: name, tok: snapshot.Tokenizer, chat: framing, tokens: map[string]string{}, memo: newMemo()}
	for role, content := range snapshot.Tokenizer.Roles() {
		m.tokens[role+"_token"] = content
	}
	if source, ok := snapshot.Templates["default"]; ok {
		if template, err := chat.Parse(source, chat.HuggingFace); err == nil {
			m.template = template
		} else {
			log.Debug().Err(err).Str("tokenizer", name).Msg("chat template does not parse")
		}
	}
	return m
}

// netEnv returns the HTTP environment for the given profile config.
func netEnv(cfg *config.Config) httpx.Env { return httpx.Env(cfg.Getenv) }

// fetchAllowed reports whether Offer downloads is enabled and the context carries download approval.
func fetchAllowed(ctx context.Context, cfg *config.Config) bool {
	return cfg.GetBool(tokenizersconfig.Fetch) && agreedIn(ctx)
}

// unfetched returns why a missing tokenizer cannot be downloaded: either Offer downloads is disabled or approval is pending.
func unfetched(cfg *config.Config, what string) error {
	if !cfg.GetBool(tokenizersconfig.Fetch) {
		return fmt.Errorf("%s is not cached locally, and Offer downloads is disabled under Tokenizers.", what)
	}
	return errNotKept
}

// encoding loads a tiktoken encoding, downloading and SHA-256 verifying any missing vocabulary files.
func (t *Tokenizers) encoding(ctx context.Context, cfg *config.Config, s Source, offline bool) (*Model, error) {
	spec, ok := tiktoken.Lookup(s.Encoding)
	if !ok {
		return nil, fmt.Errorf("Unknown tiktoken encoding: %s.", s.Encoding)
	}
	folder := filepath.Join(t.Folder(), "encodings", spec.Name)
	contents := make([][]byte, len(spec.Files))
	var missing []packages.Source
	for i, f := range spec.Files {
		path := filepath.Join(folder, f.Name)
		if data, err := os.ReadFile(path); err == nil && digest(data) == f.SHA256 {
			contents[i] = data
			continue
		}
		missing = append(missing, packages.Source{URL: f.URL, Dest: path, SHA256: f.SHA256})
	}
	if len(missing) > 0 {
		if offline {
			return nil, errNotKept
		}
		if !fetchAllowed(ctx, cfg) {
			return nil, unfetched(cfg, spec.Name+" vocabulary")
		}
		if _, err := t.packages.Download(netEnv(cfg), missing).Run(ctx, nil); err != nil {
			return nil, fmt.Errorf("Failed to download %s vocabulary: %w", spec.Name, err)
		}
		files := map[string]keptFile{}
		for i, f := range spec.Files {
			data, err := os.ReadFile(filepath.Join(folder, f.Name))
			if err != nil {
				return nil, err
			}
			contents[i] = data
			files[f.Name] = keptFile{SHA256: digest(data), Size: int64(len(data))}
		}
		if err := writeRecord(folder, record{Name: spec.Name, Kind: kindEncoding, Files: files, Fetched: time.Now()}); err != nil {
			return nil, err
		}
	}
	enc, err := tiktoken.Build(spec, contents)
	if err != nil {
		return nil, err
	}
	// Encodings lack chat templates, so inherit the encoding's default chat framing when Template is requested.
	framing := s.Chat
	if framing == Template {
		own, _ := encodingSource(spec.Name)
		framing = own.Chat
	}
	m := &Model{name: spec.Name, tok: tokenize.FromEncoding(enc), chat: framing, memo: newMemo()}
	if spec.Cookbook != nil {
		m.tools = *spec.Cookbook
	}
	return m, nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// blobID computes the Git blob SHA-1 digest used by the hub for non-LFS files.
func blobID(data []byte) string {
	h := sha1.New()
	h.Write([]byte("blob " + strconv.Itoa(len(data)) + "\x00"))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// revisionInfo stores the hub API response for a repository revision and its sibling file digests.
type revisionInfo struct {
	ID       string `json:"id"`
	SHA      string `json:"sha"`
	Siblings []struct {
		Name   string `json:"rfilename"`
		BlobID string `json:"blobId"`
		Size   int64  `json:"size"`
		LFS    *struct {
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		} `json:"lfs"`
	} `json:"siblings"`
}

// refreshAfter is how long cached branch files are used before rechecking the hub for new commits.
const refreshAfter = 7 * 24 * time.Hour

// commitName matches a 40-character hexadecimal commit hash.
var commitName = lazyRegexp(`^[0-9a-f]{40}$`)

// hub returns the local cache directory for a repository revision, fetching and verifying files if missing or stale.
// Cached branch files remain usable if the hub is unreachable during a refresh.
func (t *Tokenizers) hub(ctx context.Context, cfg *config.Config, repo, revision string, offline bool) (string, error) {
	revision = cmp.Or(revision, "main")
	folder := t.hubFolder(repo, revision)
	kept, err := readRecord(folder)
	whole := err == nil && kept.whole(folder)
	if whole && (offline || commitName().MatchString(revision) || time.Since(kept.Fetched) < refreshAfter || !fetchAllowed(ctx, cfg)) {
		return folder, nil
	}
	if offline {
		return "", errNotKept
	}
	if !fetchAllowed(ctx, cfg) {
		return "", unfetched(cfg, "Tokenizer for "+repo)
	}
	fetched, err := t.fetchHub(ctx, cfg, repo, revision, folder, kept, whole)
	if err != nil && whole {
		log.Debug().Err(err).Str("tokenizer", repo).Msg("failed to refresh cached tokenizer from hub")
		return folder, nil
	}
	return fetched, err
}

// fetchHub downloads and verifies a repository revision's tokenizer files in a staging folder before swapping it into folder,
// skipping download if the commit hash matches.
func (t *Tokenizers) fetchHub(ctx context.Context, cfg *config.Config, repo, revision, folder string, kept record, whole bool) (string, error) {
	ok := false
	defer func() {
		if !ok {
			t.mark(folder, false)
		}
	}()
	base, headers := hubBase(cfg), hubHeaders(cfg)
	answer, err := models.GetJSON(ctx, cfg, base+"/api/models/"+repo+"/revision/"+url.PathEscape(revision)+"?blobs=true", 30*time.Second, headers)
	if err != nil {
		return "", fmt.Errorf("Failed to list files for %s on model hub: %w", repo, err)
	}
	data, _ := json.Marshal(answer)
	var info revisionInfo
	if err := json.Unmarshal(data, &info); err != nil || info.SHA == "" {
		return "", fmt.Errorf("Invalid model hub response for %s.", repo)
	}
	name := cmp.Or(info.ID, repo)
	if whole && info.SHA == kept.Commit {
		kept.Fetched = time.Now()
		if err := writeRecord(folder, kept); err != nil {
			return "", err
		}
		ok = true
		t.mark(folder, true)
		return folder, nil
	}
	var names []string
	for _, f := range info.Siblings {
		if tokenize.Wanted(f.Name) {
			names = append(names, f.Name)
		}
	}
	if !tokenize.Readable(names) {
		return "", fmt.Errorf("%s contains no supported tokenizer files (supported: %s).", name, tokenize.Formats)
	}
	if err := os.MkdirAll(filepath.Dir(folder), 0o755); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(filepath.Dir(folder), filepath.Base(folder)+".fetch-*")
	if err != nil {
		return "", err
	}
	defer func() {
		if staging != "" {
			_ = fsx.RemoveTree(staging)
		}
	}()
	var sources []packages.Source
	blobs := map[string]string{}
	for _, f := range info.Siblings {
		if !tokenize.Wanted(f.Name) {
			continue
		}
		s := packages.Source{URL: base + "/" + name + "/resolve/" + info.SHA + "/" + f.Name, Dest: filepath.Join(staging, filepath.FromSlash(f.Name)),
			Headers: headers}
		if f.LFS != nil {
			s.SHA256 = f.LFS.SHA256
		} else {
			blobs[f.Name] = f.BlobID
		}
		sources = append(sources, s)
	}
	if _, err := t.packages.Download(netEnv(cfg), sources).Run(ctx, nil); err != nil {
		return "", fmt.Errorf("Failed to download tokenizer for %s: %w", name, err)
	}
	files := map[string]keptFile{}
	for _, s := range sources {
		file, _ := filepath.Rel(staging, s.Dest)
		file = filepath.ToSlash(file)
		data, err := os.ReadFile(s.Dest)
		if err != nil {
			return "", err
		}
		if want, ok := blobs[file]; ok && blobID(data) != want {
			return "", fmt.Errorf("File %s from %s failed hub checksum verification and was not saved.", file, name)
		}
		files[file] = keptFile{SHA256: digest(data), Size: int64(len(data))}
	}
	rec := record{Name: name, Kind: kindHub, Repo: name, Revision: revision, Commit: info.SHA, Files: files, Fetched: time.Now()}
	if err := writeRecord(staging, rec); err != nil {
		return "", err
	}
	old := folder + ".old-" + strs.Random(8)
	hadOld := false
	if err := os.Rename(folder, old); err == nil {
		hadOld = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.Rename(staging, folder); err != nil {
		if hadOld {
			_ = os.Rename(old, folder)
		}
		return "", err
	}
	staging = ""
	if hadOld {
		_ = fsx.RemoveTree(old)
	}
	ok = true
	t.mark(folder, true)
	return folder, nil
}

// sanitize converts a revision string into a safe directory name.
func sanitize(revision string) string {
	return strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(revision)
}

// Cached tokenizer source kinds.
const (
	kindEncoding = "encoding"
	kindHub      = "hub"
)

// record stores metadata and SHA-256 digests for a cached tokenizer directory.
type record struct {
	Name     string              `json:"name"`
	Kind     string              `json:"kind"`
	Repo     string              `json:"repo,omitempty"`
	Revision string              `json:"revision,omitempty"`
	Commit   string              `json:"commit,omitempty"`
	Files    map[string]keptFile `json:"files"`
	Fetched  time.Time           `json:"fetched"`
}

type keptFile struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// recordName is the metadata filename stored inside each cached tokenizer directory.
const recordName = ".icebath-tokenizer.json"

func readRecord(folder string) (record, error) {
	var r record
	data, err := os.ReadFile(filepath.Join(folder, recordName))
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(data, &r)
}

func writeRecord(folder string, r record) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(filepath.Join(folder, recordName), data, 0o644)
}

// whole reports whether all files listed in the record exist with their recorded sizes.
func (r record) whole(folder string) bool {
	if len(r.Files) == 0 {
		return false
	}
	for name, f := range r.Files {
		info, err := os.Stat(filepath.Join(folder, filepath.FromSlash(name)))
		if err != nil || info.Size() != f.Size {
			return false
		}
	}
	return true
}

// problems checks each recorded file for presence, expected size, and SHA-256 match.
func (r record) problems(folder string) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(r.Files)) {
		f := r.Files[name]
		data, err := os.ReadFile(filepath.Join(folder, filepath.FromSlash(name)))
		switch {
		case err != nil:
			out = append(out, fmt.Sprintf("%s is missing.", name))
		case int64(len(data)) != f.Size || digest(data) != f.SHA256:
			out = append(out, fmt.Sprintf("%s does not match the downloaded checksum.", name))
		}
	}
	return out
}
