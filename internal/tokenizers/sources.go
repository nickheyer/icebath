package tokenizers

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	tokenizersconfig "github.com/nickheyer/icebath/v2/internal/tokenizers/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	tokenize "github.com/nickheyer/icebath/v2/pkg/tokenizers"
	"github.com/nickheyer/icebath/v2/pkg/tokenizers/tiktoken"
)

// Catalog is what the host reads about a route's model: the facts that the model's sources state, the kind of the route's provider, and
// the tokens one image costs the model as its provider's usage taught. *models.Models is one.
type Catalog interface {
	Facts(ctx context.Context, cfg *config.Config, route provider.Route) provider.Facts
	Spec(route provider.Route) provider.Spec
	ImageCost(cfg *config.Config, route provider.Route) (int, bool)
}

// resolution is a route's candidate tokenizers, before the hub is asked about their repositories, and the time they were found.
type resolution struct {
	sources []Source
	at      time.Time
}

// How long the tokenizers found for a route's model are used before its facts are read again
const resolvedFor = time.Minute

// How many routes the tokenizers found are kept for before the oldest are dropped
const resolvedKept = 512

// hubPart matches a hub repository's owner or name.
var hubPart = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// routeKey identifies a route's model among the resolved routes.
func routeKey(cfg *config.Config, route provider.Route) string {
	return strings.Join([]string{cfg.Profile(), route.Provider, route.Spec, strings.TrimRight(route.BaseURL, "/"), route.Account, route.Model},
		"\x00")
}

// Tokenizers returns the tokenizers the route's model counts with, the most exact first, reading its facts and asking the hub about its
// repositories now where they are not known yet.
func (t *Tokenizers) Tokenizers(ctx context.Context, cfg *config.Config, route provider.Route) []Source {
	return t.sources(ctx, cfg, route, true)
}

// sources returns the route's tokenizers, the most exact first: the repository in the model's facts, then the plugins' sources (a model
// file on this computer, a tokenizer that an extension declares), then the model's owner/name id as a hub repository, then the encoding
// that the route's kind declares for all its models. A repository is used only after it is saved on this computer or the hub answered
// that it has a tokenizer file icebath reads. With wait set, unknown facts and answers are read now. Without it, nothing waits: they are
// read in the background and count after that.
func (t *Tokenizers) sources(ctx context.Context, cfg *config.Config, route provider.Route, wait bool) []Source {
	key := routeKey(cfg, route)
	t.mu.Lock()
	known, ok := t.resolved[key]
	t.mu.Unlock()
	fresh := ok && time.Since(known.at) < resolvedFor
	var candidates []Source
	switch {
	case fresh:
		candidates = known.sources
	case wait:
		candidates = t.candidates(ctx, cfg, route, t.facts(ctx, cfg, route))
		t.remember(key, candidates)
	case ok:
		candidates = known.sources
		t.resolve(cfg, route, key)
	default:
		// Until the model's facts are read, what is known without reading them counts
		candidates = t.candidates(ctx, cfg, route, provider.Facts{})
		t.resolve(cfg, route, key)
	}
	out := make([]Source, 0, len(candidates))
	for _, s := range candidates {
		if s.Repo == "" || t.published(ctx, cfg, s, wait) {
			out = append(out, s)
		}
	}
	return out
}

// facts returns what the sources state about the route's model, nothing when the host has no catalog.
func (t *Tokenizers) facts(ctx context.Context, cfg *config.Config, route provider.Route) provider.Facts {
	if t.catalog == nil {
		return provider.Facts{ID: route.Model}
	}
	return t.catalog.Facts(ctx, cfg, route)
}

// candidates returns the route's candidate tokenizers in the order that sources gives, each once.
func (t *Tokenizers) candidates(ctx context.Context, cfg *config.Config, route provider.Route, facts provider.Facts) []Source {
	var out []Source
	add := func(s Source) {
		for _, have := range out {
			if have.key() == s.key() || s.Repo != "" && strings.EqualFold(have.Repo, s.Repo) && have.Revision == s.Revision {
				return
			}
		}
		out = append(out, s)
	}
	if repo, revision, ok := hubRepo(facts.Repo); ok {
		add(Source{Repo: repo, Revision: revision, Chat: Template})
	}
	for _, s := range t.Registry.Tokenizers(ctx, cfg, route) {
		add(s)
	}
	if repo, ok := listedRepo(route.Model); ok {
		add(Source{Repo: repo, Chat: Template})
	}
	if t.catalog != nil {
		if s, ok := encodingSource(t.catalog.Spec(route).Encoding); ok {
			add(s)
		}
	}
	return out
}

