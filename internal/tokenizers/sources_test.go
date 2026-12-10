package tokenizers

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	tokenizersconfig "github.com/nickheyer/icebath/v2/internal/tokenizers/config"
)

// catalogA states a repository for one model and an encoding for its kind.
type catalogA struct {
	facts    provider.Facts
	encoding string
}

func (c catalogA) Facts(context.Context, *config.Config, provider.Route) provider.Facts {
	return c.facts
}

func (c catalogA) Spec(provider.Route) provider.Spec {
	return provider.Spec{Name: "kind-a", Encoding: c.encoding}
}

func (c catalogA) ImageCost(*config.Config, provider.Route) (int, bool) {
	return 0, false
}

// fileA states a model file for the routes of kind-a.
type fileA struct{ path string }

func (f fileA) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []Source {
	if route.Spec != "kind-a" {
		return nil
	}
	return []Source{{Path: f.path, Chat: Template}}
}

// A host on a profile of a fresh icebath folder, with Offer downloads set as given
func hostA(t *testing.T, fetch bool, catalog Catalog) (*Tokenizers, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := New(cfg, nil, nil, catalog)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(tokenizersconfig.Fetch, fetch); err != nil {
		t.Fatal(err)
	}
	return host, cfg
}

// Saves a repository's tokenizer files in the host's folder, as a finished download leaves them
func saveRepo(t *testing.T, host *Tokenizers, repo string) {
	t.Helper()
	folder := host.hubFolder(repo, "")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"model":{"type":"WordLevel","vocab":{"a":0},"unk_token":"a"}}`)
	if err := os.WriteFile(filepath.Join(folder, "tokenizer.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	rec := record{Name: repo, Kind: kindHub, Repo: repo, Revision: "main", Files: map[string]keptFile{"tokenizer.json": {SHA256: digest(data),
		Size: int64(len(data))}}, Fetched: time.Now()}
	if err := writeRecord(folder, rec); err != nil {
		t.Fatal(err)
	}
}

// A model's tokenizers come in order: the repository its facts state, the sources a plugin states, its owner/name id as a repository,
// the encoding its kind declares. A repository that is not saved and can't be asked about is left out
func TestSourcesComeInTheOrderOfTheModelsFacts(t *testing.T) {
	host, cfg := hostA(t, false, catalogA{facts: provider.Facts{ID: "vendor-b/model-b", Repo: "vendor-a/repo-a"}, encoding: "o200k_base"})
	host.Register(fileA{path: "/models/model-b.gguf"})
	saveRepo(t, host, "vendor-a/repo-a")
	route := provider.Route{Provider: "provider-a", Spec: "kind-a", Model: "vendor-b/model-b"}
	want := []Source{{Repo: "vendor-a/repo-a", Chat: Template}, {Path: "/models/model-b.gguf", Chat: Template},
		{Encoding: "o200k_base", Chat: OpenAI}}
	if got := host.Tokenizers(context.Background(), cfg, route); !reflect.DeepEqual(got, want) {
		t.Errorf("sources %+v, want %+v", got, want)
	}
	saveRepo(t, host, "vendor-b/model-b")
	host.checks.mu.Lock()
	clear(host.checks.looked)
	host.checks.mu.Unlock()
	want = []Source{want[0], want[1], {Repo: "vendor-b/model-b", Chat: Template}, want[2]}
	if got := host.Tokenizers(context.Background(), cfg, route); !reflect.DeepEqual(got, want) {
		t.Errorf("with the id's repository saved, sources %+v, want %+v", got, want)
	}
}

// A kind's encoding the cookbook counts no chats in is framed as plain text, an unknown encoding name is ignored, and an id that is not
// owner/name is never taken as a repository
func TestEncodingsAndIdsThatAreNotRepositories(t *testing.T) {
	route := provider.Route{Provider: "provider-a", Spec: "kind-b", Model: "model-c"}
	plain, cfg := hostA(t, false, catalogA{encoding: "o200k_harmony"})
	if got, want := plain.Tokenizers(context.Background(), cfg, route), []Source{{Encoding: "o200k_harmony", Chat: Plain}}; !reflect.DeepEqual(got, want) {
		t.Errorf("sources %+v, want %+v", got, want)
	}
	unknown, cfg := hostA(t, false, catalogA{encoding: "encoding-a"})
	if got := unknown.Tokenizers(context.Background(), cfg, route); len(got) != 0 {
		t.Errorf("an unknown encoding gave %+v", got)
	}
	for id, want := range map[string]bool{"vendor-b/model-b": true, "model-c": false, "a/b/c": false, "vendor-b/model-b:tag": false,
		"/model-b": false, "vendor-b/": false} {
		if _, ok := listedRepo(id); ok != want {
			t.Errorf("listedRepo(%q) is %t", id, ok)
		}
	}
}
