package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/tokenizers"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	trajectoriesaux "github.com/lotekrelay/icebath/v2/internal/trajectories/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	trajectoriesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/trajectories/v1"
)

// longTrajectory is a trajectory whose turns run past a 15 token target, so compressing it asks the helper model for a summary.
const longTrajectory = `{"conversations":[{"from":"system","value":"hello"},{"from":"human","value":"hello"},{"from":"gpt","value":"world"},` +
	`{"from":"human","value":"hello hello hello hello hello hello hello hello hello hello hello hello"},` +
	`{"from":"gpt","value":"world world world world world world world world world world world world"},{"from":"human","value":"hello"},` +
	`{"from":"gpt","value":"world"},{"from":"human","value":"hello"},{"from":"gpt","value":"world"}]}` + "\n"

// specs offers one provider, acme, whose chat completions go through the wire the test registers.
type specs []provider.Spec

func (s specs) Specs() []provider.Spec { return s }

// held is a wire whose model calls wait until the call's context ends or the wire is let go, so a compression job runs until it is
// stopped.
type held struct {
	once    sync.Once
	letting chan struct{}
}

// let ends every model call waiting on the wire and every one after it.
func (h *held) let() { h.once.Do(func() { close(h.letting) }) }

func (h *held) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{
		provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) { return &waiting{wire: h, route: route}, nil },
	}
}

// waiting is a model client of the held wire.
type waiting struct {
	wire  *held
	route provider.Route
}

func (w *waiting) Route() provider.Route { return w.route }

func (w *waiting) Stream(ctx context.Context, _ *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-w.wire.letting:
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "[CONTEXT SUMMARY]: summary"},
			FinishReason: "stop"}, nil
	}
}

// hub is a Hugging Face Hub in this process that takes every upload and counts the commits it makes.
type hub struct {
	mu      sync.Mutex
	commits int
}

// committed returns how many commits the hub made.
func (h *hub) committed() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.commits
}

func (h *hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/api/whoami-v2":
		io.WriteString(w, `{"name":"user-a"}`)
	case strings.HasSuffix(r.URL.Path, "/preupload/main"):
		io.WriteString(w, `{"files":[]}`)
	case strings.HasSuffix(r.URL.Path, "/commit/main"):
		h.mu.Lock()
		h.commits++
		h.mu.Unlock()
		io.WriteString(w, `{"commitUrl":"https://hub.invalid/commit/c","commitOid":"c"}`)
	default:
		io.WriteString(w, `{}`)
	}
}

