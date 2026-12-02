package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Hugging Face, which serves the models
const hub = "https://huggingface.co"

// Bytes a model's window and the runtime take beside its weights, for a file no catalog prices
const roughExtra = int64(4) << 30

// How long what Hugging Face said of a repository is kept
const hubFresh = 5 * time.Minute

var hubSplit = regexp.MustCompile(`(?i)-([0-9]{5})-of-([0-9]{5})\.gguf$`)

// A repository of Hugging Face that ships models in the GGUF format
type Repo struct {
	ID               string
	Downloads, Likes int64
	Updated          time.Time
	// It asks a person to accept its terms on Hugging Face before a download
	Gated bool
}

// One file of a repository: its path, size and the sha256 Hugging Face keeps of its bytes
type HubFile struct {
	Path   string
	Size   int64
	SHA256 string
}

// One build of a repository: its quantization, its files with the parts of a split together, their size, and whether it fits this computer
type HubBuild struct {
	Quant string
	Paths []string
	Size  int64
	// Fits on the graphics, fits with the computer's memory, or does not fit, in words
	Fit  string
	Fits bool
}

var hubHeld struct {
	mu      sync.Mutex
	trees   map[string]heldTree
	license map[string]heldText
}

type heldTree struct {
	at    time.Time
	files map[string]HubFile
}

type heldText struct {
	at   time.Time
	text string
}

// Headers every request to Hugging Face carries in the environment of the profile: its token where the environment holds one, which a
// gated or private repository asks for of its files as of its listing
func hubHeaders(cfg *config.Config) map[string]string {
	if token := cmp.Or(cfg.Getenv("HF_TOKEN"), cfg.Getenv("HUGGING_FACE_HUB_TOKEN")); token != "" {
		return map[string]string{"Authorization": "Bearer " + token}
	}
	return nil
}

