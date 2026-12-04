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
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/power"
	tokenizersconfig "github.com/nickheyer/icebath/v2/internal/tokenizers/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	tokenize "github.com/nickheyer/icebath/v2/pkg/tokenizers"
	"github.com/nickheyer/icebath/v2/pkg/tokenizers/chat"
	"github.com/nickheyer/icebath/v2/pkg/tokenizers/tiktoken"
)

// A repository of the hub as org/name, a revision after an @
var repoName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*(@[A-Za-z0-9._/-]+)?$`)

// The source a name stands for: a file or folder of this computer, a tiktoken encoding, or a repository of the hub
func sourceOf(name string) (Source, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Source{}, errors.New("No tokenizer was named.")
	}
	if _, err := os.Stat(name); err == nil {
		abs, err := filepath.Abs(name)
		if err != nil {
			abs = name
		}
		return Source{Path: abs}, nil
	}
	if _, ok := tiktoken.Lookup(name); ok {
		return Source{Encoding: name, Chat: OpenAI}, nil
	}
	if repoName.MatchString(name) {
		repo, revision, _ := strings.Cut(name, "@")
		return Source{Repo: repo, Revision: revision}, nil
	}
	return Source{}, fmt.Errorf("%s is not a local file, a tiktoken encoding or a model hub repository. A repository is written "+
		"as its owner and name, such as Qwen/Qwen3-8B.", name)
}

// The folder in icebath's folder the tokenizers it fetched are kept in, shared by every profile
func (t *Tokenizers) Folder() string {
	return filepath.Join(t.config.Dir(), "cache", "tokenizers")
}

// The tokenizer of the source if it is loaded
func (t *Tokenizers) held(s Source) *Model {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.loaded[s.key()]
}

// Starts loading the source in the background unless it is loaded, loading, or failed a short while ago. Whether a load is under way,
// so a count waits for the next time rather than trying a later source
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
		// Only a source a session agreed to downloads. The rest load from this computer alone, counts estimating meanwhile
		if agreed {
			ctx = agreedTo(ctx)
		}
		// Files not on this computer wait for the wall as On battery says of downloads, counts estimating meanwhile. Those kept load at
		// once
		what := "The tokenizer of " + s.Name()
		held := power.Held(cfg, power.Downloads, what)
		if _, err := t.finish(ctx, key, done, cfg, s, held); !held || !errors.Is(err, errNotKept) {
			power.Release(power.Downloads, what)
		}
	}()
	return true
}

// The source's files are not on this computer, and the load was not to download them
var errNotKept = errors.New("The tokenizer is not on this computer yet.")

// The source is being loaded by another count, which may be downloading it
var errLoading = errors.New("The tokenizer is still being loaded.")

// Loads the source, records what came of it, and lets whoever waits on it go. A load that found the files missing and was not to
// download them leaves no failure behind, so a load that may download tries at once
func (t *Tokenizers) finish(ctx context.Context, key string, done chan struct{}, cfg *config.Config, s Source, offline bool) (*Model, error) {
	m, err := t.load(ctx, cfg, s, offline)
	t.mu.Lock()
	switch {
	case err == nil:
		t.loaded[key] = m
		delete(t.failed, key)
	case errors.Is(err, errNotKept) && !agreedIn(ctx):
		// Files missing whose download no session agreed to are looked for again after a while, or at once after a yes (Offer)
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

// The tokenizer of the source, loading it now or waiting for the load under way; offline, nothing is downloaded, a load under way is
// not waited for, and a source that failed a short while ago is not tried again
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

// Loads a source: an encoding or a hub repository from icebath's folder, fetched first when it is not there and the settings allow
// unless the load is offline. A snapshot folder or a GGUF file from where it is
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
	return nil, errors.New("The tokenizer has no source to load.")
}

// A snapshot folder, a GGUF file, or a tokenizer file whose folder is the snapshot
func (t *Tokenizers) path(ctx context.Context, cfg *config.Config, s Source, offline bool) (*Model, error) {
	info, err := os.Stat(s.Path)
	if err != nil {
		return nil, fmt.Errorf("The tokenizer at %s can't be read: %w", s.Path, err)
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
	// A tokenizer the file carries in a form only llama.cpp reads is taken from the repository the model was made from, the file's own
	// chat template kept
	notKept := false
	for _, repo := range g.Repos() {
		folder, fetchErr := t.hub(ctx, cfg, repo, "", offline)
		if fetchErr != nil {
			notKept = notKept || errors.Is(fetchErr, errNotKept)
			continue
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
	if notKept {
		return nil, fmt.Errorf("%w %w", err, errNotKept)
	}
	return nil, err
}

// A model of a loaded snapshot: its chat template parsed as transformers renders it, its special tokens by the names templates read
func modelOf(name string, snapshot *tokenize.Snapshot, framing Chat) *Model {
	m := &Model{name: name, tok: snapshot.Tokenizer, chat: framing, tokens: map[string]string{}, tools: toolConstants(name), memo: newMemo()}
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

// The cookbook's constants for tool definitions by encoding: those of gpt-4o and newer for o200k, of gpt-4 and gpt-3.5 otherwise
func toolConstants(encoding string) [6]int {
	if strings.HasPrefix(encoding, "o200k") {
		return [6]int{7, 3, 3, -3, 3, 12}
	}
	return [6]int{10, 3, 3, -3, 3, 12}
}

// The environment of downloads for the profile of the settings
func netEnv(cfg *config.Config) httpx.Env { return httpx.Env(cfg.Getenv) }

// Whether the load may download: Offer downloads is on, and a session agreed or a user named the tokenizer
func fetchAllowed(ctx context.Context, cfg *config.Config) bool {
	return cfg.GetBool(tokenizersconfig.Fetch) && agreedIn(ctx)
}

// Why a tokenizer not on this computer is not downloaded: the switch is off, otherwise its download is not agreed yet, which leaves no
// failure behind so a load after a yes tries at once
func unfetched(cfg *config.Config, what string) error {
	if !cfg.GetBool(tokenizersconfig.Fetch) {
		return fmt.Errorf("%s is not on this computer, and Offer downloads is off under Tokenizers.", what)
	}
	return errNotKept
}

// An encoding of OpenAI's, its files fetched from OpenAI's address once, checked against their published sha256, kept in icebath's folder
func (t *Tokenizers) encoding(ctx context.Context, cfg *config.Config, s Source, offline bool) (*Model, error) {
	spec, ok := tiktoken.Lookup(s.Encoding)
	if !ok {
		return nil, fmt.Errorf("There is no tiktoken encoding called %s.", s.Encoding)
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
			return nil, unfetched(cfg, "The vocabulary of "+spec.Name)
		}
		if _, err := t.packages.Download(netEnv(cfg), missing).Run(ctx, nil); err != nil {
			return nil, fmt.Errorf("The vocabulary of %s could not be downloaded: %w", spec.Name, err)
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
	return &Model{name: spec.Name, tok: tokenize.FromEncoding(enc), chat: cmp.Or(s.Chat, OpenAI), tools: toolConstants(spec.Name), memo: newMemo()}, nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// The git blob id of a file's bytes, which the hub publishes for a file kept outside large file storage
func blobID(data []byte) string {
	h := sha1.New()
	h.Write([]byte("blob " + strconv.Itoa(len(data)) + "\x00"))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// The hub's answer about a revision of a repository: its name as the hub writes it, its commit, and each file with its git blob id and,
// for large files, its sha256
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

// How long the files of a branch, such as main, are used before the hub is asked whether the branch moved
const refreshAfter = 7 * 24 * time.Hour

// A revision that names one commit, which never moves
var commitName = regexp.MustCompile(`^[0-9a-f]{40}$`)

// The folder of a repository's tokenizer files at a revision, fetched from the hub once when it is not kept: each file checked against
// the digest the hub publishes for it, its sha256 recorded for the doctor to check again. The files of a branch are checked against
// the branch's newest commit once they are a week old, and kept as they are when the hub can't be reached
func (t *Tokenizers) hub(ctx context.Context, cfg *config.Config, repo, revision string, offline bool) (string, error) {
	revision = cmp.Or(revision, "main")
	// The hub reads the names of repositories in any case, so one repository is kept once however a provider writes it
	folder := filepath.Join(t.Folder(), "hub", filepath.FromSlash(strings.ToLower(repo)), sanitize(revision))
	kept, err := readRecord(folder)
	whole := err == nil && kept.whole(folder)
	if whole && (offline || commitName.MatchString(revision) || time.Since(kept.Fetched) < refreshAfter || !fetchAllowed(ctx, cfg)) {
		return folder, nil
	}
	if offline {
		return "", errNotKept
	}
	if !fetchAllowed(ctx, cfg) {
		return "", unfetched(cfg, "The tokenizer of "+repo)
	}
	fetched, err := t.fetchHub(ctx, cfg, repo, revision, folder, kept, whole)
	if err != nil && whole {
		log.Debug().Err(err).Str("tokenizer", repo).Msg("kept tokenizer files were not checked against the hub")
		return folder, nil
	}
	return fetched, err
}

// Fetches a repository's tokenizer files at a revision into the folder, those of a commit already kept left as they are
func (t *Tokenizers) fetchHub(ctx context.Context, cfg *config.Config, repo, revision, folder string, kept record, whole bool) (string, error) {
	base := strings.TrimRight(cmp.Or(cfg.GetString(tokenizersconfig.Hub), tokenizersconfig.HubURL), "/")
	headers := map[string]string{}
	if token := cmp.Or(cfg.Getenv("HF_TOKEN"), cfg.Getenv("HUGGING_FACE_HUB_TOKEN")); token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	answer, err := models.GetJSON(ctx, cfg, base+"/api/models/"+repo+"/revision/"+url.PathEscape(revision)+"?blobs=true", 30*time.Second, headers)
	if err != nil {
		return "", fmt.Errorf("The model hub did not list the files in %s: %w", repo, err)
	}
	data, _ := json.Marshal(answer)
	var info revisionInfo
	if err := json.Unmarshal(data, &info); err != nil || info.SHA == "" {
		return "", fmt.Errorf("The model hub's response for %s is invalid.", repo)
	}
	name := cmp.Or(info.ID, repo)
	if whole && info.SHA == kept.Commit {
		kept.Fetched = time.Now()
		return folder, writeRecord(folder, kept)
	}
	wanted := map[string]bool{}
	for _, file := range tokenize.Files {
		wanted[file] = true
	}
	var sources []packages.Source
	blobs := map[string]string{}
	present := map[string]bool{}
	for _, f := range info.Siblings {
		if !wanted[f.Name] {
			continue
		}
		present[f.Name] = true
		s := packages.Source{URL: base + "/" + name + "/resolve/" + info.SHA + "/" + f.Name, Dest: filepath.Join(folder, filepath.FromSlash(f.Name)),
			Headers: headers}
		if f.LFS != nil {
			s.SHA256 = f.LFS.SHA256
		} else {
			blobs[f.Name] = f.BlobID
		}
		sources = append(sources, s)
	}
	if len(sources) == 0 {
		return "", fmt.Errorf("%s has no supported tokenizer file. Supported files are %s.", name, tokenize.Formats)
	}
	if _, err := t.packages.Download(netEnv(cfg), sources).Run(ctx, nil); err != nil {
		return "", fmt.Errorf("The tokenizer of %s could not be downloaded: %w", name, err)
	}
	// Files an older commit had and this one has not would be read with the new ones
	for _, file := range tokenize.Files {
		if !present[file] {
			_ = os.Remove(filepath.Join(folder, filepath.FromSlash(file)))
		}
	}
	files := map[string]keptFile{}
	for _, s := range sources {
		file, _ := filepath.Rel(folder, s.Dest)
		file = filepath.ToSlash(file)
		data, err := os.ReadFile(s.Dest)
		if err != nil {
			return "", err
		}
		if want, ok := blobs[file]; ok && blobID(data) != want {
			_ = os.Remove(s.Dest)
			return "", fmt.Errorf("The file %s from %s does not match the model hub's published file, so it was not saved.", file, name)
		}
		files[file] = keptFile{SHA256: digest(data), Size: int64(len(data))}
	}
	rec := record{Name: name, Kind: kindHub, Repo: name, Revision: revision, Commit: info.SHA, Files: files, Fetched: time.Now()}
	if err := writeRecord(folder, rec); err != nil {
		return "", err
	}
	return folder, nil
}

// A revision as a folder name
func sanitize(revision string) string {
	return strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(revision)
}

// Kinds of what is kept
const (
	kindEncoding = "encoding"
	kindHub      = "hub"
)

// The record kept beside the files of a tokenizer: what it is, each file's sha256 and size, when it was fetched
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

// Name of the record file in a tokenizer's folder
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

// Whether every file the record names is there at its size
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

// Problems of the files a record names: missing, of another size, or not the bytes recorded, each a sentence
func (r record) problems(folder string) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(r.Files)) {
		f := r.Files[name]
		data, err := os.ReadFile(filepath.Join(folder, filepath.FromSlash(name)))
		switch {
		case err != nil:
			out = append(out, fmt.Sprintf("%s is missing.", name))
		case int64(len(data)) != f.Size || digest(data) != f.SHA256:
			out = append(out, fmt.Sprintf("%s is not the file that was downloaded.", name))
		}
	}
	return out
}
