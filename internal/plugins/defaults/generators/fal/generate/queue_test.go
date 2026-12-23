package generate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
	falconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/fal/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// falKey is the synthetic FAL key used in tests (key ID and secret joined by a colon).
const falKey = "fal-id-0001:fal-secret-0001"

// jobPath is the queue path for the synthetic test request.
const jobPath = "/fal-ai/model-a/requests/req-a"

// took records a single HTTP request received by the test server.
type took struct {
	method, host, path string
	query              url.Values
	header             http.Header
}

// detour configures a synthetic redirect response for a given request path.
type detour struct {
	path, to string
	status   int
}

// stall is a test FAL queue server with loopback, IPv4-mapped IPv6, and secondary port listeners.
type stall struct {
	home, mapped, other string

	mu     sync.Mutex
	reply  map[string]string
	detour detour
	took   []took
}

// stalled starts the primary and secondary test queue servers.
func stalled(t *testing.T) *stall {
	t.Helper()
	s := &stall{}
	home := httptest.NewServer(s)
	t.Cleanup(home.Close)
	other := httptest.NewServer(s)
	t.Cleanup(other.Close)
	_, port, err := net.SplitHostPort(home.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s.home, s.other = home.URL, other.URL
	s.mapped = "http://" + net.JoinHostPort("::ffff:127.0.0.1", port)
	return s
}

// set configures the submit response and optional redirect, and clears recorded requests.
func (s *stall) set(reply map[string]string, d detour) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reply, s.detour, s.took = reply, d, nil
}

// taken returns a copy of requests received since the last set call.
func (s *stall) taken() []took {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.took)
}

func (s *stall) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	s.mu.Lock()
	s.took = append(s.took, took{method: r.Method, host: r.Host, path: r.URL.Path, query: r.URL.Query(), header: r.Header.Clone()})
	reply, d := s.reply, s.detour
	s.mu.Unlock()
	if d.status != 0 && r.URL.Path == d.path {
		if d.to != "" {
			w.Header().Set("Location", d.to)
		}
		w.WriteHeader(d.status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost:
		json.NewEncoder(w).Encode(reply)
	case r.Method == http.MethodPut:
		io.WriteString(w, "{}")
	case strings.HasSuffix(r.URL.Path, "/status"):
		io.WriteString(w, `{"status":"COMPLETED"}`)
	default:
		io.WriteString(w, `{"images":[{"url":"https://media.example.test/a.png"}]}`)
	}
}

// replied returns a queue response with result, status, and cancel URLs under queue.
func replied(queue string) map[string]string {
	return map[string]string{"request_id": "req-a", "response_url": queue + jobPath, "status_url": queue + jobPath + "/status",
		"cancel_url": queue + jobPath + "/cancel"}
}

// keyed reports whether the request included the test Authorization header.
func keyed(hop took) bool {
	return hop.header.Get("Authorization") == "Key "+falKey
}

// none is an empty environment function with no proxy or extra CA configuration.
var none = httpx.Env(func(string) string { return "" })