// Body of a request to Hugging Face's API in the environment of the profile, with its token where the environment holds one, as JSON
func hubGet(ctx context.Context, cfg *config.Config, address string, into any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", provider.UserAgent("icebath-local-models"))
	for name, value := range hubHeaders(cfg) {
		request.Header.Set(name, value)
	}
	response, err := httpx.Client(cfg.Getenv, 0).Do(request)
	if err != nil {
		return fmt.Errorf("Hugging Face could not be reached: %w", err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if err != nil {
		return err
	}
	switch response.StatusCode {
	case http.StatusOK:
		return json.Unmarshal(data, into)
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("Hugging Face asks for a sign-in to read this. Put a token of your account in HF_TOKEN in the .env of the profile, " +
			"and accept the model's terms on its page.")
	case http.StatusNotFound:
		return fmt.Errorf("Hugging Face has no repository or file at %s.", strings.TrimPrefix(address, hub))
	}
	return fmt.Errorf("Hugging Face answered with HTTP status %d.", response.StatusCode)
}

// Repositories of GGUF models that match the words, most downloaded first
func (e *Engine) Search(ctx context.Context, cfg *config.Config, words string) ([]Repo, error) {
	var found []struct {
		ID        string `json:"id"`
		Downloads int64  `json:"downloads"`
		Likes     int64  `json:"likes"`
		Modified  string `json:"lastModified"`
		Gated     any    `json:"gated"`
	}
	address := fmt.Sprintf("%s/api/models?search=%s&filter=gguf&sort=downloads&direction=-1&limit=30", hub, url.QueryEscape(strings.TrimSpace(words)))
	if err := hubGet(ctx, cfg, address, &found); err != nil {
		return nil, err
	}
	out := make([]Repo, 0, len(found))
	for _, r := range found {
		updated, _ := time.Parse(time.RFC3339, r.Modified)
		gated := false
		switch t := r.Gated.(type) {
		case bool:
			gated = t
		case string:
			gated = t != "" && t != "false"
		}
		out = append(out, Repo{ID: r.ID, Downloads: r.Downloads, Likes: r.Likes, Updated: updated, Gated: gated})
	}
	return out, nil
}

// Files of a repository at a revision with the sha256 of each, kept a few minutes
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
	var listed []struct {
		Type string `json:"type"`
		Path string `json:"path"`
		Size int64  `json:"size"`
		LFS  struct {
			OID  string `json:"oid"`
			Size int64  `json:"size"`
		} `json:"lfs"`
	}
	address := fmt.Sprintf("%s/api/models/%s/tree/%s?recursive=true", hub, repo, url.PathEscape(revision))
	if err := hubGet(ctx, cfg, address, &listed); err != nil {
		return nil, err
	}
	files := map[string]HubFile{}
	for _, f := range listed {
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

// Builds of a repository's models, largest first: its GGUF files with the parts of each split together, projectors and drafts left out,
// each with how it fits this computer before its header is read
func (e *Engine) Files(ctx context.Context, cfg *config.Config, repo string) ([]HubBuild, error) {
	files, err := e.tree(ctx, cfg, repo, "main")
	if err != nil {
		return nil, err
	}
	b := e.Budget(true)
	splits := map[string]*HubBuild{}
	var out []*HubBuild
	for _, p := range slices.Sorted(func(yield func(string) bool) {
		for p := range files {
			if !yield(p) {
				return
			}
		}
	}) {
		name := strings.ToLower(path.Base(p))
		if !strings.HasSuffix(name, ".gguf") || strings.HasPrefix(name, "mmproj") || strings.HasPrefix(name, "mtp-") ||
			strings.HasPrefix(name, "dspark") || strings.Contains(name, "draft") {
			continue
		}
		f := files[p]
		if m := hubSplit.FindStringSubmatchIndex(p); m != nil {
			stem := p[:m[0]]
			build, ok := splits[stem]
			if !ok {
				build = &HubBuild{Quant: quantOf(stem)}
				splits[stem] = build
				out = append(out, build)
			}
			build.Paths = append(build.Paths, p)
			build.Size += f.Size
			continue
		}
		out = append(out, &HubBuild{Quant: quantOf(p), Paths: []string{p}, Size: f.Size})
	}
	builds := make([]HubBuild, len(out))
	for i, build := range out {
		slices.Sort(build.Paths)
		need := build.Size + roughExtra
		switch {
		case need <= b.Usable:
			build.Fit, build.Fits = "Fits on the graphics", true
		case need <= b.Usable+b.RAM:
			build.Fit, build.Fits = "Fits with the computer's memory, slower", true
		default:
			build.Fit = "Needs more memory than this computer has"
		}
		builds[i] = *build
	}
	slices.SortStableFunc(builds, func(x, y HubBuild) int { return cmp.Compare(y.Size, x.Size) })
	return builds, nil
}

// Projector of images a repository ships, bf16 before the other precisions; empty for one that ships none
func projectorOf(files map[string]HubFile) string {
	var found []string
	for p := range files {
		if name := strings.ToLower(path.Base(p)); strings.HasPrefix(name, "mmproj") && strings.HasSuffix(name, ".gguf") {
			found = append(found, p)
		}
	}
	rank := func(p string) int {
		for i, precision := range []string{"bf16", "f16", "f32", "q8"} {
			if strings.Contains(strings.ToLower(p), precision) {
				return i
			}
		}
		return 9
	}
	slices.SortFunc(found, func(x, y string) int { return cmp.Or(cmp.Compare(rank(x), rank(y)), strings.Compare(x, y)) })
	if len(found) == 0 {
		return ""
	}
	return found[0]
}

var quantWord = regexp.MustCompile(`(?i)(UD-)?(I?Q[0-9]+_[0-9A-Z_]*[0-9A-Z]|Q[0-9]+_[0-9]|BF16|F16|F32|MXFP4(?:_MOE)?|TQ[0-9]_[0-9])`)

// Quantization a file's name gives, the name itself when it gives none
func quantOf(name string) string {
	if m := quantWord.FindString(path.Base(name)); m != "" {
		return strings.ToUpper(m)
	}
	return path.Base(name)
}

// Licence a repository's card gives its models, such as apache-2.0, kept a day; empty when it gives none or Hugging Face does not answer
func (e *Engine) License(ctx context.Context, cfg *config.Config, repo string) string {
	hubHeld.mu.Lock()
	if hubHeld.license == nil {
		hubHeld.license = map[string]heldText{}
	}
	held, ok := hubHeld.license[repo]
	hubHeld.mu.Unlock()
	if ok && time.Since(held.at) < 24*time.Hour {
		return held.text
	}
	var card struct {
		Card struct {
			License     any    `json:"license"`
			LicenseName string `json:"license_name"`
		} `json:"cardData"`
		Tags []string `json:"tags"`
	}
	if err := hubGet(ctx, cfg, fmt.Sprintf("%s/api/models/%s", hub, repo), &card); err != nil {
		return ""
	}
	text := ""
	switch t := card.Card.License.(type) {
	case string:
		text = t
	case []any:
		if len(t) > 0 {
			text, _ = t[0].(string)
		}
	}
	if text == "other" && card.Card.LicenseName != "" {
		text = card.Card.LicenseName
	}
	if text == "" {
		for _, tag := range card.Tags {
			if rest, ok := strings.CutPrefix(tag, "license:"); ok {
				text = rest
				break
			}
		}
	}
	hubHeld.mu.Lock()
	hubHeld.license[repo] = heldText{at: time.Now(), text: text}
	hubHeld.mu.Unlock()
	return text
}

// Address a file of a repository is downloaded from at a revision
func resolve(repo, revision, file string) string {
	parts := strings.Split(file, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return fmt.Sprintf("%s/%s/resolve/%s/%s", hub, repo, url.PathEscape(revision), strings.Join(parts, "/"))
}
