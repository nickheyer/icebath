package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/folders"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	hooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
)

// repeats sends call with the request ID request-a twice and fails unless the work took effect once, as effects counts it, and the
// second answer equals the first. It then sends call with the request ID request-b and with no request ID, and fails unless again
// reports from each answer, and from whether effects grew, that the work ran again.
func repeats[T proto.Message](t *testing.T, what string, call func(id string) (T, error), effects func() int,
	again func(answer T, err error, grew bool) bool) {
	t.Helper()
	before := effects()
	first, err := call("request-a")
	if err != nil {
		t.Fatalf("%s with a request ID = %v", what, err)
	}
	if done := effects() - before; done != 1 {
		t.Fatalf("%s with a request ID took effect %d times, want once", what, done)
	}
	repeat, err := call("request-a")
	if err != nil || !proto.Equal(first, repeat) {
		t.Fatalf("%s sent again with the same request ID = %v, %v, want the first answer %v", what, repeat, err, first)
	}
	if done := effects() - before; done != 1 {
		t.Fatalf("%s sent again with the same request ID took effect again, %d times in all, want once", what, done)
	}
	for _, id := range []string{"request-b", ""} {
		was := effects()
		answer, err := call(id)
		if !again(answer, err, effects() > was) {
			t.Errorf("%s with the request ID %q = %v, %v, want the work done again", what, id, answer, err)
		}
	}
}

// doneAgain reports that a later call did the work again and it took effect.
func doneAgain[T proto.Message](_ T, err error, grew bool) bool {
	return err == nil && grew
}

// refusedAgain reports that a later call did the work again and was refused, because the first call had already done it.
func refusedAgain[T proto.Message](_ T, err error, grew bool) bool {
	return !grew && connect.CodeOf(err) == connect.CodeFailedPrecondition
}

// listed returns the listing of s, failing the test when it cannot be read.
func listed(t *testing.T, s *service) *hooksv1.ListResponse {
	t.Helper()
	listing, err := s.List(t.Context(), &hooksv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return listing
}

// TestHookChangesWithARequestIDAreMadeOnce verifies that Add, Edit and Remove sent again with the same request ID answer as the first
// request did without changing the hooks again, and that the same request with another request ID or with none changes them again,
// which is refused because the first request already made the change.
func TestHookChangesWithARequestIDAreMadeOnce(t *testing.T) {
	s, _ := served(t)
	ctx := t.Context()
	hooked := func(written string) int {
		n := 0
		for _, hook := range listed(t, s).GetHooks() {
			if hook.GetEvent() == hooks.SessionStart && hook.GetCommand() == written {
				n++
			}
		}
		return n
	}
	command := filepath.Join(t.TempDir(), "notify.sh")
	repeats(t, "Add", func(id string) (*hooksv1.ChangeResponse, error) {
		return s.Add(ctx, &hooksv1.AddRequest{Event: hooks.SessionStart, Command: command, RequestId: id})
	}, func() int { return hooked(command) }, refusedAgain[*hooksv1.ChangeResponse])
	renamed := command + " --loud"
	repeats(t, "Edit", func(id string) (*hooksv1.ChangeResponse, error) {
		return s.Edit(ctx, &hooksv1.EditRequest{Event: hooks.SessionStart, Command: command, Fields: []string{shellconfig.Command},
			To: renamed, RequestId: id})
	}, func() int { return hooked(renamed) }, refusedAgain[*hooksv1.ChangeResponse])
	repeats(t, "Remove", func(id string) (*hooksv1.ChangeResponse, error) {
		return s.Remove(ctx, &hooksv1.RemoveRequest{Event: hooks.SessionStart, Command: renamed, RequestId: id})
	}, func() int { return 1 - hooked(renamed) }, refusedAgain[*hooksv1.ChangeResponse])
}

// TestWebhookChangesWithARequestIDAreMadeOnce verifies that AddWebhook, EditWebhook and RemoveWebhook sent again with the same request ID
// answer as the first request did without changing the webhooks again, and that the same request with another request ID or with none
// changes them again: it adds another webhook, and the edit or removal of what the first request changed is refused.
func TestWebhookChangesWithARequestIDAreMadeOnce(t *testing.T) {
	s, _ := served(t)
	ctx := t.Context()
	posting := func(address string) int {
		n := 0
		for _, webhook := range listed(t, s).GetWebhooks() {
			if webhook.GetUrl() == address {
				n++
			}
		}
		return n
	}
	address := "https://example.test/receiver"
	repeats(t, "AddWebhook", func(id string) (*hooksv1.ChangeResponse, error) {
		return s.AddWebhook(ctx, &hooksv1.AddWebhookRequest{Url: address, Events: []string{hooks.PostToolCall}, RequestId: id})
	}, func() int { return posting(address) }, doneAgain[*hooksv1.ChangeResponse])
	team, moved := "https://example.test/hooks/${HOOK_KEY}", "https://example.test/moved"
	repeats(t, "EditWebhook", func(id string) (*hooksv1.ChangeResponse, error) {
		return s.EditWebhook(ctx, &hooksv1.EditWebhookRequest{Key: team, Fields: []string{shellconfig.URL}, Url: moved, RequestId: id})
	}, func() int { return posting(moved) }, refusedAgain[*hooksv1.ChangeResponse])
	repeats(t, "RemoveWebhook", func(id string) (*hooksv1.ChangeResponse, error) {
		return s.RemoveWebhook(ctx, &hooksv1.RemoveWebhookRequest{Key: moved, RequestId: id})
	}, func() int { return 1 - posting(moved) }, refusedAgain[*hooksv1.ChangeResponse])
}

// TestAWebhookTestWithARequestIDPostsOnce verifies that TestWebhook sent again with the same request ID answers as the first request did
// without posting the sample event again, and that the same request with another request ID or with none posts it again.
func TestAWebhookTestWithARequestIDPostsOnce(t *testing.T) {
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY",
		"no_proxy"} {
		t.Setenv(name, "")
	}
	s, _ := served(t)
	ctx := t.Context()
	// The receiver listens on the loopback address, which a webhook posts to only when private addresses are allowed.
	if err := s.config.Set(webconfig.PrivateURLs, true); err != nil {
		t.Fatal(err)
	}
	var posts atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(receiver.Close)
	added, err := s.AddWebhook(ctx, &hooksv1.AddWebhookRequest{Url: receiver.URL + "/events", Events: []string{hooks.PostToolCall}})
	if err != nil {
		t.Fatal(err)
	}
	repeats(t, "TestWebhook", func(id string) (*hooksv1.TestWebhookResponse, error) {
		return s.TestWebhook(ctx, &hooksv1.TestWebhookRequest{Key: added.GetKey(), RequestId: id})
	}, func() int { return int(posts.Load()) }, func(answer *hooksv1.TestWebhookResponse, err error, grew bool) bool {
		return err == nil && grew && answer.GetOk()
	})
}

