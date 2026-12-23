package export

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// hubToken is the synthetic Hugging Face token used across tests.
const hubToken = "hf-token-0001"

type hubVisit struct {
	method, path, authorization string
}

// hubDesk is a loopback HTTP server emulating Hugging Face LFS upload/verify/commit flows.
type hubDesk struct {
	server *httptest.Server

	mu             sync.Mutex
	upload, verify string
	visits         []hubVisit
}

func (d *hubDesk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	d.mu.Lock()
	d.visits = append(d.visits, hubVisit{method: r.Method, path: r.URL.Path, authorization: r.Header.Get("Authorization")})
	upload, verify := d.upload, d.verify
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/api/whoami-v2":
		io.WriteString(w, `{"name":"user-a"}`)
	case strings.HasSuffix(r.URL.Path, "/preupload/main"):
		io.WriteString(w, `{"files":[{"path":"sessions/s.jsonl","uploadMode":"lfs","oid":""}]}`)
	case strings.HasSuffix(r.URL.Path, "/info/lfs/objects/batch"):
		json.NewEncoder(w).Encode(map[string]any{"objects": []any{map[string]any{"actions": map[string]any{"upload": map[string]any{"href": upload},
			"verify": map[string]any{"href": verify}}}}})
	case strings.HasSuffix(r.URL.Path, "/commit/main"):
		io.WriteString(w, `{"commitUrl":"https://hub.example.test/commit/c","commitOid":"c"}`)
	default:
		io.WriteString(w, `{}`)
	}
}

// aim configures the upload and verify URLs returned by the next LFS batch response.
func (d *hubDesk) aim(upload, verify string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.upload, d.verify = upload, verify
}

// took drains and returns recorded requests since the previous call.
func (d *hubDesk) took() []hubVisit {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.visits
	d.visits = nil
	return out
}

// hubDesks starts a test hub server and registers its cleanup.
func hubDesks(t *testing.T) *hubDesk {
	t.Helper()
	d := &hubDesk{}
	d.server = httptest.NewServer(d)
	t.Cleanup(d.server.Close)
	return d
}

// visited returns the matching request from visits, if present.
func visited(visits []hubVisit, method, path string) (hubVisit, bool) {
	for _, v := range visits {
		if v.method == method && v.path == path {
			return v, true
		}
	}
	return hubVisit{}, false
}

// Verify that LFS verify requests only send the bearer token to the configured endpoint origin
// (or rewritten hub origins) and reject cross-origin, cross-port, cross-scheme, userinfo, or hostless URLs.
func TestVerifyGoesOnlyToTheEndpoint(t *testing.T) {
	home, other := hubDesks(t), hubDesks(t)
	port := home.server.URL[strings.LastIndexByte(home.server.URL, ':')+1:]
	client := httpx.PlainClient(func(string) string { return "" }, time.Minute)
	send := func() (string, error) {
		said, _, err := Upload(context.Background(), Sending{Dataset: TraceDataset, Path: "sessions/s.jsonl", Summary: "add s",
			Data: []byte(`{"type":"user"}` + "\n"), Token: hubToken, Endpoint: home.server.URL + "/", Client: client})
		return said, err
	}
	for _, c := range []struct{ name, upload, verify string }{
		{"the endpoint", home.server.URL + "/lfs/upload", home.server.URL + "/lfs/verify"},
		{"the hub", "https://huggingface.co/lfs/upload", "https://huggingface.co/lfs/verify"},
		{"the staging hub", "https://hub-ci.huggingface.co/lfs/upload", "https://hub-ci.huggingface.co/lfs/verify"},
	} {
		home.aim(c.upload, c.verify)
		if said, err := send(); err != nil || !strings.Contains(said, "Uploaded to "+home.server.URL+"/datasets/user-a/"+TraceDataset) {
			t.Errorf("%s: upload = (%q, %v)", c.name, said, err)
		}
		visits := home.took()
		if put, ok := visited(visits, http.MethodPut, "/lfs/upload"); !ok || put.authorization != "" {
			t.Errorf("%s: upload visits = %+v", c.name, visits)
		}
		if v, ok := visited(visits, http.MethodPost, "/lfs/verify"); !ok || v.authorization != "Bearer "+hubToken {
			t.Errorf("%s: verify visits = %+v", c.name, visits)
		}
		if _, ok := visited(visits, http.MethodPost, "/api/datasets/user-a/"+TraceDataset+"/commit/main"); !ok {
			t.Errorf("%s: commit missing from visits %+v", c.name, visits)
		}
		if got := other.took(); len(got) != 0 {
			t.Errorf("%s: unexpected requests to other host: %+v", c.name, got)
		}
	}
	for _, c := range []struct{ name, verify, shown string }{
		{"another port", other.server.URL + "/lfs/verify", other.server.URL},
		{"another host on the same port", "http://[::ffff:127.0.0.1]:" + port + "/lfs/verify", "http://[::ffff:127.0.0.1]:" + port},
		{"another scheme", "https://127.0.0.1:" + port + "/lfs/verify", "https://127.0.0.1:" + port},
		{"behind a user name", "http://127.0.0.1:" + port + "@" + strings.TrimPrefix(other.server.URL, "http://") + "/lfs/verify?token=" + hubToken,
			other.server.URL},
		{"no host", "/lfs/verify", "an address without a host"},
	} {
		home.aim(home.server.URL+"/lfs/upload", c.verify)
		_, err := send()
		if err == nil || !strings.Contains(err.Error(), "verify URL on "+c.shown+", outside "+home.server.URL+"; refused to send token.") ||
			strings.Contains(err.Error(), hubToken) {
			t.Errorf("%s: err = %v", c.name, err)
		}
		visits := home.took()
		if _, ok := visited(visits, http.MethodPost, "/lfs/verify"); ok {
			t.Errorf("%s: verify request should not have been sent: %+v", c.name, visits)
		}
		if _, ok := visited(visits, http.MethodPost, "/api/datasets/user-a/"+TraceDataset+"/commit/main"); ok {
			t.Errorf("%s: commit request should not have been sent: %+v", c.name, visits)
		}
		if got := other.took(); len(got) != 0 {
			t.Errorf("%s: unexpected requests to other host: %+v", c.name, got)
		}
	}
}

// Verify that onHub rewrites default hub origins only when the client uses a custom endpoint.
func TestOnHub(t *testing.T) {
	proxy := &hfClient{endpoint: "https://hub.example.test"}
	for address, want := range map[string]string{
		"https://huggingface.co/lfs/verify":                      "https://hub.example.test/lfs/verify",
		"https://hub-ci.huggingface.co/lfs/verify":               "https://hub.example.test/lfs/verify",
		"https://huggingface.co/a?next=https://huggingface.co/b": "https://hub.example.test/a?next=https://hub.example.test/b",
		"https://cdn.example.test/lfs/upload":                    "https://cdn.example.test/lfs/upload",
	} {
		if got := proxy.onHub(address); got != want {
			t.Errorf("onHub(%s) = %s, want %s", address, got, want)
		}
	}
	for _, endpoint := range defaultHubs {
		hub := &hfClient{endpoint: endpoint}
		for _, address := range []string{"https://huggingface.co/lfs/verify", "https://hub-ci.huggingface.co/lfs/verify"} {
			if got := hub.onHub(address); got != address {
				t.Errorf("onHub(%s) on %s = %s, want unchanged", address, endpoint, got)
			}
		}
	}
}
