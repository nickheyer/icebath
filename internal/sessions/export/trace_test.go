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

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// hubToken is the synthetic Hugging Face token in every test
const hubToken = "hf-token-0001"

// hubVisit is one request that a test hub took: its method, its path and its Authorization header
type hubVisit struct {
	method, path, authorization string
}

// hubDesk is a test server on loopback that answers as Hugging Face does for an upload through large file storage. Its batch answer
// names the upload and verify addresses it was given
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

// aim sets the upload and verify addresses that the next batch answer names
func (d *hubDesk) aim(upload, verify string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.upload, d.verify = upload, verify
}

// took returns the requests that the desk took since the last call
func (d *hubDesk) took() []hubVisit {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.visits
	d.visits = nil
	return out
}

// hubDesks starts a desk and closes it when the test ends
func hubDesks(t *testing.T) *hubDesk {
	t.Helper()
	d := &hubDesk{}
	d.server = httptest.NewServer(d)
	t.Cleanup(d.server.Close)
	return d
}

// visited returns the visit to the path, false when the path took none
func visited(visits []hubVisit, method, path string) (hubVisit, bool) {
	for _, v := range visits {
		if v.method == method && v.path == path {
			return v, true
		}
	}
	return hubVisit{}, false
}

// TestVerifyGoesOnlyToTheEndpoint checks the verify address of a large file upload: on the endpoint's origin, or on Hugging Face's own or
// staging hub, which a client of another endpoint reads as that endpoint, it gets the token and the upload commits. On another port,
// another host on the same port, another scheme, behind a user name or without a host, it gets no request, the commit is never sent, and
// the error names the origin and never the token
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
		if said, err := send(); err != nil || !strings.Contains(said, "Uploaded it to "+home.server.URL+"/datasets/user-a/"+TraceDataset) {
			t.Errorf("%s: the upload said %q and %v", c.name, said, err)
		}
		visits := home.took()
		if put, ok := visited(visits, http.MethodPut, "/lfs/upload"); !ok || put.authorization != "" {
			t.Errorf("%s: the upload took %+v", c.name, visits)
		}
		if v, ok := visited(visits, http.MethodPost, "/lfs/verify"); !ok || v.authorization != "Bearer "+hubToken {
			t.Errorf("%s: the verify request took %+v", c.name, visits)
		}
		if _, ok := visited(visits, http.MethodPost, "/api/datasets/user-a/"+TraceDataset+"/commit/main"); !ok {
			t.Errorf("%s: the commit was not sent: %+v", c.name, visits)
		}
		if got := other.took(); len(got) != 0 {
			t.Errorf("%s: another host took %+v", c.name, got)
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
		if err == nil || !strings.Contains(err.Error(), "verify address on "+c.shown+", outside "+home.server.URL+", so icebath did not send the "+
			"token there.") || strings.Contains(err.Error(), hubToken) {
			t.Errorf("%s: the upload ended with %v", c.name, err)
		}
		visits := home.took()
		if _, ok := visited(visits, http.MethodPost, "/lfs/verify"); ok {
			t.Errorf("%s: the verify request reached the endpoint: %+v", c.name, visits)
		}
		if _, ok := visited(visits, http.MethodPost, "/api/datasets/user-a/"+TraceDataset+"/commit/main"); ok {
			t.Errorf("%s: the commit was sent: %+v", c.name, visits)
		}
		if got := other.took(); len(got) != 0 {
			t.Errorf("%s: another host took %+v", c.name, got)
		}
	}
}

// TestOnHub checks that the default hub addresses in an answer become the endpoint only for a client of another endpoint, everywhere
// they stand in the address
func TestOnHub(t *testing.T) {
	proxy := &hfClient{endpoint: "https://hub.example.test"}
	for address, want := range map[string]string{
		"https://huggingface.co/lfs/verify":                      "https://hub.example.test/lfs/verify",
		"https://hub-ci.huggingface.co/lfs/verify":               "https://hub.example.test/lfs/verify",
		"https://huggingface.co/a?next=https://huggingface.co/b": "https://hub.example.test/a?next=https://hub.example.test/b",
		"https://cdn.example.test/lfs/upload":                    "https://cdn.example.test/lfs/upload",
	} {
		if got := proxy.onHub(address); got != want {
			t.Errorf("%s became %s, want %s", address, got, want)
		}
	}
	for _, endpoint := range defaultHubs {
		hub := &hfClient{endpoint: endpoint}
		for _, address := range []string{"https://huggingface.co/lfs/verify", "https://hub-ci.huggingface.co/lfs/verify"} {
			if got := hub.onHub(address); got != address {
				t.Errorf("a client of %s changed %s to %s", endpoint, address, got)
			}
		}
	}
}