// remember keeps the tokenizers found for a route, the oldest dropped when too many routes are kept.
func (t *Tokenizers) remember(key string, sources []Source) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.resolved) >= resolvedKept {
		for old, r := range t.resolved {
			if time.Since(r.at) >= resolvedFor {
				delete(t.resolved, old)
			}
		}
	}
	t.resolved[key] = resolution{sources: sources, at: time.Now()}
}

// resolve finds the route's tokenizers in the background, unless another resolve for the route is running.
func (t *Tokenizers) resolve(cfg *config.Config, route provider.Route, key string) {
	t.mu.Lock()
	if t.resolving[key] {
		t.mu.Unlock()
		return
	}
	t.resolving[key] = true
	t.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		candidates := t.candidates(ctx, cfg, route, t.facts(ctx, cfg, route))
		t.remember(key, candidates)
		t.mu.Lock()
		delete(t.resolving, key)
		t.mu.Unlock()
	}()
}

// RepoSource returns the source of a hub repository written as owner/name, with an optional revision after an @, framed by its own chat
// template. ok is false for text that is not a repository.
func RepoSource(stated string) (Source, bool) {
	repo, revision, ok := hubRepo(stated)
	return Source{Repo: repo, Revision: revision, Chat: Template}, ok
}

// hubRepo reads a hub repository written as owner/name, with an optional revision after an @.
func hubRepo(stated string) (string, string, bool) {
	stated = strings.TrimSpace(stated)
	if !repoName.MatchString(stated) {
		return "", "", false
	}
	repo, revision, _ := strings.Cut(stated, "@")
	return repo, revision, true
}

// listedRepo returns the model's id as a hub repository when the id is exactly owner/name: a maker and a model.
func listedRepo(id string) (string, bool) {
	owner, name, ok := strings.Cut(strings.TrimSpace(id), "/")
	if !ok || !hubPart.MatchString(owner) || !hubPart.MatchString(name) {
		return "", false
	}
	return owner + "/" + name, true
}

// encodingSource returns the source of a tiktoken encoding by its name, framed as OpenAI's cookbook counts a chat where the cookbook counts
// chats in the encoding, and as the text of each part otherwise.
func encodingSource(name string) (Source, bool) {
	spec, ok := tiktoken.Lookup(strings.TrimSpace(name))
	if !ok {
		return Source{}, false
	}
	if spec.Cookbook == nil {
		return Source{Encoding: spec.Name, Chat: Plain}, true
	}
	return Source{Encoding: spec.Name, Chat: OpenAI}, true
}

// hubCheck is the hub's answer about a repository: whether it has a tokenizer file icebath reads, and when it answered. Unanswered marks
// a check that did not get an answer, which is tried again soon and never saved.
type hubCheck struct {
	Readable   bool      `json:"readable"`
	At         time.Time `json:"at"`
	Unanswered bool      `json:"-"`
}

// How long the hub's answer that a repository has no tokenizer file icebath reads is trusted
const recheckAfter = 24 * time.Hour

// Name of the file in icebath's tokenizer folder that keeps the hub's answers about repositories
const checksName = "hub-checks.json"

// fresh reports whether the answer is recent enough to use without asking the hub again.
func (c hubCheck) fresh() bool {
	switch {
	case c.Unanswered:
		return time.Since(c.At) < retryAfter
	case c.Readable:
		return time.Since(c.At) < refreshAfter
	}
	return time.Since(c.At) < recheckAfter
}

// hubChecks keeps the hub's answers about repositories, loaded from icebath's folder once.
type hubChecks struct {
	mu       sync.Mutex
	loaded   bool
	answers  map[string]hubCheck
	checking map[string]bool
	// looked keeps whether each repository folder had its files saved in full, and when the folder was read
	looked map[string]folderLook
	// saving serializes the answer file writes.
	saving sync.Mutex
}

// folderLook is whether a repository folder had its files saved in full, and when the folder was read.
type folderLook struct {
	whole bool
	at    time.Time
}

// hubBase returns the profile's hub address for tokenizer downloads.
func hubBase(cfg *config.Config) string {
	return strings.TrimRight(cmp.Or(cfg.GetString(tokenizersconfig.Hub), tokenizersconfig.HubURL), "/")
}

// hubHeaders returns a hub request's headers: the profile's hub token, when the profile has a token.
func hubHeaders(cfg *config.Config) map[string]string {
	headers := map[string]string{}
	if token := cmp.Or(cfg.Getenv("HF_TOKEN"), cfg.Getenv("HUGGING_FACE_HUB_TOKEN")); token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	return headers
}

// hubFolder returns the folder that keeps a repository's tokenizer files at a revision.
func (t *Tokenizers) hubFolder(repo, revision string) string {
	// The hub reads the names of repositories in any case, so one repository is kept once however a provider writes it
	return filepath.Join(t.Folder(), "hub", filepath.FromSlash(strings.ToLower(repo)), sanitize(cmp.Or(revision, "main")))
}

