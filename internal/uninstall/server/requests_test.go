package server

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	uninstallv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/uninstall/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/uninstall/v1/uninstallv1connect"
)

// profiles is a profile store over the folders of the profiles default and work in a temporary folder, which counts the profiles it
// deletes.
type profiles struct {
	root    string
	deleted atomic.Int32
}

func (p *profiles) List() ([]string, error) { return []string{"default", "work"}, nil }
func (p *profiles) Dir(name string) string  { return filepath.Join(p.root, name) }
func (p *profiles) Stop(string) error       { return nil }
func (p *profiles) DeleteData(string) error { return nil }

// Delete removes the folder of the profile name and counts the deletion.
func (p *profiles) Delete(name, _ string) (string, []string, error) {
	p.deleted.Add(1)
	return "", nil, os.RemoveAll(p.Dir(name))
}

// TestRunFollowsTheUninstallOfARepeat verifies that a Run stream sent again with the request ID of an uninstall gets that uninstall's
// events without uninstalling again, where uninstalling again is refused for want of a reviewed plan, and that a stream with another
// request ID or none starts an uninstall of its own and is refused.
func TestRunFollowsTheUninstallOfARepeat(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "settings"))
	t.Cleanup(func() { cfg.Close() })
	store := &profiles{root: filepath.Join(dir, "profiles")}
	for _, name := range []string{"default", "work"} {
		if err := os.MkdirAll(store.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	un := uninstall.New(cfg, store)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	srv := server.New(cfg)
	Register(srv, un)
	c := uninstallv1connect.NewUninstallServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	ctx := t.Context()
	scope := &uninstallv1.Scope{Mode: string(uninstall.Wipe), Profiles: []string{"work"}}
	plan, err := c.Plan(ctx, &uninstallv1.PlanRequest{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	run := func(id string) ([]*uninstallv1.Event, error) {
		t.Helper()
		stream, err := c.Run(ctx, &uninstallv1.RunRequest{Scope: scope, Confirm: plan.GetConfirm(), RequestId: id})
		if err != nil {
			return nil, err
		}
		defer stream.Close()
		var events []*uninstallv1.Event
		for {
			event, err := stream.Receive()
			if errors.Is(err, io.EOF) {
				return events, nil
			}
			if err != nil {
				return events, err
			}
			events = append(events, event)
		}
	}
	first, err := run("run-a")
	if err != nil || len(first) == 0 || first[len(first)-1].GetAccount() == nil || store.deleted.Load() != 1 {
		t.Fatalf("Run = %v, %v after %d deletions, want the uninstall's events ending in its summary after one", first, err,
			store.deleted.Load())
	}
	same := func(a, b *uninstallv1.Event) bool { return proto.Equal(a, b) }
	if again, err := run("run-a"); err != nil || !slices.EqualFunc(again, first, same) || store.deleted.Load() != 1 {
		t.Errorf("Run sent again with the same request ID = %v, %v after %d deletions, want the first uninstall's events after one", again,
			err, store.deleted.Load())
	}
	// The first Run used the reviewed plan, so an uninstall of its own is refused for want of one.
	for _, id := range []string{"run-b", ""} {
		if _, err := run(id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("Run with request ID %q = %v, want FailedPrecondition from an uninstall of its own", id, err)
		}
	}
}

// TestAFollowerGetsEveryEventOfTheUninstall verifies that a stream following an uninstall started for a request ID gets the events the
// uninstall gave before it joined and those it gives after, in order, and ends as the uninstall ended, that a dropped uninstall leaves its
// request ID free for a new one, and that running holds no more than ranMost uninstalls.
func TestAFollowerGetsEveryEventOfTheUninstall(t *testing.T) {
	var r running
	held, first := r.hold("key-a")
	if !first {
		t.Fatal("the first request under a key was not the first")
	}
	if again, first := r.hold("key-a"); first || again != held {
		t.Fatal("a request sent again under the same key did not find the first uninstall")
	}
	step := func(text string) *uninstallv1.Event {
		return &uninstallv1.Event{Kind: &uninstallv1.Event_Step{Step: text}}
	}
	follow := func() ([]string, error) {
		var steps []string
		err := held.follow(t.Context(), func(event *uninstallv1.Event) error {
			steps = append(steps, event.GetStep())
			return nil
		})
		return steps, err
	}
	held.add(step("one"))
	type followed struct {
		steps []string
		err   error
	}
	done := make(chan followed, 1)
	go func() {
		steps, err := follow()
		done <- followed{steps, err}
	}()
	held.add(step("two"))
	refused := errors.New("refused")
	held.end(refused)
	if got := <-done; !slices.Equal(got.steps, []string{"one", "two"}) || !errors.Is(got.err, refused) {
		t.Errorf("a follower got %q and ended with %v, want one and two and the uninstall's error", got.steps, got.err)
	}
	if steps, err := follow(); !slices.Equal(steps, []string{"one", "two"}) || !errors.Is(err, refused) {
		t.Errorf("a follower that joined after the end got %q and ended with %v, want one and two and the uninstall's error", steps, err)
	}
	r.drop("key-a", held)
	if _, first := r.hold("key-a"); !first {
		t.Error("a request under the key of a dropped uninstall found it still")
	}
	for i := range ranMost {
		r.hold("key-" + strconv.Itoa(i))
	}
	if _, first := r.hold("key-a"); !first {
		t.Errorf("running still holds the oldest of %d uninstalls, want it forgotten", ranMost+1)
	}
}
