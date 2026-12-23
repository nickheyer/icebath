package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	diskcleanupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1/diskcleanupv1connect"
)

// composed is a server over its own settings folder with the profiles default and other, DiskCleanupService registered on it and
// tracking on in profile default.
type composed struct {
	cfg     *config.Config
	srv     *server.Server
	cleanup *cleanup.Cleanup
}

func compose(t *testing.T) composed {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	diskcleanupconfig.Register(cfg)
	srv := server.New(cfg)
	tidy := cleanup.New(cfg, nil)
	Register(&srv.Registry, cfg, tidy)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"default", "other"} {
		if err := os.MkdirAll(cfg.ProfileDir(profile), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(diskcleanupconfig.Enabled, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(diskcleanupconfig.Checkpoints, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = tidy.Close()
		cfg.Close()
	})
	return composed{cfg: cfg, srv: srv, cleanup: tidy}
}

// client returns a DiskCleanupService client of c inside this process, for a window on profile default.
func (c composed) client() diskcleanupv1connect.DiskCleanupServiceClient {
	return diskcleanupv1connect.NewDiskCleanupServiceClient(client.InProcess(c.srv.Services, client.NewIdentity("default")))
}

// scratch returns the path of name below the scratch folder of profile default, written with 14 bytes.
func (c composed) scratch(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(c.cfg.ProfileDir("default"), "scratch", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("temporary data"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// seed writes name below the scratch folder, tracks it under category and moves the start of its tracking days into the past, and
// returns the path as disk cleanup records it.
func (c composed) seed(t *testing.T, name, category string, days int) string {
	t.Helper()
	tracked, err := c.cleanup.Track(t.Context(), c.cfg, c.scratch(t, name), category, "test", "s1", "")
	if err != nil || !tracked.Fresh {
		t.Fatalf("Track(%s) = %+v, %v, want it tracked", name, tracked, err)
	}
	if days == 0 {
		return tracked.Entry.Path
	}
	record, err := c.cleanup.Load(c.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for i := range record.Entries {
		if record.Entries[i].Path == tracked.Entry.Path {
			record.Entries[i].At = record.Entries[i].At.Add(-time.Duration(days) * 24 * time.Hour)
		}
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cleanup.Path(c.cfg), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return tracked.Entry.Path
}

// TestStatusGroupsTrackedPathsAndCarriesWhatAClientShows verifies that Status lists tracked paths grouped by what the next run does
// with them, with the heading, the question, the note and the size and age a client shows, and the profile's totals, sentences and
// question.
func TestStatusGroupsTrackedPathsAndCarriesWhatAClientShows(t *testing.T) {
	c := compose(t)
	kept := c.seed(t, "new.tmp", cleanup.Temp, 0)
	gone := c.seed(t, "gone.tmp", cleanup.Temp, 0)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	changed := c.seed(t, "changed.tmp", cleanup.Temp, 0)
	if err := os.WriteFile(changed, []byte("changed by hand"), 0o600); err != nil {
		t.Fatal(err)
	}
	asked := c.seed(t, "research.md", cleanup.Research, 40)
	due := c.seed(t, "old.tmp", cleanup.Temp, 30)

	status, err := c.client().Status(t.Context(), &diskcleanupv1.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		path, due, heading string
		deletable          bool
	}{
		{due, cleanup.Auto, "Due for next cleanup", true},
		{asked, cleanup.Ask, "Requires confirmation", true},
		{kept, cleanup.Keep, "Retained until due", true},
		{changed, cleanup.Drop, "Excluded, dropped on next run", false},
		{gone, cleanup.Gone, "Missing on disk", false},
	}
	if len(status.GetItems()) != len(want) {
		t.Fatalf("Status() items = %+v, want %d", status.GetItems(), len(want))
	}
	for i, w := range want {
		item := status.GetItems()[i]
		if item.GetPath() != w.path || item.GetDue() != w.due || item.GetHeading() != w.heading || item.GetDeletable() != w.deletable ||
			item.GetShown() != fsx.Tilde(w.path) || item.GetTracked() == nil || item.GetSession() != "s1" {
			t.Errorf("item %d = %+v, want %s due %s under %q, deletable %v", i, item, w.path, w.due, w.heading, w.deletable)
		}
		switch {
		case w.deletable && item.GetQuestion() != "Delete "+fsx.Tilde(w.path)+", 14.0 B?":
			t.Errorf("item %s asks %q before Delete, want the path and its size", w.path, item.GetQuestion())
		case !w.deletable && (item.GetQuestion() != "" || item.GetNote() == ""):
			t.Errorf("item %s asks %q and notes %q, want an empty question and a note", w.path, item.GetQuestion(), item.GetNote())
		}
	}
	if note := status.GetItems()[3].GetNote(); note != "Never deleted: modified externally since last tracked. The next run stops tracking it." {
		t.Errorf("the changed file's note = %q", note)
	}
	if about := status.GetItems()[0].GetAbout(); about != "14.0 B, 30 days old" {
		t.Errorf("the due file's about = %q, want its size and age", about)
	}
	if status.GetAutoCount() != 1 || status.GetAutoSize() != 14 || status.GetAskCount() != 1 || status.GetAskSize() != 14 ||
		status.GetSize() != 70 || status.GetQuestion() != "Delete 1 due path, freeing 14.0 B?" || status.GetRunning() ||
		status.GetRecord() != cleanup.Path(c.cfg) || status.GetLog() != cleanup.LogPath(c.cfg) {
		t.Errorf("Status() totals = %+v, want 1 due, 1 asking, 70 bytes in all and the question", status)
	}
	for _, part := range []string{"Tracking 5 paths, 70.0 B in all.", "The next run deletes 1 path and frees 14.0 B.",
		"1 path requires confirmation, 14.0 B in all."} {
		if !strings.Contains(status.GetSaid(), part) {
			t.Errorf("Status().said = %q, want %q in it", status.GetSaid(), part)
		}
	}
}

// TestDeleteRefusesWhatIsNeverDeletedAndDeletesWhatAsks verifies that Delete refuses a path that is never deleted and leaves it
// tracked, deletes a path that requires confirmation, and refuses a relative path with no folder to take it from.
func TestDeleteRefusesWhatIsNeverDeletedAndDeletesWhatAsks(t *testing.T) {
	c := compose(t)
	ctx := t.Context()
	changed := c.seed(t, "changed.tmp", cleanup.Temp, 0)
	if err := os.WriteFile(changed, []byte("changed by hand"), 0o600); err != nil {
		t.Fatal(err)
	}
	asked := c.seed(t, "research.md", cleanup.Research, 40)
	if _, err := c.client().Delete(ctx, &diskcleanupv1.DeleteRequest{Path: changed}); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "is never deleted: modified externally") {
		t.Fatalf("Delete(changed file) = %v, want FailedPrecondition with the reason", err)
	}
	if !fsx.Lexists(changed) {
		t.Fatal("Delete refused the changed file but it is gone")
	}
	deleted, err := c.client().Delete(ctx, &diskcleanupv1.DeleteRequest{Path: "research.md", Cwd: filepath.Dir(asked)})
	if err != nil {
		t.Fatal(err)
	}
	if deleted.GetSaid() != "Deleted "+fsx.Tilde(asked)+", freed 14.0 B." || deleted.GetRun().GetDeleted() != 1 || fsx.Lexists(asked) {
		t.Fatalf("Delete(research.md) = %+v, want it deleted with a sentence about it", deleted)
	}
	status, err := c.client().Status(ctx, &diskcleanupv1.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(status.GetItems()) != 1 || status.GetItems()[0].GetPath() != changed {
		t.Fatalf("after Delete the items are %+v, want the changed file alone still tracked", status.GetItems())
	}
	if _, err := c.client().Delete(ctx, &diskcleanupv1.DeleteRequest{Path: "research.md"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Delete(relative path with no folder) = %v, want InvalidArgument", err)
	}
}

// TestTrackSaysWhatItDidAndWhy verifies Track with a new path, a tracked one, a path outside the cleanup folders and an unknown
// category, and Forget with a tracked and an untracked path.
func TestTrackSaysWhatItDidAndWhy(t *testing.T) {
	c := compose(t)
	ctx := t.Context()
	path := c.scratch(t, "notes.tmp")
	folder := filepath.Dir(path)
	if _, err := c.client().Track(ctx, &diskcleanupv1.TrackRequest{Path: path, Category: "junk"}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument || !strings.Contains(err.Error(), "Unknown category junk.") {
		t.Fatalf("Track(unknown category) = %v, want InvalidArgument naming the category", err)
	}
	tracked, err := c.client().Track(ctx, &diskcleanupv1.TrackRequest{Path: "notes.tmp", Category: "TEMP", Cwd: folder})
	if err != nil {
		t.Fatal(err)
	}
	resolved := fsx.Resolved(path)
	if !tracked.GetTracked() || tracked.GetAlready() || tracked.GetCategory() != cleanup.Temp || tracked.GetWhy() != "" ||
		tracked.GetSaid() != "Tracked "+fsx.Tilde(resolved)+" as temp." {
		t.Fatalf("Track(notes.tmp) = %+v, want it tracked as temp", tracked)
	}
	again, err := c.client().Track(ctx, &diskcleanupv1.TrackRequest{Path: path, Category: cleanup.Temp})
	if err != nil {
		t.Fatal(err)
	}
	if again.GetTracked() || !again.GetAlready() || again.GetCategory() != cleanup.Temp {
		t.Fatalf("Track(notes.tmp again) = %+v, want it already tracked", again)
	}
	outside := filepath.Join(t.TempDir(), "elsewhere.tmp")
	if err := os.WriteFile(outside, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused, err := c.client().Track(ctx, &diskcleanupv1.TrackRequest{Path: outside, Category: cleanup.Temp})
	if err != nil {
		t.Fatal(err)
	}
	if refused.GetTracked() || refused.GetAlready() || refused.GetWhy() != "outside the cleanup folders" ||
		!strings.HasPrefix(refused.GetSaid(), "Disk cleanup does not track ") {
		t.Fatalf("Track(outside) = %+v, want it refused with the reason", refused)
	}
	forgot, err := c.client().Forget(ctx, &diskcleanupv1.ForgetRequest{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if forgot.GetRemoved() != 1 || forgot.GetSaid() != "Disk cleanup no longer tracks "+fsx.Tilde(resolved)+"." || !fsx.Lexists(path) {
		t.Fatalf("Forget(notes.tmp) = %+v, want it untracked and kept on disk", forgot)
	}
	none, err := c.client().Forget(ctx, &diskcleanupv1.ForgetRequest{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if none.GetRemoved() != 0 || !strings.HasPrefix(none.GetSaid(), "Disk cleanup does not track ") {
		t.Fatalf("Forget(untracked) = %+v, want nothing removed with a sentence about it", none)
	}
}

// until receives from stream until a status satisfies done, and returns it.
func until(t *testing.T, stream diskcleanupv1connect.DiskCleanupServiceWatchClientStream,
	done func(*diskcleanupv1.StatusResponse) bool) *diskcleanupv1.StatusResponse {
	t.Helper()
	for {
		status, err := stream.Receive()
		if err != nil {
			t.Fatal(err)
		}
		if done(status) {
			return status
		}
	}
}

// TestWatchSendsTheStatusAgainWhenItChangesAndOnlyThen verifies that Watch sends the status at once, again when a path is tracked,
// when a run ends and when a path is forgotten, and stays quiet when a setting the status does not show changes.
func TestWatchSendsTheStatusAgainWhenItChangesAndOnlyThen(t *testing.T) {
	c := compose(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := c.client().Watch(ctx, &diskcleanupv1.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if len(first.GetItems()) != 0 || !strings.Contains(first.GetSaid(), "Nothing is tracked.") {
		t.Fatalf("first Watch() answer = %+v, want nothing tracked", first)
	}
	path := c.scratch(t, "one.tmp")
	if _, err := c.client().Track(ctx, &diskcleanupv1.TrackRequest{Path: path, Category: cleanup.Temp}); err != nil {
		t.Fatal(err)
	}
	tracked, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if len(tracked.GetItems()) != 1 || tracked.GetItems()[0].GetDue() != cleanup.Keep {
		t.Fatalf("Watch() after Track = %+v, want the new path retained until due", tracked.GetItems())
	}
	ran, err := c.client().Run(ctx, &diskcleanupv1.RunRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if ran.GetSaid() != "Nothing was due, so nothing was deleted." || ran.GetRun().GetSaid() != ran.GetSaid() {
		t.Fatalf("Run() = %+v, want nothing deleted with a sentence about it", ran)
	}
	after := until(t, stream, func(s *diskcleanupv1.StatusResponse) bool { return !s.GetRunning() && s.GetLast() != nil })
	if after.GetLast().GetSaid() != "Nothing was due, so nothing was deleted." || len(after.GetItems()) != 1 {
		t.Fatalf("Watch() after Run = %+v, want the run recorded and the path still tracked", after)
	}

	// A setting the status does not show changes nothing, so the next message comes from Forget.
	if err := c.cfg.Set(diskcleanupconfig.Checkpoints, true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.client().Forget(ctx, &diskcleanupv1.ForgetRequest{Path: path}); err != nil {
		t.Fatal(err)
	}
	forgot, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if len(forgot.GetItems()) != 0 {
		t.Fatalf("Watch() after Forget = %+v, want nothing tracked", forgot.GetItems())
	}
}

// TestACommandTakesRelativePathsFromItsFolderAndActsOnTheProfileItNames verifies that /disk-cleanup track takes a relative path from
// the folder the request names, that an "@profile" line acts on that profile, and that an unknown verb answers with the usage.
func TestACommandTakesRelativePathsFromItsFolderAndActsOnTheProfileItNames(t *testing.T) {
	c := compose(t)
	ctx := t.Context()
	path := c.scratch(t, "two.tmp")
	said, err := c.client().Command(ctx, &diskcleanupv1.CommandRequest{Line: "track two.tmp temp", Cwd: filepath.Dir(path)})
	if err != nil {
		t.Fatal(err)
	}
	if said.GetSaid() != "Tracked "+fsx.Tilde(fsx.Resolved(path))+" as temp." {
		t.Fatalf("Command(track two.tmp temp) = %q, want it tracked", said.GetSaid())
	}
	other, err := c.client().Command(ctx, &diskcleanupv1.CommandRequest{Line: "@other dry-run"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(other.GetSaid(), "two.tmp") || !strings.Contains(other.GetSaid(), "Disk cleanup is off for this profile") {
		t.Fatalf("Command(@other dry-run) = %q, want profile other, which tracks nothing and has tracking off", other.GetSaid())
	}
	unknown, err := c.client().Command(ctx, &diskcleanupv1.CommandRequest{Line: "frobnicate"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unknown.GetSaid(), "Unknown /disk-cleanup command frobnicate.") || !strings.Contains(unknown.GetSaid(), Usage) {
		t.Fatalf("Command(frobnicate) = %q, want the unknown command named with the usage", unknown.GetSaid())
	}
}
