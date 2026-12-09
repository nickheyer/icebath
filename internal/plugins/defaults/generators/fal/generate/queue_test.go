package generate

import (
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
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
	falconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/fal/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// falKey is the synthetic FAL key in every test: a key ID and a secret joined by a colon
const falKey = "fal-id-0001:fal-secret-0001"

// jobPath is the path for the test request id in the queue: the application, then requests and the id
const jobPath = "/fal-ai/model-a/requests/req-a"

// took is one request that the test queue took: the method, the host, the path, the query and the headers
type took struct {
	method, host, path string
	query              url.Values
	header             http.Header
}

// detour is the redirect that the test queue answers for one path: the status and the Location. The answer has no Location header when
// to is empty
type detour struct {
	path, to string
	status   int
}

// stall is a test FAL queue on loopback at three addresses: home, mapped (the home port under its IPv4-mapped IPv6 host, another host on
// the same port) and other (a second port). A submit answers with reply, a status read answers COMPLETED, a result read answers a picture
// address and a cancel answers an empty object. The detour path answers its redirect instead
type stall struct {
	home, mapped, other string

	mu     sync.Mutex
	reply  map[string]string
	detour detour
	took   []took
}

// stalled starts the two test servers on loopback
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

// set gives the submit reply and the redirect, and forgets the requests taken so far
func (s *stall) set(reply map[string]string, d detour) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reply, s.detour, s.took = reply, d, nil
}

// taken returns the requests that the servers took since the last set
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

// replied returns a queue reply for the test request id with the result, status and cancel addresses at the queue address
func replied(queue string) map[string]string {
	return map[string]string{"request_id": "req-a", "response_url": queue + jobPath, "status_url": queue + jobPath + "/status",
		"cancel_url": queue + jobPath + "/cancel"}
}

// keyed reports whether the request carried the test key
func keyed(hop took) bool {
	return hop.header.Get("Authorization") == "Key "+falKey
}

// none is the empty request environment: no proxy and no extra authorities
var none = httpx.Env(func(string) string { return "" })

// TestQueueSendsTheKeyToItsOrigin checks that a job with every address on the queue origin gets the key on the submit, the status read,
// the result read and the cancel
func TestQueueSendsTheKeyToItsOrigin(t *testing.T) {
	s := stalled(t)
	s.set(replied(s.home), detour{})
	h, err := enqueue(context.Background(), none, falKey, s.home+"/", "fal-ai/model-a", map[string]any{"prompt": "a lake"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := h.wait(context.Background())
	if err != nil || result["images"] == nil {
		t.Fatalf("the wait answered %v: %v", result, err)
	}
	stopped, stop := context.WithCancel(context.Background())
	stop()
	if err := h.stopped(stopped, stopped.Err()); !errors.Is(err, errInterrupted) {
		t.Fatalf("the stop answered %v", err)
	}
	hops := s.taken()
	want := []struct{ method, path string }{{http.MethodPost, "/fal-ai/model-a"}, {http.MethodGet, jobPath + "/status"},
		{http.MethodGet, jobPath}, {http.MethodPut, jobPath + "/cancel"}}
	if len(hops) != len(want) {
		t.Fatalf("the queue took %+v", hops)
	}
	home := strings.TrimPrefix(s.home, "http://")
	for i, hop := range hops {
		if hop.method != want[i].method || hop.path != want[i].path || hop.host != home || !keyed(hop) {
			t.Errorf("request %d came in the form %+v", i, hop)
		}
	}
	if hops[0].header.Get("X-Idempotency-Key") == "" || hops[1].query.Get("logs") != "0" {
		t.Errorf("the submit and the status read came in the forms %+v and %+v", hops[0], hops[1])
	}
}

// TestQueueRefusesAddressesOffItsOrigin checks that a reply with a result, status or cancel address on another port, host or scheme, or
// without a host, ends the job after the submit, so no address outside the queue origin gets a request. The refusal shows the two
// origins and never the key, even when the address host has the key secret in it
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
			said := "The fal.ai queue answered with a " + field.label + " address outside the queue origin " + origin(s.home) +
				", so icebath refused the job and did not send the FAL key there. The " + field.label + " address " + c.said
			if h != nil || err == nil || !strings.HasPrefix(err.Error(), said) || strings.Contains(err.Error(), "fal-secret-0001") ||
				strings.Contains(err.Error(), "fal-id-0001") {
				t.Errorf("%s %s: the submit answered %v", field.name, c.name, err)
			}
			if len(hops) != 1 || hops[0].method != http.MethodPost || hops[0].host != home || !keyed(hops[0]) {
				t.Errorf("%s %s: the queue took %+v", field.name, c.name, hops)
			}
		}
	}
}