// TestHookRunsWithARequestIDRunOnce verifies that Test, Check and TestFolder sent again with the same request ID answer as the first
// request did without running the hook again, and that the same request with another request ID or with none runs it again.
func TestHookRunsWithARequestIDRunOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the sample hook is a POSIX shell script")
	}
	s, _ := served(t)
	ctx := t.Context()
	dir := t.TempDir()
	counted := filepath.Join(dir, "runs.txt")
	runs := func() int {
		data, _ := os.ReadFile(counted)
		return strings.Count(string(data), "\n")
	}
	script := []byte("#!/bin/sh\ncat >/dev/null\necho run >> '" + counted + "'\necho '{}'\n")
	// The hook folder is written before anything lists the hooks, so the first look at the hook folders finds it.
	folder := filepath.Join(s.config.ProfileDir(s.config.Profile()), folders.Root, "counter")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, folders.Manifest), []byte("name: Counter\nevents: [agent:start]\ncommand: ./count.sh\n"),
		0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "count.sh"), script, 0o755); err != nil {
		t.Fatal(err)
	}
	command := filepath.Join(dir, "count.sh")
	if err := os.WriteFile(command, script, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(ctx, &hooksv1.AddRequest{Event: hooks.SessionStart, Command: command, Allow: true}); err != nil {
		t.Fatal(err)
	}
	repeats(t, "Test", func(id string) (*hooksv1.TestResponse, error) {
		return s.Test(ctx, &hooksv1.TestRequest{Event: hooks.SessionStart, Command: command, RequestId: id})
	}, runs, doneAgain[*hooksv1.TestResponse])
	repeats(t, "Check", func(id string) (*hooksv1.CheckResponse, error) {
		return s.Check(ctx, &hooksv1.CheckRequest{Event: hooks.SessionStart, Command: command, RequestId: id})
	}, runs, doneAgain[*hooksv1.CheckResponse])
	repeats(t, "TestFolder", func(id string) (*hooksv1.TestResponse, error) {
		return s.TestFolder(ctx, &hooksv1.TestFolderRequest{Name: "counter", RequestId: id})
	}, runs, doneAgain[*hooksv1.TestResponse])
}
