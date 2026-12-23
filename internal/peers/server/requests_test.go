package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	peersv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/peers/v1"
)

// counting is the runs API of another icebath server that starts a run of its own for every run asked, each one already completed, and
// counts the runs it starts and stops, with the idempotency key of the latest start.
type counting struct {
	mu               sync.Mutex
	started, stopped int
	key              string
}

// counts returns how many runs the peer started and stopped, and the idempotency key of the latest start.
func (c *counting) counts() (started, stopped int, key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.started, c.stopped, c.key
}

func (c *counting) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	path := request.URL.Path
	switch {
	case request.Method == http.MethodPost && path == "/v1/runs":
		c.started++
		c.key = request.Header.Get("Idempotency-Key")
		json.NewEncoder(w).Encode(map[string]any{"run_id": "run_" + strconv.Itoa(c.started), "status": "completed"})
	case request.Method == http.MethodPost && strings.HasSuffix(path, "/stop"):
		c.stopped++
		json.NewEncoder(w).Encode(map[string]any{"run_id": strings.TrimSuffix(strings.TrimPrefix(path, "/v1/runs/"), "/stop"),
			"status": "stopping"})
	case strings.HasPrefix(path, "/v1/runs/"):
		json.NewEncoder(w).Encode(map[string]any{"run_id": strings.TrimPrefix(path, "/v1/runs/"), "status": "completed", "session_id": "s1"})
	case path == "/v1/capabilities":
		json.NewEncoder(w).Encode(map[string]any{})
	default:
		http.NotFound(w, request)
	}
}

// counted verifies that send with the request ID request-a takes one effect, that the same request sent again gets the first answer and
// takes none, and that send with the request ID request-b and with none takes one each. effects counts what the requests did.
func counted[T proto.Message](t *testing.T, what string, send func(id string) (T, error), effects func() int) {
	t.Helper()
	before := effects()
	first, err := send("request-a")
	if err != nil || effects() != before+1 {
		t.Fatalf("%s: the first request = %v, %v after %d effects, want one effect", what, first, err, effects()-before)
	}
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if effects() != before+1 {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for i, id := range []string{"request-b", ""} {
		if _, err := send(id); err != nil || effects() != before+2+i {
			t.Fatalf("%s: the request with request ID %q = %v after %d effects, want it run again", what, id, err, effects()-before)
		}
	}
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

// TestPeerRequestsAnswerARepeatOnce verifies, for every PeersService call that takes a request ID, that a request sent again with the
// same request ID gets the first answer and does nothing twice, also after what it changed was put back, and that the same request with
// another request ID, and with none, acts again. A run started with a request ID and no key sends the peer the key the request ID makes.
func TestPeerRequestsAnswerARepeatOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	peer := &counting{}
	far := httptest.NewServer(peer)
	t.Cleanup(far.Close)
	cfg, store := keeping(t, dir, far.URL)
	s := &service{config: cfg, verbs: &Verbs{config: cfg, peers: store}}
	ctx := context.Background()
	own := cfg.In("default")

	counted(t, "Run", func(id string) (*peersv1.RunResponse, error) {
		return s.Run(ctx, &peersv1.RunRequest{Profile: "default", Target: "spark", Text: "Summarize the logs.", RequestId: id})
	}, func() int {
		started, _, _ := peer.counts()
		return started
	})
	if _, err := s.Run(ctx, &peersv1.RunRequest{Profile: "default", Target: "spark", Text: "Check the disk.", RequestId: "request-c"}); err != nil {
		t.Fatal(err)
	}
	if _, _, key := peer.counts(); key != runKey("default", "spark", "request-c") {
		t.Errorf("a run with a request ID and no key sent the peer the key %q, want the one the request ID makes", key)
	}

	counted(t, "Stop", func(id string) (*peersv1.StopResponse, error) {
		return s.Stop(ctx, &peersv1.StopRequest{Profile: "default", Target: "spark", Run: "run_1", RequestId: id})
	}, func() int {
		_, stopped, _ := peer.counts()
		return stopped
	})

	counted(t, "Command", func(id string) (*peersv1.CommandResponse, error) {
		return s.Command(ctx, &peersv1.CommandRequest{Profile: "default", Words: "run spark Summarize the logs.", RequestId: id})
	}, func() int {
		started, _, _ := peer.counts()
		return started
	})

	named := func(name string) bool {
		listed, err := store.List(own)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(listed, func(p peers.Peer) bool { return p.Name == name })
	}
	sentOnce(t, "Save", func(id string) (*peersv1.SaveResponse, error) {
		return s.Save(ctx, &peersv1.SaveRequest{Profile: "default", Peer: &peersv1.Peer{Name: "other", Url: far.URL}, Key: "a-key",
			RequestId: id})
	}, func() bool { return named("other") }, func() {
		if err := store.Remove(own, "other"); err != nil {
			t.Fatal(err)
		}
	})
	sentOnce(t, "Remove", func(id string) (*peersv1.RemoveResponse, error) {
		return s.Remove(ctx, &peersv1.RemoveRequest{Profile: "default", Name: "spark", RequestId: id})
	}, func() bool { return !named("spark") }, func() {
		if _, _, err := store.Save(own, peers.Peer{Name: "spark", URL: far.URL}, "the-key"); err != nil {
			t.Fatal(err)
		}
	})

	forget := func(id string) (*peersv1.ForgetResponse, error) {
		return s.Forget(ctx, &peersv1.ForgetRequest{Profile: "default", Target: "spark", Run: "run_1", RequestId: id})
	}
	first, err := forget("request-a")
	if err != nil || !first.GetForgot() {
		t.Fatalf("Forget of a kept run = %v, %v, want it forgotten", first, err)
	}
	if again, err := forget("request-a"); err != nil || !proto.Equal(first, again) {
		t.Errorf("Forget sent again with its request ID = %v, %v, want the first answer", again, err)
	}
	for _, id := range []string{"request-b", ""} {
		if other, err := forget(id); err != nil || other.GetForgot() {
			t.Errorf("Forget with request ID %q = %v, %v, want it run again and find the run already forgotten", id, other, err)
		}
	}
}