// TestQueueNeverFollowsARedirect checks that a submit or a status read answered with any redirect status ends with that status, so the
// redirect target never gets a request, on the queue origin or off it. The failure shows the redirect origin, and a redirect without a
// Location fails too
func TestQueueNeverFollowsARedirect(t *testing.T) {
	s := stalled(t)
	home := strings.TrimPrefix(s.home, "http://")
	for _, to := range []string{s.home, s.mapped, s.other} {
		said := "the FAL queue redirected the request to " + origin(to) + ", and icebath never follows a redirect from the queue"
		for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
			http.StatusPermanentRedirect} {
			s.set(replied(s.home), detour{path: "/fal-ai/model-a", to: to + "/fal-ai/model-a", status: status})
			h, err := enqueue(context.Background(), none, falKey, s.home+"/", "fal-ai/model-a", map[string]any{"prompt": "a lake"})
			refused, ok := errors.AsType[*statusError](err)
			if h != nil || !ok || refused.Status != status || !strings.HasPrefix(refused.Message, said) {
				t.Errorf("%s %d: the submit answered %v", to, status, err)
			}
			if hops := s.taken(); len(hops) != 1 || hops[0].host != home || !keyed(hops[0]) {
				t.Errorf("%s %d: the submit came to %+v", to, status, hops)
			}

			s.set(replied(s.home), detour{path: jobPath + "/status", to: to + jobPath + "/status", status: status})
			h, err = enqueue(context.Background(), none, falKey, s.home+"/", "fal-ai/model-a", map[string]any{"prompt": "a lake"})
			if err != nil {
				t.Fatalf("%s %d: the submit answered %v", to, status, err)
			}
			_, err = h.wait(context.Background())
			refused, ok = errors.AsType[*statusError](err)
			if !ok || refused.Status != status || !strings.HasPrefix(refused.Message, said) {
				t.Errorf("%s %d: the status read answered %v", to, status, err)
			}
			hops := s.taken()
			if len(hops) != 2 || hops[1].method != http.MethodGet || hops[1].path != jobPath+"/status" {
				t.Fatalf("%s %d: the status read came to %+v", to, status, hops)
			}
			for _, hop := range hops {
				if hop.host != home || !keyed(hop) {
					t.Errorf("%s %d: a request came in the form %+v", to, status, hop)
				}
			}
		}
	}
	s.set(replied(s.home), detour{path: "/fal-ai/model-a", status: http.StatusFound})
	_, err := enqueue(context.Background(), none, falKey, s.home+"/", "fal-ai/model-a", map[string]any{"prompt": "a lake"})
	refused, ok := errors.AsType[*statusError](err)
	if !ok || refused.Status != http.StatusFound || refused.Message != "the FAL queue answered with a redirect that has no address, and "+
		"icebath never follows a redirect from the queue." || len(s.taken()) != 1 {
		t.Errorf("a redirect without a Location answered %v", err)
	}
}

// TestQueueAddress checks that the queue address takes the trimmed host setting, and takes fal.run when the setting is empty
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
			t.Errorf("the host setting %q gives the queue address %q, want %q", c.written, got, c.want)
		}
	}
}
