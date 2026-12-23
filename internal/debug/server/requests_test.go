package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/debug"
	"github.com/lotekrelay/icebath/v2/internal/status"
	debugv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/debug/v1"
)

// pastes is a paste service in this process that counts the pastes it takes and deletes.
type pastes struct {
	mu            sync.Mutex
	made, deleted int
}

// counts returns how many pastes the service took and deleted.
func (p *pastes) counts() (made, deleted int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.made, p.deleted
}

func (p *pastes) Services() []debug.Service {
	return []debug.Service{{Name: "counted", Title: "Counted pastes", Site: "paste.invalid",
		Upload: func(context.Context, *http.Client, string, time.Duration) (string, error) {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.made++
			return "https://paste.invalid/" + strconv.Itoa(p.made), nil
		},
		Delete: func(context.Context, *http.Client, string) error {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.deleted++
			return nil
		},
		Owns: func(address string) bool { return strings.HasPrefix(address, "https://paste.invalid/") }}}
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

// TestDebugRequestsAnswerARepeatOnce verifies that Collect, Share and Delete sent again with the same request ID get the first answer and
// collect, upload or delete nothing twice, and that another request ID, and none, act again.
func TestDebugRequestsAnswerARepeatOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	dg := debug.New(cfg, status.New(cfg))
	paste := &pastes{}
	dg.Register(paste)
	s := &service{config: cfg, debug: dg}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	collect := func(id string) (*debugv1.CollectResponse, error) {
		return s.Collect(ctx, &debugv1.CollectRequest{Profile: "default", Full: true, Alone: true, RequestId: id})
	}
	first, err := collect("request-a")
	if err != nil || first.GetToken() == "" {
		t.Fatalf("Collect = %v, %v, want a report under a token", first, err)
	}
	if again, err := collect("request-a"); err != nil || !proto.Equal(first, again) {
		t.Errorf("Collect sent again with its request ID = %v, %v, want the first report under its token", again, err)
	}
	for _, id := range []string{"request-b", ""} {
		if other, err := collect(id); err != nil || other.GetToken() == first.GetToken() {
			t.Errorf("Collect with request ID %q = %v, %v, want a report under a token of its own", id, other, err)
		}
	}

	tokens := map[string]string{}
	counted(t, "Share", func(id string) (*debugv1.ShareResponse, error) {
		token, kept := tokens[id]
		if !kept || id == "" {
			report, err := collect("")
			if err != nil {
				return nil, err
			}
			token = report.GetToken()
			tokens[id] = token
		}
		return s.Share(ctx, &debugv1.ShareRequest{Profile: "default", Token: token, RequestId: id})
	}, func() int {
		made, _ := paste.counts()
		return made
	})

	counted(t, "Delete", func(id string) (*debugv1.DeleteResponse, error) {
		return s.Delete(ctx, &debugv1.DeleteRequest{Profile: "default", Addresses: []string{"https://paste.invalid/1"}, RequestId: id})
	}, func() int {
		_, deleted := paste.counts()
		return deleted
	})
}
