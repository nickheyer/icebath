package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// seen records what the upstream test server received.
type seen struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
}

func (s *seen) keep(request *http.Request) {
	body, _ := io.ReadAll(request.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, request)
	s.bodies = append(s.bodies, string(body))
}

func (s *seen) all() ([]*http.Request, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests, s.bodies
}

// proxied starts a proxy gate in front of upstream that signs requests with route and forwards the given paths.
func proxied(t *testing.T, upstream *httptest.Server, route provider.Route, paths ...string) *httptest.Server {
	t.Helper()
	route.BaseURL = upstream.URL + "/v1"
	served := httptest.NewUnstartedServer(nil)
	served.Config.Handler = &gate{title: "Upstream A", paths: paths, guard: guarding(served.Listener.Addr().String()),
		client: upstream.Client(), route: func(context.Context) (provider.Route, error) { return route, nil }, ready: func() bool { return true }}
	served.Start()
	t.Cleanup(served.Close)
	return served
}

// call sends a request to the proxy and returns the response with its body read.
func call(t *testing.T, method, address string, body string, header map[string]string) (*http.Response, string) {
	t.Helper()
	request, err := http.NewRequest(method, address, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range header {
		if name == "Host" {
			request.Host = value
			continue
		}
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	read, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, string(read)
}

// code returns the error code of an OpenAI-style error body.
func code(t *testing.T, body string) string {
	t.Helper()
	var parsed struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("error body %q is not JSON: %v", body, err)
	}
	return parsed.Error.Code
}

// A forwarded request reaches the upstream path with its query and body, carries the sign-in instead of the app's key, and leaves its
// hop-by-hop headers behind, and the upstream's answer comes back without its own.
func TestAForwardedRequestCarriesTheSignInAndNoHopHeaders(t *testing.T) {
	var heard seen
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		heard.keep(request)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Connection", "X-Hop")
		w.Header().Set("X-Hop", "dropped")
		w.Header().Set("X-Kept", "kept")
		io.WriteString(w, `{"id":"reply-a"}`)
	}))
	defer upstream.Close()
	route := provider.Route{APIKey: "key-a", Auth: provider.AuthOAuth, Headers: map[string]string{"X-Client": "icebath-test"}}
	served := proxied(t, upstream, route, "/chat/completions")
	response, body := call(t, http.MethodPost, served.URL+"/v1/chat/completions?stream=false", `{"model":"model-a"}`, map[string]string{
		"Authorization": "Bearer anything", "X-Api-Key": "client-key-a", "Api-Key": "client-key-b", "X-Goog-Api-Key": "client-key-c",
		"Cookie": "session=client-cookie", "Connection": "X-Private", "X-Private": "secret", "Proxy-Authorization": "Basic x",
		"X-App": "app-a", "Content-Type": "application/json"})
	if response.StatusCode != http.StatusOK || body != `{"id":"reply-a"}` {
		t.Fatalf("response = %d %q", response.StatusCode, body)
	}
	if response.Header.Get("X-Hop") != "" || response.Header.Get("X-Kept") != "kept" {
		t.Fatalf("response headers = %v", response.Header)
	}
	requests, bodies := heard.all()
	if len(requests) != 1 {
		t.Fatalf("upstream heard %d requests, want 1", len(requests))
	}
	got := requests[0]
	if got.URL.Path != "/v1/chat/completions" || got.URL.RawQuery != "stream=false" || bodies[0] != `{"model":"model-a"}` {
		t.Fatalf("upstream heard %s?%s with %q", got.URL.Path, got.URL.RawQuery, bodies[0])
	}
	for name, want := range map[string]string{"Authorization": "Bearer key-a", "X-Api-Key": "", "Api-Key": "", "X-Goog-Api-Key": "",
		"Cookie": "", "X-Private": "", "Proxy-Authorization": "", "X-App": "app-a", "X-Client": "icebath-test",
		"Content-Type": "application/json"} {
		if value := got.Header.Get(name); value != want {
			t.Fatalf("upstream header %s = %q, want %q", name, value, want)
		}
	}
}

// A path outside the forwarded list never goes upstream, and the health check answers without going upstream.
func TestOnlyListedPathsGoUpstream(t *testing.T) {
	var heard seen
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) { heard.keep(request) }))
	defer upstream.Close()
	served := proxied(t, upstream, provider.Route{APIKey: "key-a"}, "/chat/completions", "/models")
	for _, path := range []string{"/v1/files", "/v1", "/other", "/v1/models/extra"} {
		response, body := call(t, http.MethodGet, served.URL+path, "", nil)
		if response.StatusCode != http.StatusNotFound || code(t, body) != "path_not_allowed" {
			t.Fatalf("%s answered %d %q", path, response.StatusCode, body)
		}
	}
	response, body := call(t, http.MethodGet, served.URL+"/health", "", nil)
	var health map[string]any
	if err := json.Unmarshal([]byte(body), &health); err != nil || response.StatusCode != http.StatusOK || health["status"] != "ok" ||
		health["upstream"] != "Upstream A" || health["authenticated"] != true {
		t.Fatalf("health answered %d %q", response.StatusCode, body)
	}
	if requests, _ := heard.all(); len(requests) != 0 {
		t.Fatalf("upstream heard %d requests, want none", len(requests))
	}
}

