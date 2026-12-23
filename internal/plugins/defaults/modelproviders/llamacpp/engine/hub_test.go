package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

func TestNextPageReadsTheLinkHeader(t *testing.T) {
	link := `<https://hub.example/api/models?cursor=abc>; rel="next", <https://hub.example/api/models?cursor=zzz>; rel="last"`
	if got := nextPage(link); got != "https://hub.example/api/models?cursor=abc" {
		t.Fatalf("nextPage() = %q, want %q", got, "https://hub.example/api/models?cursor=abc")
	}
	if got := nextPage(""); got != "" {
		t.Fatalf("nextPage(\"\") = %q, want empty", got)
	}
}

// hubToken is the synthetic Hugging Face token used in tests.
const hubToken = "hf-token-0001"

// hubProfile creates a temporary profile config with HF_TOKEN set.
func hubProfile(t *testing.T) *config.Config {
	t.Helper()
	t.Setenv("HF_TOKEN", hubToken)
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

// linkDesk is an httptest server returning an empty JSON list, an optional Link header, and recording request headers.
type linkDesk struct {
	server *httptest.Server

	mu    sync.Mutex
	link  string
	heard []http.Header
}

func (d *linkDesk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	d.heard = append(d.heard, r.Header.Clone())
	link := d.link
	d.mu.Unlock()
	if link != "" {
		w.Header().Set("Link", link)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte("[]"))
}

// linkDesks starts a linkDesk test server and registers cleanup.
func linkDesks(t *testing.T) *linkDesk {
	t.Helper()
	d := &linkDesk{}
	d.server = httptest.NewServer(d)
	t.Cleanup(d.server.Close)
	return d
}

// TestHubRequestKeepsTheTokenOnTheHub verifies that HF_TOKEN is not sent to non-Hugging Face origins.
func TestHubRequestKeepsTheTokenOnTheHub(t *testing.T) {
	cfg := hubProfile(t)
	if hubHeaders(cfg)["Authorization"] != "Bearer "+hubToken {
		t.Fatalf("hubHeaders() = %v, want Bearer %s", hubHeaders(cfg), hubToken)
	}
	elsewhere := linkDesks(t)
	response, err := hubRequest(context.Background(), cfg, elsewhere.server.URL+"/vendor-a/model-a/resolve/main/model-a.gguf",
		map[string]string{"Range": "bytes=0-9"})
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	elsewhere.mu.Lock()
	defer elsewhere.mu.Unlock()
	if len(elsewhere.heard) != 1 || elsewhere.heard[0].Get("Authorization") != "" || elsewhere.heard[0].Get("Range") != "bytes=0-9" ||
		elsewhere.heard[0].Get("User-Agent") == "" {
		t.Errorf("off-hub request headers = %v", elsewhere.heard)
	}
}

// TestHubGetKeepsPagesOnTheOrigin verifies that hubGet follows only same-origin Link rel="next" URLs.
func TestHubGetKeepsPagesOnTheOrigin(t *testing.T) {
	cfg := hubProfile(t)
	home, other := linkDesks(t), linkDesks(t)
	port := home.server.URL[strings.LastIndexByte(home.server.URL, ':')+1:]
	address := home.server.URL + "/api/models?library=gguf"
	for _, c := range []struct{ link, want string }{
		{"<" + home.server.URL + `/api/models?cursor=b>; rel="next"`, home.server.URL + "/api/models?cursor=b"},
		{`</api/models?cursor=c>; rel="next", </api/models?cursor=z>; rel="last"`, home.server.URL + "/api/models?cursor=c"},
		{`<?cursor=d>; rel="next"`, home.server.URL + "/api/models?cursor=d"},
		{"<" + other.server.URL + `/api/models?cursor=e>; rel="next"`, ""},
		{"<http://[::ffff:127.0.0.1]:" + port + `/api/models?cursor=f>; rel="next"`, ""},
		{"<https://127.0.0.1:" + port + `/api/models?cursor=g>; rel="next"`, ""},
		{"<//" + strings.TrimPrefix(other.server.URL, "http://") + `/api/models?cursor=h>; rel="next"`, ""},
		{"<" + hub + `/api/models?cursor=i>; rel="next"`, ""},
		{"<" + home.server.URL + `/api/models?cursor=j>; rel="last"`, ""},
		{"", ""},
	} {
		home.mu.Lock()
		home.link = c.link
		home.mu.Unlock()
		var found []hubRepo
		next, err := hubGet(context.Background(), cfg, address, &found)
		if err != nil || next != c.want {
			t.Errorf("hubGet(%q) next = %q, err = %v; want %q", c.link, next, err, c.want)
		}
	}
	home.mu.Lock()
	defer home.mu.Unlock()
	for _, header := range home.heard {
		if header.Get("Authorization") != "" {
			t.Errorf("off-hub listing received Authorization header: %v", header)
		}
	}
	other.mu.Lock()
	defer other.mu.Unlock()
	if len(other.heard) != 0 {
		t.Errorf("other origin received %d requests, want 0", len(other.heard))
	}
}

func TestChatTask(t *testing.T) {
	for task, chat := range map[string]bool{"": true, "text-generation": true, "image-text-to-text": true, "feature-extraction": false,
		"text-to-speech": false} {
		if chatTask(task) != chat {
			t.Errorf("chatTask(%q) = %v, want %v", task, !chat, chat)
		}
	}
}

func TestStudyProjectorPrefersSixteenBits(t *testing.T) {
	s := &Study{Projectors: []remoteFile{
		{Paths: []string{"proj-a.gguf"}, Size: 900, Head: Head{FileType: "F32", Projector: true}},
		{Paths: []string{"proj-b.gguf"}, Size: 400, Head: Head{FileType: "F16", Projector: true}},
		{Paths: []string{"proj-c.gguf"}, Size: 200, Head: Head{FileType: "Q8_0", Projector: true}},
	}}
	if got := s.Projector(); got == nil || got.Paths[0] != "proj-b.gguf" {
		t.Fatalf("Projector() = %+v, want proj-b.gguf", got)
	}
	if (&Study{}).Projector() != nil {
		t.Fatal("Projector() != nil for empty Study")
	}
}

func TestRecommendTakesTheHubOrder(t *testing.T) {
	fits := []Fit{
		{Offer: Offer{Repo: Repo{ID: "vendor/model-a"}}, Fits: true, Spilled: true, Speed: 50},
		{Offer: Offer{Repo: Repo{ID: "vendor/model-b"}}, Fits: true, Speed: 5},
		{Offer: Offer{Repo: Repo{ID: "vendor/model-c"}}, Fits: true, Speed: 40, Needs: "b2"},
		{Offer: Offer{Repo: Repo{ID: "vendor/model-d"}}, Fits: true, Speed: 30},
		{Offer: Offer{Repo: Repo{ID: "vendor/model-e"}}, Fits: true, Speed: 90},
	}
	recommend(fits)
	for i, f := range fits {
		if f.Recommended != (i == 3) {
			t.Fatalf("%s Recommended = %v, want %v", f.Offer.Repo.ID, f.Recommended, i == 3)
		}
	}
	if fits[3].Reason == "" {
		t.Fatal("recommended Fit missing Reason")
	}
}

func TestDraftBuildFitsAnEighthOfTheModel(t *testing.T) {
	builds := []remoteFile{{Paths: []string{"draft-a-f16.gguf"}, Size: 300}, {Paths: []string{"draft-a-q8.gguf"}, Size: 120},
		{Paths: []string{"draft-a-q4.gguf"}, Size: 70}}
	if got := draftBuild(builds, 1000); got.Size != 120 {
		t.Fatalf("draftBuild(1000) = %+v, want Size 120", got)
	}
	if got := draftBuild(builds, 400); got.Size != 70 {
		t.Fatalf("draftBuild(400) = %+v, want Size 70", got)
	}
}