// waited is TrajectoriesService over a default profile whose helper model never answers, with a trajectory file to compress and a
// word tokenizer, and the profile's settings and trajectories host.
func waited(t *testing.T) (s *service, cfg *config.Config, tj *trajectories.Trajectories, input, tok string) {
	t.Helper()
	root := fsx.Resolved(t.TempDir())
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv(config.ManagedDirEnv, filepath.Join(root, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	settings := config.New(filepath.Join(root, "icebath"))
	providers := provider.New(settings)
	providers.Register(specs{{Name: "acme", BaseURL: "https://acme.invalid/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey}})
	catalog := models.New(settings, &providers.Registry)
	ax := auxiliary.New(settings, &providers.Registry, catalog, nil)
	trajectoriesaux.Register(ax)
	wire := &held{letting: make(chan struct{})}
	wires := transport.New(settings)
	wires.Register(wire)
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme"})
	tk := tokenizers.New(settings, nil, &wires.Registry, nil)
	tj = trajectories.New(settings, ax, &providers.Registry, &wires.Registry, &creds.Registry, tk)
	webconfig.Register(settings, func(*config.Config, string) []config.Option { return nil })
	if err := settings.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { settings.Close() })
	if err := os.MkdirAll(settings.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg = settings.In("default")
	if _, err := providers.Add(cfg, "acme", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := providers.Connect(cfg, "acme", "", "", "", map[string]any{providerconfig.APIKeyField: "key-test"}); err != nil {
		t.Fatal(err)
	}
	if err := settings.Use("default"); err != nil {
		t.Fatal(err)
	}
	tok = filepath.Join(root, "tok")
	if err := os.MkdirAll(tok, 0o755); err != nil {
		t.Fatal(err)
	}
	const words = `{"added_tokens":[{"id":0,"content":"<unk>","special":true}],"pre_tokenizer":{"type":"Whitespace"},"model":{"type":"WordLevel",` +
		`"vocab":{"<unk>":0,"hello":1,"world":2},"unk_token":"<unk>"}}`
	if err := os.WriteFile(filepath.Join(tok, "tokenizer.json"), []byte(words), 0o600); err != nil {
		t.Fatal(err)
	}
	input = filepath.Join(root, "in.jsonl")
	if err := os.WriteFile(input, []byte(longTrajectory), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = tj.Hold(ctx)
	}()
	t.Cleanup(func() {
		wire.let()
		cancel()
		<-done
	})
	if _, err := tj.Begin(t.Context(), settings, trajectories.Options{}); err == trajectories.ErrDown {
		t.Fatalf("trajectories service did not start: %v", err)
	}
	return &service{config: settings, trajectories: tj}, cfg, tj, input, tok
}

// sentOnce verifies that send with the request ID request-a takes effect, that the same request sent again after undo put back what it
// changed gets the first answer and takes no effect, and that send with the request ID request-b and with none takes effect again. took
// reports whether the change is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), took func() bool, undo func()) {
	t.Helper()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if !took() {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if took() {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if !took() {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// TestJobChangesAnswerARepeatOnce verifies, for Compress, Stop, Continue, Remove and Upload, that a request sent again with the same
// request ID gets the first answer and does nothing twice, also after what it changed was put back, and that the same request with
// another request ID, and with none, acts again: a job removed once is then found gone.
func TestJobChangesAnswerARepeatOnce(t *testing.T) {
	far := &hub{}
	served := httptest.NewServer(far)
	t.Cleanup(served.Close)
	t.Setenv("HF_ENDPOINT", served.URL)
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(name, "")
	}
	s, cfg, tj, input, tok := waited(t)
	// The upload goes through the web client, which reaches the hub on this computer only while private addresses are allowed.
	if err := cfg.Set(webconfig.PrivateURLs, true); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	jobs := func() int { return len(tj.Jobs(cfg)) }
	counted := 0
	options := &trajectoriesv1.CompressOptions{Input: input, Tokenizer: tok, Model: "acme:model-a", Target: 15, Summary: 5}
	sentOnce(t, "Compress", func(id string) (*trajectoriesv1.JobResponse, error) {
		return s.Compress(ctx, &trajectoriesv1.CompressRequest{Profile: "default", Options: options, RequestId: id})
	}, func() bool { return jobs() > counted }, func() { counted = jobs() })

	id := tj.Jobs(cfg)[0].ID
	stopped := func() bool {
		record, err := tj.Job(cfg, id)
		return err == nil && !tj.Here(cfg, id) && record.State == trajectories.Stopped
	}
	resume := func() {
		if _, err := tj.Continue(cfg, id); err != nil {
			t.Fatal(err)
		}
	}
	halt := func() {
		if _, err := tj.Stop(cfg, id); err != nil {
			t.Fatal(err)
		}
	}
	sentOnce(t, "Stop", func(key string) (*trajectoriesv1.ChangeResponse, error) {
		return s.Stop(ctx, &trajectoriesv1.StopRequest{Profile: "default", Id: id, RequestId: key})
	}, stopped, resume)

	halt()
	sentOnce(t, "Continue", func(key string) (*trajectoriesv1.JobResponse, error) {
		return s.Continue(ctx, &trajectoriesv1.ContinueRequest{Profile: "default", Id: id, RequestId: key})
	}, func() bool { return tj.Here(cfg, id) }, halt)

	remove := func(key string) (*trajectoriesv1.ChangeResponse, error) {
		return s.Remove(ctx, &trajectoriesv1.RemoveRequest{Profile: "default", Id: id, RequestId: key})
	}
	first, err := remove("request-a")
	if err != nil {
		t.Fatalf("Remove of a stopped job = %v", err)
	}
	if again, err := remove("request-a"); err != nil || !proto.Equal(first, again) {
		t.Errorf("Remove sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	for _, key := range []string{"request-b", ""} {
		if _, err := remove(key); connect.CodeOf(err) != connect.CodeNotFound || tj.Exists(cfg, id) {
			t.Errorf("Remove with request ID %q = %v, want it run again and find the job gone", key, err)
		}
	}

	samples := filepath.Join(trajectories.Folder(cfg), trajectories.Samples)
	if err := os.MkdirAll(filepath.Dir(samples), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(samples, []byte(longTrajectory), 0o600); err != nil {
		t.Fatal(err)
	}
	commits := 0
	sentOnce(t, "Upload", func(key string) (*trajectoriesv1.UploadResponse, error) {
		return s.Upload(ctx, &trajectoriesv1.UploadRequest{Profile: "default", Path: samples, Token: "hf-token", RequestId: key})
	}, func() bool { return far.committed() > commits }, func() { commits = far.committed() })
}