// A request with a foreign host name, a foreign origin or a cross-site fetch is refused before it goes upstream.
func TestABrowserOrForeignRequestNeverGoesUpstream(t *testing.T) {
	var heard seen
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) { heard.keep(request) }))
	defer upstream.Close()
	served := proxied(t, upstream, provider.Route{APIKey: "key-a"}, "/models")
	for want, header := range map[string]map[string]string{
		hostRefused:   {"Host": "rebound.example"},
		originRefused: {"Origin": "http://page.example"},
		"":            {"Sec-Fetch-Site": "none"},
	} {
		response, body := call(t, http.MethodGet, served.URL+"/v1/models", "", header)
		if want == "" {
			if response.StatusCode != http.StatusOK {
				t.Fatalf("a typed address answered %d %q", response.StatusCode, body)
			}
			continue
		}
		if response.StatusCode != http.StatusForbidden || code(t, body) != want {
			t.Fatalf("%v answered %d %q, want %s", header, response.StatusCode, body, want)
		}
	}
	response, body := call(t, http.MethodGet, served.URL+"/v1/models", "", map[string]string{"Sec-Fetch-Site": "cross-site"})
	if response.StatusCode != http.StatusForbidden || code(t, body) != originRefused {
		t.Fatalf("a cross-site fetch answered %d %q", response.StatusCode, body)
	}
	if requests, _ := heard.all(); len(requests) != 1 {
		t.Fatalf("upstream heard %d requests, want only the typed address", len(requests))
	}
}

// A request body over the bound is refused without going upstream.
func TestAnOversizedBodyIsRefused(t *testing.T) {
	var heard seen
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) { heard.keep(request) }))
	defer upstream.Close()
	served := proxied(t, upstream, provider.Route{APIKey: "key-a"}, "/embeddings")
	response, body := call(t, http.MethodPost, served.URL+"/v1/embeddings", strings.Repeat("a", maxRequest+1), nil)
	if response.StatusCode != http.StatusRequestEntityTooLarge || code(t, body) != "request_too_large" {
		t.Fatalf("an oversized body answered %d %q", response.StatusCode, body)
	}
	if requests, _ := heard.all(); len(requests) != 0 {
		t.Fatalf("upstream heard %d requests, want none", len(requests))
	}
}

