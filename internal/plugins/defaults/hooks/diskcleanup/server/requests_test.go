package server

import (
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	diskcleanupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1"
)

// sentOnce verifies that a request sent twice with the same request ID takes effect once and gets the first answer the second time, and
// that the same request with another request ID, and with none, takes effect again. undo puts back what a request that took effect
// changed, so every request that runs takes effect again and one answered from its receipt leaves what undo put back. effects counts
// what the requests did, or tells whether the change they make is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), effects func() int, undo func()) {
	t.Helper()
	before := effects()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if effects() == before {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	held := effects()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if effects() != held {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		held := effects()
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if effects() == held {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// TestCleanupChangesAnswerARepeatOnce verifies, for every disk cleanup call that takes a request ID, that a request sent again with the
// same request ID gets the first answer and does nothing twice, and that the same request with another request ID, and with none, acts
// again.
func TestCleanupChangesAnswerARepeatOnce(t *testing.T) {
	c := compose(t)
	ctx := t.Context()
	client := c.client()
	// gone reports 1 when path is no longer on disk, and 0 while it is.
	gone := func(path string) func() int {
		return func() int {
			if fsx.Lexists(path) {
				return 0
			}
			return 1
		}
	}
	// tracked reports 1 while disk cleanup tracks path, and 0 otherwise.
	tracked := func(path string) func() int {
		return func() int {
			t.Helper()
			record, err := c.cleanup.Load(c.cfg)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range record.Entries {
				if entry.Path == fsx.Resolved(path) {
					return 1
				}
			}
			return 0
		}
	}
	// track and forget track path as a temporary file and stop tracking it, without a request ID.
	track := func(path string) func() {
		return func() {
			t.Helper()
			if _, err := client.Track(ctx, &diskcleanupv1.TrackRequest{Path: path, Category: cleanup.Temp}); err != nil {
				t.Fatal(err)
			}
		}
	}
	forget := func(path string) func() {
		return func() {
			t.Helper()
			if _, err := client.Forget(ctx, &diskcleanupv1.ForgetRequest{Path: path}); err != nil {
				t.Fatal(err)
			}
		}
	}

	due := c.seed(t, "old.tmp", cleanup.Temp, 30)
	sentOnce(t, "Run", func(id string) (*diskcleanupv1.RunResponse, error) {
		return client.Run(ctx, &diskcleanupv1.RunRequest{RequestId: id})
	}, gone(due), func() { c.seed(t, "old.tmp", cleanup.Temp, 30) })

	asked := c.seed(t, "research.md", cleanup.Research, 40)
	sentOnce(t, "Delete", func(id string) (*diskcleanupv1.RunResponse, error) {
		return client.Delete(ctx, &diskcleanupv1.DeleteRequest{Path: asked, RequestId: id})
	}, gone(asked), func() { c.seed(t, "research.md", cleanup.Research, 40) })

	path := c.scratch(t, "notes.tmp")
	sentOnce(t, "Track", func(id string) (*diskcleanupv1.TrackResponse, error) {
		return client.Track(ctx, &diskcleanupv1.TrackRequest{Path: path, Category: cleanup.Temp, RequestId: id})
	}, tracked(path), forget(path))

	track(path)()
	sentOnce(t, "Forget", func(id string) (*diskcleanupv1.ForgetResponse, error) {
		return client.Forget(ctx, &diskcleanupv1.ForgetRequest{Path: path, RequestId: id})
	}, func() int { return 1 - tracked(path)() }, track(path))

	forget(path)()
	sentOnce(t, "Command", func(id string) (*diskcleanupv1.CommandResponse, error) {
		return client.Command(ctx, &diskcleanupv1.CommandRequest{Line: "track notes.tmp temp", Cwd: filepath.Dir(path), RequestId: id})
	}, tracked(path), forget(path))
}