// published reports whether a repository source is kept on this computer or the hub answered that it has a tokenizer file icebath reads.
// The hub is asked only while Offer downloads is on, since nothing could be downloaded otherwise. With wait set, it is asked now. Without
// it, it is asked in the background and an older answer is used until then.
func (t *Tokenizers) published(ctx context.Context, cfg *config.Config, s Source, wait bool) bool {
	if t.held(s) != nil || t.saved(s) {
		return true
	}
	if !cfg.GetBool(tokenizersconfig.Fetch) {
		return false
	}
	key := hubBase(cfg) + "|" + strings.ToLower(s.Repo) + "@" + cmp.Or(s.Revision, "main")
	check, known := t.checks.answer(t.Folder(), key)
	switch {
	case known && check.fresh():
		return check.Readable
	case wait:
		return t.ask(ctx, cfg, s, key).Readable
	}
	if t.checks.start(key) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			t.ask(ctx, cfg, s, key)
			t.checks.done(key)
		}()
	}
	return known && check.Readable
}

// How long a look at a repository's saved files is trusted before the folder is read again
const lookedFor = time.Minute

// saved reports whether the source's repository files are saved in full on this computer. The folder is read at most once a minute.
func (t *Tokenizers) saved(s Source) bool {
	folder := t.hubFolder(s.Repo, s.Revision)
	t.checks.mu.Lock()
	look, ok := t.checks.looked[folder]
	t.checks.mu.Unlock()
	if ok && time.Since(look.at) < lookedFor {
		return look.whole
	}
	kept, err := readRecord(folder)
	whole := err == nil && kept.whole(folder)
	t.checks.mu.Lock()
	if t.checks.looked == nil {
		t.checks.looked = map[string]folderLook{}
	}
	t.checks.looked[folder] = folderLook{whole: whole, at: time.Now()}
	t.checks.mu.Unlock()
	return whole
}

// answer returns the hub's last answer under the key, loading the answers kept in the folder the first time.
func (h *hubChecks) answer(folder, key string) (hubCheck, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.loaded {
		h.loaded = true
		if h.answers == nil {
			h.answers = map[string]hubCheck{}
		}
		if data, err := os.ReadFile(filepath.Join(folder, checksName)); err == nil {
			var kept map[string]hubCheck
			if json.Unmarshal(data, &kept) == nil {
				maps.Copy(h.answers, kept)
			}
		}
	}
	check, ok := h.answers[key]
	return check, ok
}

// start marks a check under the key as running, false when one already is.
func (h *hubChecks) start(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.checking == nil {
		h.checking = map[string]bool{}
	}
	if h.checking[key] {
		return false
	}
	h.checking[key] = true
	return true
}

// done marks the check under the key as finished.
func (h *hubChecks) done(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.checking, key)
}

// record keeps an answer and saves every answered one to the folder.
func (h *hubChecks) record(folder, key string, check hubCheck) {
	h.mu.Lock()
	if h.answers == nil {
		h.answers = map[string]hubCheck{}
	}
	h.answers[key] = check
	h.mu.Unlock()
	if check.Unanswered {
		return
	}
	h.saving.Lock()
	defer h.saving.Unlock()
	h.mu.Lock()
	kept := map[string]hubCheck{}
	for key, check := range h.answers {
		if !check.Unanswered {
			kept[key] = check
		}
	}
	h.mu.Unlock()
	data, err := json.MarshalIndent(kept, "", "  ")
	if err == nil {
		err = fsx.Write(filepath.Join(folder, checksName), data, 0o644)
	}
	if err != nil {
		log.Debug().Err(err).Msg("The model hub's answers about tokenizer repositories could not be saved")
	}
}

// ask asks the hub which files a repository has at the source's revision, and records whether one of them is a tokenizer file icebath
// reads.
func (t *Tokenizers) ask(ctx context.Context, cfg *config.Config, s Source, key string) hubCheck {
	target := hubBase(cfg) + "/api/models/" + s.Repo + "/revision/" + url.PathEscape(cmp.Or(s.Revision, "main"))
	answer, err := models.GetJSON(ctx, cfg, target, 15*time.Second, hubHeaders(cfg))
	check := hubCheck{At: time.Now()}
	switch {
	case err != nil && models.Status(err) == 0:
		check.Unanswered = true
	case err == nil:
		data, _ := json.Marshal(answer)
		var info revisionInfo
		if json.Unmarshal(data, &info) == nil {
			names := make([]string, 0, len(info.Siblings))
			for _, f := range info.Siblings {
				names = append(names, f.Name)
			}
			check.Readable = tokenize.Readable(names)
		}
	}
	t.checks.record(t.Folder(), key, check)
	return check
}