// An event stream that finished without [DONE] gets one, and one that sent its own gets no second.
func TestAFinishedStreamGetsOneDone(t *testing.T) {
	for name, c := range map[string]struct {
		stream string
		want   string
	}{
		"missing": {stream: `data: {"choices":[{"finish_reason":"stop"}]}` + "\n\n",
			want: `data: {"choices":[{"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n"},
		"present": {stream: `data: {"choices":[{"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n",
			want: `data: {"choices":[{"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"},
		"unfinished": {stream: `data: {"choices":[{"finish_reason":null}]}` + "\n\n",
			want: `data: {"choices":[{"finish_reason":null}]}` + "\n\n"},
	} {
		t.Run(name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, c.stream)
			}))
			defer upstream.Close()
			served := proxied(t, upstream, provider.Route{APIKey: "key-a"}, "/chat/completions")
			response, body := call(t, http.MethodPost, served.URL+"/v1/chat/completions", `{"stream":true}`, nil)
			if response.StatusCode != http.StatusOK || body != c.want {
				t.Fatalf("stream answered %d %q, want %q", response.StatusCode, body, c.want)
			}
		})
	}
}

// A refused sign-in is retried once with the renewed sign-in the keeper hands back, and a rate limit asks the keeper to move to another
// account rather than renew.
func TestARefusedSignInIsRetriedOnceWithTheKeepersNext(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests} {
		var heard seen
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			heard.keep(request)
			if request.Header.Get("Authorization") != "Bearer key-b" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				io.WriteString(w, `{"error":{"message":"refused"}}`)
				return
			}
			io.WriteString(w, `{"id":"reply-b"}`)
		}))
		var mu sync.Mutex
		var asked []*provider.APIError
		route := provider.Route{APIKey: "key-a", Auth: provider.AuthOAuth}
		route.Keeper = &provider.Keeper{Recover: func(_ context.Context, failure *provider.APIError) (provider.Route, bool) {
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, failure)
			return provider.Route{BaseURL: upstream.URL + "/v1", APIKey: "key-b", Auth: provider.AuthOAuth}, true
		}}
		served := proxied(t, upstream, route, "/chat/completions")
		response, body := call(t, http.MethodPost, served.URL+"/v1/chat/completions", `{"model":"model-a"}`, nil)
		upstream.Close()
		if response.StatusCode != http.StatusOK || body != `{"id":"reply-b"}` {
			t.Fatalf("status %d: retry answered %d %q", status, response.StatusCode, body)
		}
		requests, bodies := heard.all()
		if len(requests) != 2 || bodies[1] != `{"model":"model-a"}` {
			t.Fatalf("status %d: upstream heard %d requests %q", status, len(requests), bodies)
		}
		mu.Lock()
		got := asked
		mu.Unlock()
		if len(got) != 1 || got[0].StatusCode != status {
			t.Fatalf("status %d: keeper was asked %d times", status, len(got))
		}
		rotates := got[0].Rotate != nil && *got[0].Rotate
		if rotates != (status == http.StatusTooManyRequests) {
			t.Fatalf("status %d: rotate = %v", status, rotates)
		}
	}
}

// When the keeper has nothing else, or hands back the key that was refused, the refusal reaches the app whole.
func TestARefusalWithNoOtherSignInReachesTheApp(t *testing.T) {
	for name, next := range map[string]func(base string) (provider.Route, bool){
		"none": func(string) (provider.Route, bool) { return provider.Route{}, false },
		"same": func(base string) (provider.Route, bool) { return provider.Route{BaseURL: base, APIKey: "key-a"}, true },
	} {
		t.Run(name, func(t *testing.T) {
			var heard seen
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				heard.keep(request)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, `{"error":{"message":"refused"}}`)
			}))
			defer upstream.Close()
			route := provider.Route{APIKey: "key-a", Auth: provider.AuthOAuth}
			route.Keeper = &provider.Keeper{Recover: func(context.Context, *provider.APIError) (provider.Route, bool) {
				return next(upstream.URL + "/v1")
			}}
			served := proxied(t, upstream, route, "/models")
			response, body := call(t, http.MethodGet, served.URL+"/v1/models", "", nil)
			if response.StatusCode != http.StatusUnauthorized || body != `{"error":{"message":"refused"}}` {
				t.Fatalf("refusal answered %d %q", response.StatusCode, body)
			}
			if requests, _ := heard.all(); len(requests) != 1 {
				t.Fatalf("upstream heard %d requests, want 1", len(requests))
			}
		})
	}
}

// An upstream that cannot be reached answers 502 with an OpenAI-style error.
func TestAnUnreachableUpstreamAnswersBadGateway(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	served := proxied(t, upstream, provider.Route{APIKey: "key-a"}, "/models")
	upstream.Close()
	response, body := call(t, http.MethodGet, served.URL+"/v1/models", "", nil)
	if response.StatusCode != http.StatusBadGateway || code(t, body) != "upstream_unreachable" {
		t.Fatalf("unreachable upstream answered %d %q", response.StatusCode, body)
	}
}

// A non-loopback gate refuses keyless or wrong-key requests with 401 proxy_key_required and accepts requests carrying the access key
// via Authorization: Bearer or X-Api-Key, stripping the client key before forwarding.
func TestNonLoopbackGateRequiresAccessKey(t *testing.T) {
	var heard seen
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		heard.keep(request)
		io.WriteString(w, `{"id":"reply-k"}`)
	}))
	defer upstream.Close()
	const accessKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	route := provider.Route{BaseURL: upstream.URL + "/v1", APIKey: "upstream-key", Auth: provider.AuthOAuth}
	served := httptest.NewUnstartedServer(nil)
	served.Config.Handler = &gate{
		title:     "Upstream A",
		paths:     []string{"/models"},
		guard:     guarding("0.0.0.0:8653"),
		accessKey: accessKey,
		client:    upstream.Client(),
		route:     func(context.Context) (provider.Route, error) { return route, nil },
		ready:     func() bool { return true },
	}
	served.Start()
	t.Cleanup(served.Close)

	for name, header := range map[string]map[string]string{
		"keyless":    nil,
		"wrong_key":  {"Authorization": "Bearer wrong-key"},
		"wrong_xapi": {"X-Api-Key": "wrong-key"},
	} {
		response, body := call(t, http.MethodGet, served.URL+"/v1/models", "", header)
		if response.StatusCode != http.StatusUnauthorized || code(t, body) != keyRequired {
			t.Fatalf("%s answered %d %q, want 401 %s", name, response.StatusCode, body, keyRequired)
		}
	}
	if requests, _ := heard.all(); len(requests) != 0 {
		t.Fatalf("upstream heard %d unauthorized requests, want 0", len(requests))
	}

	for name, header := range map[string]map[string]string{
		"bearer":   {"Authorization": "Bearer " + accessKey},
		"x_apikey": {"X-Api-Key": accessKey},
	} {
		response, body := call(t, http.MethodGet, served.URL+"/v1/models", "", header)
		if response.StatusCode != http.StatusOK || body != `{"id":"reply-k"}` {
			t.Fatalf("%s answered %d %q, want 200", name, response.StatusCode, body)
		}
	}
	requests, _ := heard.all()
	if len(requests) != 2 {
		t.Fatalf("upstream heard %d authorized requests, want 2", len(requests))
	}
	for i, req := range requests {
		if req.Header.Get("Authorization") != "Bearer upstream-key" || req.Header.Get("X-Api-Key") != "" {
			t.Fatalf("forwarded request %d leaked client key: Authorization=%q X-Api-Key=%q", i, req.Header.Get("Authorization"), req.Header.Get("X-Api-Key"))
		}
	}
}