// TestQueueSendsTheKeyToItsOrigin verifies that submit, status, result, and cancel requests include the key when URLs match the queue origin.
func TestQueueSendsTheKeyToItsOrigin(t *testing.T) {
	s := stalled(t)
	s.set(replied(s.home), detour{})
	h, err := enqueue(context.Background(), none, falKey, s.home+"/", "fal-ai/model-a", map[string]any{"prompt": "a lake"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := h.wait(context.Background())
	if err != nil || result["images"] == nil {
		t.Fatalf("wait returned %v: %v", result, err)
	}
	stopped, stop := context.WithCancel(context.Background())
	stop()
	if err := h.stopped(stopped, stopped.Err()); !errors.Is(err, errInterrupted) {
		t.Fatalf("stopped returned %v", err)
	}
	hops := s.taken()
	want := []struct{ method, path string }{{http.MethodPost, "/fal-ai/model-a"}, {http.MethodGet, jobPath + "/status"},
		{http.MethodGet, jobPath}, {http.MethodPut, jobPath + "/cancel"}}
	if len(hops) != len(want) {
		t.Fatalf("recorded requests = %+v, want %d hops", hops, len(want))
	}
	home := strings.TrimPrefix(s.home, "http://")
	for i, hop := range hops {
		if hop.method != want[i].method || hop.path != want[i].path || hop.host != home || !keyed(hop) {
			t.Errorf("request %d = %+v", i, hop)
		}
	}
	if hops[0].header.Get("X-Idempotency-Key") == "" || hops[1].query.Get("logs") != "0" {
		t.Errorf("submit/status headers/query = %+v and %+v", hops[0], hops[1])
	}
}

// TestQueueRefusesAddressesOffItsOrigin verifies that URLs on another host, port, or scheme, or without a host, fail immediately and redact the key.
func TestQueueRefusesAddressesOffItsOrigin(t *testing.T) {
	s := stalled(t)
	home := strings.TrimPrefix(s.home, "http://")
	for _, field := range []struct{ name, label string }{{"response_url", "result"}, {"status_url", "status"}, {"cancel_url", "cancel"}} {
		for _, c := range []struct{ name, to, said string }{
			{"port", s.other + jobPath, "is on " + origin(s.other) + "."},
			{"host", s.mapped + jobPath, "is on " + origin(s.mapped) + "."},
			{"scheme", "https://" + home + jobPath, "is on https://" + home + "."},
			{"no host", jobPath, "has no host."},
			{"key in the host", "https://fal-secret-0001.example.test" + jobPath, "is on https://"},
		} {
			reply := replied(s.home)
			reply[field.name] = c.to
			s.set(reply, detour{})
			h, err := enqueue(context.Background(), none, falKey, s.home+"/", "fal-ai/model-a", map[string]any{"prompt": "a lake"})
			hops := s.taken()
			said := "fal.ai queue returned a " + field.label + " URL outside queue origin " + origin(s.home) +
				", so the job was refused without sending the FAL key there. " + field.label + " URL " + c.said
			if h != nil || err == nil || !strings.HasPrefix(err.Error(), said) || strings.Contains(err.Error(), "fal-secret-0001") ||
				strings.Contains(err.Error(), "fal-id-0001") {
				t.Errorf("%s %s: submit returned %v", field.name, c.name, err)
			}
			if len(hops) != 1 || hops[0].method != http.MethodPost || hops[0].host != home || !keyed(hops[0]) {
				t.Errorf("%s %s: recorded requests = %+v", field.name, c.name, hops)
			}
		}
	}
}

// TestQueueNeverFollowsARedirect verifies that redirect responses on submit or status calls fail immediately without following Location.
func TestQueueNeverFollowsARedirect(t *testing.T) {
	s := stalled(t)
	home := strings.TrimPrefix(s.home, "http://")
	for _, to := range []string{s.home, s.mapped, s.other} {
		said := "FAL queue redirected request to " + origin(to) + ", and redirects are not followed so the FAL key was not forwarded."
		for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
			http.StatusPermanentRedirect} {
			s.set(replied(s.home), detour{path: "/fal-ai/model-a", to: to + "/fal-ai/model-a", status: status})
			h, err := enqueue(context.Background(), none, falKey, s.home+"/", "fal-ai/model-a", map[string]any{"prompt": "a lake"})
			refused, ok := errors.AsType[*statusError](err)
			if h != nil || !ok || refused.Status != status || !strings.HasPrefix(refused.Message, said) {
				t.Errorf("%s %d: submit returned %v", to, status, err)
			}
			if hops := s.taken(); len(hops) != 1 || hops[0].host != home || !keyed(hops[0]) {
				t.Errorf("%s %d: submit requests = %+v", to, status, hops)
			}

			s.set(replied(s.home), detour{path: jobPath + "/status", to: to + jobPath + "/status", status: status})
			h, err = enqueue(context.Background(), none, falKey, s.home+"/", "fal-ai/model-a", map[string]any{"prompt": "a lake"})
			if err != nil {
				t.Fatalf("%s %d: submit returned %v", to, status, err)
			}
			_, err = h.wait(context.Background())
			refused, ok = errors.AsType[*statusError](err)
			if !ok || refused.Status != status || !strings.HasPrefix(refused.Message, said) {
				t.Errorf("%s %d: status returned %v", to, status, err)
			}
			hops := s.taken()
			if len(hops) != 2 || hops[1].method != http.MethodGet || hops[1].path != jobPath+"/status" {
				t.Fatalf("%s %d: status requests = %+v", to, status, hops)
			}
			for _, hop := range hops {
				if hop.host != home || !keyed(hop) {
					t.Errorf("%s %d: request = %+v", to, status, hop)
				}
			}
		}
	}
	s.set(replied(s.home), detour{path: "/fal-ai/model-a", status: http.StatusFound})
	_, err := enqueue(context.Background(), none, falKey, s.home+"/", "fal-ai/model-a", map[string]any{"prompt": "a lake"})
	refused, ok := errors.AsType[*statusError](err)
	if !ok || refused.Status != http.StatusFound || refused.Message != "FAL queue returned a redirect without a Location header, and redirects are not followed." || len(s.taken()) != 1 {
		t.Errorf("redirect without Location returned %v", err)
	}
}

// TestQueueAddress verifies that queue() trims RunHost and defaults to fal.run when blank.
func TestQueueAddress(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: generationconfig.ImageKey, Title: "Images"}, {Key: falconfig.Key, Parent: generationconfig.ImageKey,
		Title: "FAL", Settings: []config.Setting{{Key: falconfig.RunHost, Title: "Host", Default: falconfig.QueueRun}}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	for _, c := range []struct{ written, want string }{{"", "https://queue.fal.run/"}, {"  ", "https://queue.fal.run/"},
		{" run.example.test ", "https://queue.run.example.test/"}} {
		if err := cfg.Set(falconfig.RunHost, c.written); err != nil {
			t.Fatal(err)
		}
		if got := queue(cfg); got != c.want {
			t.Errorf("queue(%q) = %q, want %q", c.written, got, c.want)
		}
	}
}

// TestSendDoesNotRetryOversizeReply verifies that a reply exceeding generation.MaxReply fails permanently on the first attempt.
func TestSendDoesNotRetryOversizeReply(t *testing.T) {
	var hits atomic.Int32
	chunk := bytes.Repeat([]byte("a"), 1<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		for range 65 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	_, err := send(context.Background(), none, falKey, http.MethodGet, srv.URL+"/oversize", nil, 0, nil)
	if _, ok := errors.AsType[*generation.TooLarge](err); !ok {
		t.Fatalf("send error = %v, want *generation.TooLarge", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("oversize endpoint requested %d times, want 1", got)
	}
}

// TestWaitTimeoutCancelsJob verifies that exceeding the queue wait sends PUT to cancel_url and wraps context.DeadlineExceeded.
func TestWaitTimeoutCancelsJob(t *testing.T) {
	var canceled atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPut && r.URL.Path == jobPath+"/cancel":
			canceled.Add(1)
			io.WriteString(w, "{}")
		default:
			io.WriteString(w, `{"status":"IN_PROGRESS"}`)
		}
	}))
	t.Cleanup(srv.Close)

	h := &handle{
		env:        none,
		key:        falKey,
		id:         "req-a",
		status:     srv.URL + jobPath + "/status",
		response:   srv.URL + jobPath,
		cancelling: srv.URL + jobPath + "/cancel",
	}
	_, err := h.waitWithin(context.Background(), 40*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waitWithin error = %v, want context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("waitWithin error = %q, expected cancel explanation", err.Error())
	}
	if got := canceled.Load(); got != 1 {
		t.Fatalf("cancel requests = %d, want 1", got)
	}
}
