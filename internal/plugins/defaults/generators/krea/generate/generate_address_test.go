package generate

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	kreaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/krea/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/generate/shape"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// kreaToken is the synthetic Krea key in every test
const kreaToken = "krea-token-0001"

// visit is one request that a test server took: the method, the path, the raw query, the Authorization header and the prompt in the body
type visit struct {
	method, path, query, authorization, prompt string
}

// desk is a test server on loopback. It keeps every request it takes and answers each with a Krea job reply
type desk struct {
	url string

	mu    sync.Mutex
	taken []visit
}

func (d *desk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	prompt, _ := body["prompt"].(string)
	d.mu.Lock()
	d.taken = append(d.taken, visit{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, authorization: r.Header.Get("Authorization"),
		prompt: prompt})
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"job_id": "job-a"})
}

// took returns the requests that the server took since the last call, and forgets them
func (d *desk) took() []visit {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.taken
	d.taken = nil
	return out
}

// opened starts a desk and closes it when the test ends
func opened(t *testing.T) *desk {
	t.Helper()
	d := &desk{}
	server := httptest.NewServer(d)
	t.Cleanup(server.Close)
	d.url = server.URL
	return d
}

// settings returns the settings of a profile in a temporary folder
func settings(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.New(t.TempDir())
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// hostile returns model ids that try to move a request off the base: user info, an address with or without a scheme, backslashes,
// another port, steps up the path, a query, a fragment, escapes, control characters, white space, letters outside ASCII, empty segments
// and the key itself. other is the host and port that stand in for the hostile host.
func hostile(other string) []string {
	_, port, _ := net.SplitHostPort(other)
	return []string{
		"@" + other + "/generate/image",
		"/@" + other + "/generate/image",
		"user:" + kreaToken + "@" + other + "/generate/image",
		"//" + other + "/generate/image",
		"///" + other + "/generate/image",
		`\\` + other + `\generate\image`,
		`/\` + other + "/generate/image",
		"/generate\\image",
		"http://" + other + "/generate/image",
		"HTTP://" + other + "/generate/image",
		"http:" + other + "/generate/image",
		"https:/generate/image",
		":" + port + "/generate/image",
		"/generate/../../jobs/job-a",
		"/generate/./image",
		"..",
		"/..",
		"./generate/image",
		"/generate/image/..",
		"/generate/image?next=http://" + other,
		"/generate/image?",
		"/generate/image#" + other,
		"/generate/image\r\nHost: " + other,
		"/generate/image\n",
		"/generate/\timage",
		"/generate/image\x00",
		"/generate/image\x7f",
		"/generate/%2e%2e/jobs",
		"/generate/image%2F..",
		"/generate//image",
		"/generate/image//",
		"/generate/image name",
		" /generate/image",
		"/generate/іmage",
		"/generate/image∕" + other,
		"/generate/image／" + other,
		"",
		"/",
		"//",
		"/" + kreaToken + "?",
	}
}

// TestSubmitRefusesIdsOffThePath checks that every hostile model id is refused before any request: the base and the hostile host take
// nothing, and the refusal quotes the id and never the key
func TestSubmitRefusesIdsOffThePath(t *testing.T) {
	home, elsewhere := opened(t), opened(t)
	cfg := settings(t)
	for _, kind := range []generation.Kind{generation.Image, generation.Video} {
		for _, id := range hostile(strings.TrimPrefix(elsewhere.url, "http://")) {
			m := generation.Model{ID: id, Kind: kind}
			reply, body, failure := submit(context.Background(), cfg, home.url, kreaToken, m, shape.Ask{Prompt: "a lake"})
			if failure == nil {
				t.Errorf("the id %q was sent and answered %v", id, reply)
				continue
			}
			if reply != nil || body != nil || failure.Kind != "request" || failure.Type != "model_unavailable" {
				t.Errorf("the id %q gave the reply %v, the body %v and the failure %+v", id, reply, body, failure)
			}
			if !strings.Contains(failure.Error, strconv.Quote(redact.Known(id, kreaToken))) || strings.Contains(failure.Error, kreaToken) {
				t.Errorf("the refusal for the id %q reads %q", id, failure.Error)
			}
			page := "/images."
			if kind == generation.Video {
				page = "/videos."
			}
			if !strings.HasSuffix(failure.Error, page) || !strings.Contains(failure.Error, " on "+home.url+",") {
				t.Errorf("the refusal for the id %q reads %q", id, failure.Error)
			}
			if got := home.took(); len(got) != 0 {
				t.Errorf("the id %q reached the base with %v", id, got)
			}
			if got := elsewhere.took(); len(got) != 0 {
				t.Errorf("the id %q reached the hostile host with %v", id, got)
			}
		}
	}
}

// TestSubmitSendsThePlainIdToTheBase checks that a plain model id is posted to its path on the base with the key and the body, and that
// no other host takes a request
func TestSubmitSendsThePlainIdToTheBase(t *testing.T) {
	home, elsewhere := opened(t), opened(t)
	cfg := settings(t)
	for _, id := range []string{"/generate/image/vendor-a/model-a", "generate/video/vendor-b/model-b.1", "/generate/image/vendor-a/model_c~2/",
		"/Generate/Image/Vendor-A/Model-A", ".evil.test/generate/image"} {
		m := generation.Model{ID: id, Kind: generation.Image}
		reply, body, failure := submit(context.Background(), cfg, home.url, kreaToken, m, shape.Ask{Prompt: "a lake"})
		if failure != nil {
			t.Errorf("the id %q failed: %s", id, failure.Error)
			continue
		}
		if generation.Text(reply, "job_id") != "job-a" || body["prompt"] != "a lake" {
			t.Errorf("the id %q gave the reply %v and the body %v", id, reply, body)
		}
		want := visit{method: http.MethodPost, path: "/" + strings.TrimPrefix(id, "/"), authorization: "Bearer " + kreaToken, prompt: "a lake"}
		if got := home.took(); len(got) != 1 || got[0] != want {
			t.Errorf("the id %q reached the base with %v, want %v", id, got, want)
		}
		if got := elsewhere.took(); len(got) != 0 {
			t.Errorf("the id %q reached another host with %v", id, got)
		}
	}
}

// TestWatchRefusesJobIdsOffThePath checks that a job id from a reply that is not one plain path segment ends the watch before any
// request, for a call and for the enhance pass, and that the refusal quotes the id and never the key
func TestWatchRefusesJobIdsOffThePath(t *testing.T) {
	home, elsewhere := opened(t), opened(t)
	other := strings.TrimPrefix(elsewhere.url, "http://")
	env := httpx.Env(func(string) string { return "" })
	ids := []string{"", ".", "..", "../generate/image", "job-a/../../generate/image", "job-a/job-b", "job-a/", "/job-a",
		"job-a?next=http://" + other, "job-a#" + other, "@" + other, "//" + other, `\\` + other, "http://" + other, "job-a\r\n",
		"job a", "job-%2e%2e", "job-а", kreaToken + "?"}
	for _, id := range ids {
		var said, kind string
		fail := func(text, k string) generation.Result {
			said, kind = text, k
			return generation.Result{}
		}
		job, result := watch(context.Background(), env, home.url, kreaToken, id, time.Minute, fail)
		if job != nil || result == nil || kind != "invalid_response" {
			t.Errorf("the job id %q gave the job %v, the result %v and the kind %q", id, job, result, kind)
		}
		if !strings.Contains(said, strconv.Quote(redact.Known(id, kreaToken))) || strings.Contains(said, kreaToken) {
			t.Errorf("the refusal for the job id %q reads %q", id, said)
		}
		job, result = watch(context.Background(), env, home.url, kreaToken, id, time.Minute, nil)
		if job != nil || result != nil {
			t.Errorf("the enhance pass for the job id %q gave the job %v and the result %v", id, job, result)
		}
	}
	if got := home.took(); len(got) != 0 {
		t.Errorf("the job ids reached the base with %v", got)
	}
	if got := elsewhere.took(); len(got) != 0 {
		t.Errorf("the job ids reached the hostile host with %v", got)
	}
}

// TestEndpoint checks the addresses that endpoint builds: a plain id is a path on the base origin, a hostile id or a base without an
// origin gives no address
func TestEndpoint(t *testing.T) {
	for _, c := range []struct{ base, id, want string }{
		{kreaconfig.BaseURL, "/generate/image/vendor-a/model-a", "https://api.krea.ai/generate/image/vendor-a/model-a"},
		{kreaconfig.BaseURL, "generate/image/vendor-a/model-a", "https://api.krea.ai/generate/image/vendor-a/model-a"},
		{kreaconfig.BaseURL, "/generate/image/vendor-a/model-a/", "https://api.krea.ai/generate/image/vendor-a/model-a/"},
		{kreaconfig.BaseURL, ".evil.test/generate/image", "https://api.krea.ai/.evil.test/generate/image"},
		{kreaconfig.BaseURL, "/jobs/job-a", "https://api.krea.ai/jobs/job-a"},
		{"https://api.krea.example/v1/", "/generate/image", "https://api.krea.example/v1/generate/image"},
		{"http://127.0.0.1:8080", "generate/image", "http://127.0.0.1:8080/generate/image"},
	} {
		got, ok := endpoint(c.base, c.id)
		if !ok || got != c.want || !httpx.SameBaseOrigin(c.base, got) {
			t.Errorf("the id %q on %s gave %q and %v, want %q", c.id, c.base, got, ok, c.want)
		}
	}
	for _, id := range hostile("evil.test:8443") {
		if got, ok := endpoint(kreaconfig.BaseURL, id); ok || got != "" {
			t.Errorf("the id %q on %s gave %q", id, kreaconfig.BaseURL, got)
		}
	}
	for _, base := range []string{"", "api.krea.ai", "//api.krea.ai", "https://", "/generate", "https://api.krea.ai:99999", "http://[::1"} {
		if got, ok := endpoint(base, "/generate/image"); ok || got != "" {
			t.Errorf("the base %q gave %q", base, got)
		}
	}
}

// TestModelsListOnlyPathsOnTheBase checks that Krea's document, read from a loopback server, lists as models only the paths that endpoint
// takes, in the document's order, so a hostile path written first never reaches a picker or becomes the model a setting falls back to
func TestModelsListOnlyPathsOnTheBase(t *testing.T) {
	plain := []string{"/generate/image/vendor-a/model-a", "generate/image/vendor-b/model-b", "/generate/image/vendor-a/model_c~2/"}
	var raw strings.Builder
	raw.WriteString(`{"openapi":"3.1.0","paths":{`)
	for i, path := range append(hostile("evil.test:8443"), plain...) {
		key, err := json.Marshal(path)
		if err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			raw.WriteByte(',')
		}
		raw.Write(key)
		raw.WriteString(`:{"post":{"tags":["Image"],"summary":"model"}}`)
	}
	raw.WriteString(`}}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(raw.String()))
	}))
	t.Cleanup(server.Close)
	doc, err := fetchDocument(context.Background(), httpx.Env(func(string) string { return "" }), server.URL+kreaconfig.Document)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.order) != len(hostile("evil.test:8443"))+len(plain) {
		t.Fatalf("the document read %d paths", len(doc.order))
	}
	var listed []string
	for _, m := range doc.models(generation.Image, imageTags) {
		listed = append(listed, m.ID)
	}
	if strings.Join(listed, "\n") != strings.Join(plain, "\n") {
		t.Errorf("the document listed %q, want %q", listed, plain)
	}
}
