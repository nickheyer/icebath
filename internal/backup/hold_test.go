package backup

import (
	"archive/zip"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// guarded is a registrant whose store, the folder store of each profile, must be copied and put back whole: its file ref names the file
// under objects that holds what the store keeps. It holds the store with a lock file beside it. When writer is set, Hold runs it once
// before it takes the lock, as the writer that held the store until then; seen records what ref held each time the store was held and
// each time it was let go.
type guarded struct {
	dir    string
	writer func()
	refuse error
	seen   []string
	// extra is a second path of the store, beside it, or "".
	extra string
	// calls counts the holds asked for; also names a file whose content seen records with each letting go, or "".
	calls int
	also  string
	// cancel, when set, is called by the hold numbered cancelAt instead of taking the lock, which then fails with the end of ctx.
	cancel   context.CancelFunc
	cancelAt int
	// after, when set, runs once a hold is let go, as the next writer of the store.
	after func()
}

func (g *guarded) Keeps(*config.Config) []Kept {
	kept := []Kept{{Path: "store", Kind: State, Title: "Store"}}
	if g.extra != "" {
		kept = append(kept, Kept{Path: g.extra, Kind: State, Title: "Store"})
	}
	return kept
}

func (g *guarded) Hold(ctx context.Context, cfg *config.Config, at Kept) (func(), error) {
	if at.Path != "store" && at.Path != g.extra || cfg.ProfileDir(cfg.Profile()) != g.dir {
		return nil, errors.New("held for the wrong store")
	}
	g.calls++
	if g.refuse != nil {
		return nil, g.refuse
	}
	if writer := g.writer; writer != nil {
		g.writer = nil
		writer()
	}
	if g.cancel != nil && g.calls == g.cancelAt {
		g.cancel()
		return nil, ctx.Err()
	}
	release, err := fsx.Lock(ctx, filepath.Join(g.dir, ".store.lock"), 0)
	if err != nil {
		return nil, err
	}
	g.seen = append(g.seen, "held "+g.ref())
	return func() {
		gone := "let go " + g.ref()
		if g.also != "" {
			data, _ := os.ReadFile(g.also)
			gone += " with " + string(data)
		}
		g.seen = append(g.seen, gone)
		release()
		if after := g.after; after != nil {
			g.after = nil
			after()
		}
	}, nil
}

// ref returns what the store's ref names, or "none".
func (g *guarded) ref() string {
	data, err := os.ReadFile(filepath.Join(g.dir, "store", "ref"))
	if err != nil {
		return "none"
	}
	return string(data)
}

// fill makes the store name name, holding object.
func (g *guarded) fill(t *testing.T, name, object string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(g.dir, "store", "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.dir, "store", "objects", name), []byte(object), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.dir, "store", "ref"), []byte(name), 0o600); err != nil {
		t.Fatal(err)
	}
}

// move makes the store name name, holding object, and removes the object of was, as a writer of the store does in one go.
func (g *guarded) move(t *testing.T, was, name, object string) {
	t.Helper()
	g.fill(t, name, object)
	if err := os.Remove(filepath.Join(g.dir, "store", "objects", was)); err != nil {
		t.Fatal(err)
	}
}

// guardedHost returns a backup host whose default profile has a guarded store that names a, holding "object a".
func guardedHost(t *testing.T) (*Backup, *guarded) {
	t.Helper()
	b := planHost(t)
	g := &guarded{dir: b.config.ProfileDir("default")}
	b.Register(g)
	g.fill(t, "a", "object a")
	return b, g
}

// intact fails the test unless files, the store's files by path under the store, are exactly a store that names name, holding object.
func intact(t *testing.T, files map[string]string, name, object string) {
	t.Helper()
	want := map[string]string{"ref": name, "objects/" + name: object}
	if len(files) != len(want) || files["ref"] != name || files["objects/"+name] != object {
		t.Fatalf("the copied store holds %q, want %q: a store whose ref names what it holds", files, want)
	}
}

// A snapshot lists a held store again and copies it while it is held, so a writer that changed it after the snapshot listed the profile
// (moving the store from a to b and removing a) leaves a snapshot of the store as that writer left it, whole, with nothing failed.
func TestSnapshotCopiesAHeldStoreAsItsWriterLeftIt(t *testing.T) {
	b, g := guardedHost(t)
	g.writer = func() { g.move(t, "a", "b", "object b") }
	id, err := b.Snapshot(t.Context(), "held")
	if err != nil {
		t.Fatal(err)
	}
	dir := b.snapshotDir(id)
	m, _, err := b.read(folder{dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Failed) > 0 {
		t.Fatalf("the snapshot failed %q", m.Failed)
	}
	files := map[string]string{}
	for _, e := range m.Members {
		if rel, ok := strings.CutPrefix(e.Name, "profiles/default/store/"); ok {
			data, err := os.ReadFile(folder{dir: dir}.path(e.Name))
			if err != nil {
				t.Fatal(err)
			}
			files[rel] = string(data)
		}
	}
	intact(t, files, "b", "object b")
	if !slices.Equal(g.seen, []string{"held b", "let go b"}) {
		t.Fatalf("the store was held as %q, want once, around the copy", g.seen)
	}
}

// Every path one Holder declares in a profile is one store, held once while all of it is copied: a writer that moved the store and its
// index together leaves a snapshot with both as it left them, the index's folder copied even when it was not there when the snapshot
// listed the profile.
func TestSnapshotHoldsAStoreOfTwoPathsOnce(t *testing.T) {
	for i, listed := range []bool{true, false, true, false} {
		b, g := guardedHost(t)
		// The index's path is declared as it is, and then as a wildcard that matches it.
		g.extra = []string{"index", "ind*"}[i/2]
		index := filepath.Join(g.dir, "index", "at")
		if listed {
			if err := os.MkdirAll(filepath.Dir(index), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(index, []byte("a"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		g.writer = func() {
			g.move(t, "a", "b", "object b")
			if err := os.MkdirAll(filepath.Dir(index), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(index, []byte("b"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		id, err := b.Snapshot(t.Context(), "two paths")
		if err != nil {
			t.Fatal(err)
		}
		dir := b.snapshotDir(id)
		m, _, err := b.read(folder{dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{}
		for _, e := range m.Members {
			data, err := os.ReadFile(folder{dir: dir}.path(e.Name))
			if err != nil {
				t.Fatal(err)
			}
			files[strings.TrimPrefix(e.Name, "profiles/default/")] = string(data)
		}
		want := map[string]string{"store/ref": "b", "store/objects/b": "object b", "index/at": "b"}
		if len(m.Failed) > 0 || len(files) != len(want) || files["store/ref"] != "b" || files["store/objects/b"] != "object b" ||
			files["index/at"] != "b" {
			t.Fatalf("with the index %s listed %v, the snapshot holds %q and failed %q, want %q", g.extra, listed, files, m.Failed, want)
		}
		if !slices.Equal(g.seen, []string{"held b", "let go b"}) {
			t.Fatalf("with the index %s listed %v, the store was held as %q, want once, around copying both of its paths", g.extra, listed,
				g.seen)
		}
	}
}

// An archive lists a held store again and copies it while it is held, compressing the copies after letting it go, so a writer that
// changed the store after the backup listed the profile leaves an archive of the store as that writer left it, whole, and the writer
// that changes it again once it is let go, before the copies are compressed, changes nothing in the archive.
func TestArchiveCopiesAHeldStoreAsItsWriterLeftIt(t *testing.T) {
	b, g := guardedHost(t)
	g.writer = func() { g.move(t, "a", "b", "object b") }
	g.after = func() { g.move(t, "b", "z", "object z") }
	out := filepath.Join(t.TempDir(), "held.zip")
	made, err := b.Create(t.Context(), Ask{Profiles: []string{"default"}, Alone: true, Output: out}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(made.Manifest.Failed) > 0 {
		t.Fatalf("the archive failed %q", made.Manifest.Failed)
	}
	zr, err := zip.OpenReader(out)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	files := map[string]string{}
	for _, f := range zr.File {
		rel, ok := strings.CutPrefix(f.Name, "profiles/default/store/")
		if !ok {
			continue
		}
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		files[rel] = string(data)
	}
	intact(t, files, "b", "object b")
	if !slices.Equal(g.seen, []string{"held b", "let go b"}) {
		t.Fatalf("the store was held as %q, want once, around the copy", g.seen)
	}
	if entries, _ := os.ReadDir(filepath.Dir(out)); len(entries) != 1 {
		t.Fatalf("the backup left %v beside the archive", entries)
	}
}

// An archive copies a held store's files with their times and its databases with SQLite's own copy while the store is held, and
// reports progress through the store's files as it compresses them.
func TestArchiveKeepsTheTimesAndDatabasesOfAHeldStore(t *testing.T) {
	b, g := guardedHost(t)
	written := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(g.dir, "store", "ref"), written, written); err != nil {
		t.Fatal(err)
	}
	// The database stays open in write-ahead mode, so what it holds is in its log, which only SQLite's own copy takes along.
	address, err := sqlitex.URI(filepath.Join(g.dir, "store", "state.db"), "_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, statement := range []string{`PRAGMA journal_mode = WAL`, `PRAGMA wal_autocheckpoint = 0`, `CREATE TABLE kept (word TEXT)`,
		`INSERT INTO kept VALUES ('held')`} {
		if _, err := db.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "held.zip")
	var done []int
	made, err := b.Create(t.Context(), Ask{Profiles: []string{"default"}, Alone: true, Output: out}, func(_ string, n, _ int) {
		if n >= 0 {
			done = append(done, n)
		}
	})
	if err != nil || len(made.Manifest.Failed) > 0 {
		t.Fatalf("Create = (failed %q, %v)", made.Manifest.Failed, err)
	}
	if !slices.Equal(done, []int{0, 0, 1, 2, 3, 3}) {
		t.Fatalf("the backup reported progress %v, want each of the store's three files counted as it is written", done)
	}
	for _, e := range made.Manifest.Members {
		switch e.Name {
		case "profiles/default/store/ref":
			if !e.Modified.Equal(written) {
				t.Fatalf("the archive gives the store's ref the time %v, want %v", e.Modified, written)
			}
		case "profiles/default/store/state.db":
			if !e.Database {
				t.Fatal("the archive holds the store's database as a plain file")
			}
		}
	}
	zr, err := zip.OpenReader(out)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	f, err := zr.Open("profiles/default/store/state.db")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(t.TempDir(), "state.db")
	if err := os.WriteFile(copied, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := word(t, copied); got != "held" {
		t.Fatalf("the archived database holds %q, want held", got)
	}
}

// A restore holds a held store from before the pre-restore snapshot copies it until the last of its files is back in place, and no
// longer: when it takes the hold the store still names what it named before the restore, and when it lets it go the store names what
// the backup holds, whole, while the note put back after the store is not back yet; the pre-restore snapshot holds the store as the
// restore replaced it.
func TestRestorePutsAHeldStoreBackWhileItIsHeld(t *testing.T) {
	b, g := guardedHost(t)
	b.Register(fixedKept{{Path: "zz-note.txt", Kind: State, Title: "Note"}})
	g.also = filepath.Join(g.dir, "zz-note.txt")
	if err := os.WriteFile(g.also, []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := b.Snapshot(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	g.move(t, "a", "c", "object c")
	if err := os.WriteFile(g.also, []byte("after"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.seen = nil
	out, err := b.Restore(t.Context(), b.snapshotDir(id), Restoring{Profiles: []string{"default"}, Alone: true, Others: true}, nil)
	if err != nil || len(out.Failed) > 0 {
		t.Fatalf("Restore = (%+v, %v)", out, err)
	}
	if want := []string{"held c", "let go a with after"}; !slices.Equal(g.seen, want) {
		t.Fatalf("the store was held as %q, want %q: once, from before the pre-restore snapshot's copy until it is back", g.seen, want)
	}
	undo, _, err := b.read(folder{dir: b.snapshotDir(out.Undo)})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(undo.Members, func(e Entry) bool { return e.Name == "profiles/default/store/objects/c" }) {
		t.Fatalf("the pre-restore snapshot holds %+v, want the store as the restore replaced it", undo.Members)
	}
	unchanged(t, g.also, []byte("before"))
	data, err := os.ReadFile(filepath.Join(g.dir, "store", "objects", "a"))
	if err != nil || string(data) != "object a" {
		t.Fatalf("the restored store holds %q (%v) for a, want object a", data, err)
	}
}

// reloading is a feature that reloads its files after a restore: free records, each time it reloads, whether the lock at lock could be
// taken then, as a feature that reads the store under the store's lock takes it.
type reloading struct {
	lock string
	free []bool
}

func (r *reloading) Keeps(*config.Config) []Kept { return nil }

func (r *reloading) Release(Scope) error { return nil }

func (r *reloading) Restored(Scope) error {
	release, err := fsx.Lock(context.Background(), r.lock, 0)
	if err == nil {
		release()
	}
	r.free = append(r.free, err == nil)
	return nil
}

// A restore canceled while it holds a store, before the store's last file is back, still lets the store go, before the features reload.
func TestCanceledRestoreLetsTheStoreGo(t *testing.T) {
	b, g := guardedHost(t)
	r := &reloading{lock: filepath.Join(g.dir, ".store.lock")}
	b.Register(r)
	if err := os.WriteFile(filepath.Join(g.dir, "store", "objects", "x"), []byte("object x"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := b.Snapshot(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	g.move(t, "a", "c", "object c")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g.seen = nil
	// The restore is canceled as it puts the second of the store's three files back, so the third is left.
	putting := false
	progress := func(line string, done, _ int) {
		switch {
		case strings.HasPrefix(line, "Taking pre-restore snapshot"):
			putting = true
		case putting && line == "" && done == 1:
			cancel()
		}
	}
	if _, err := b.Restore(ctx, b.snapshotDir(id), Restoring{Profiles: []string{"default"}, Alone: true, Others: true},
		progress); !errors.Is(err, context.Canceled) {
		t.Fatalf("Restore = %v, want it canceled", err)
	}
	if len(g.seen) != 2 || !strings.HasPrefix(g.seen[1], "let go") {
		t.Fatalf("the store was held as %q, want the restore's hold let go after the cancel", g.seen)
	}
	if !slices.Equal(r.free, []bool{true}) {
		t.Fatalf("the features reloaded with the store free %v, want once, with the restore's hold let go", r.free)
	}
	if release, err := fsx.Lock(t.Context(), filepath.Join(g.dir, ".store.lock"), 0); err != nil {
		t.Fatalf("the store's lock is still held after the canceled restore: %v", err)
	} else {
		release()
	}
}

// A snapshot canceled while it waits for a store's hold ends canceled, instead of naming the store's files as failed and going on.
func TestSnapshotCanceledWaitingForAStoreEndsCanceled(t *testing.T) {
	b, g := guardedHost(t)
	// The store holds one file, listed last, so nothing after it would notice the cancel.
	if err := os.RemoveAll(filepath.Join(g.dir, "store", "objects")); err != nil {
		t.Fatal(err)
	}
	b.Register(fixedKept{{Path: "note.txt", Kind: State, Title: "Note"}})
	if err := os.WriteFile(filepath.Join(g.dir, "note.txt"), []byte("note"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g.cancel, g.cancelAt = cancel, 1
	if id, err := b.Snapshot(ctx, "canceled"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Snapshot = (%q, %v), want it canceled", id, err)
	}
}

// A file of a held store too large for a snapshot is named once among the skipped files, as the store's listing under its hold found it,
// and as the listing without the hold found it when the hold cannot be had.
func TestSnapshotSkipsALargeFileOfAHeldStoreOnce(t *testing.T) {
	for _, refuse := range []error{nil, errors.New("The store is busy")} {
		b, g := guardedHost(t)
		if err := b.config.Set(backupconfig.Largest, 8); err != nil {
			t.Fatal(err)
		}
		b.Register(fixedKept{{Path: "note.txt", Kind: State, Title: "Note"}})
		if err := os.WriteFile(filepath.Join(g.dir, "note.txt"), []byte("note"), 0o600); err != nil {
			t.Fatal(err)
		}
		g.fill(t, "a", "object aa")
		g.refuse = refuse
		id, err := b.Snapshot(t.Context(), "large")
		if err != nil {
			t.Fatal(err)
		}
		m, _, err := b.read(folder{dir: b.snapshotDir(id)})
		if err != nil {
			t.Fatal(err)
		}
		large := filepath.Join(g.dir, "store", "objects", "a")
		if !slices.Equal(m.Skipped, []string{large}) {
			t.Fatalf("with the hold refused by %v, the snapshot skipped %q, want %s once", refuse, m.Skipped, large)
		}
	}
}

// heldNotes is follows for a folder outside the icebath folder that a Holder keeps whole: seen records what the note held each time the
// folder was held and let go, and refuse makes the hold fail.
type heldNotes struct {
	follows
	note   string
	refuse error
	seen   []string
	// saved, when set, tells whether a snapshot holds the note yet, recorded with each hold.
	saved func() bool
}

func (h *heldNotes) Hold(context.Context, *config.Config, Kept) (func(), error) {
	if h.refuse != nil {
		return nil, h.refuse
	}
	if h.saved != nil {
		h.seen = append(h.seen, "saved "+strconv.FormatBool(h.saved()))
	}
	h.seen = append(h.seen, "held "+h.read())
	return func() { h.seen = append(h.seen, "let go "+h.read()) }, nil
}

// read returns what the note holds, or "none".
func (h *heldNotes) read() string {
	data, err := os.ReadFile(h.note)
	if err != nil {
		return "none"
	}
	return string(data)
}

// A file of a held store outside the icebath folder that a restore staged, because no feature used its path when the restore began, is
// put in place once the restored settings use the path while the store is held; when the hold cannot be had the file stays staged with
// the hold's reason.
func TestUnparkPutsAHeldStoreInPlaceWhileItIsHeld(t *testing.T) {
	for _, refuse := range []error{nil, errors.New("The notes are busy")} {
		b := planHost(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		notes := filepath.Join(home, "notes")
		h := &heldNotes{follows: follows{root: b.root(), path: notes}, note: filepath.Join(notes, "today.txt")}
		b.Register(fixedKept{{Path: "marker", Shared: true, Kind: State}})
		b.Register(h)
		marker := filepath.Join(b.root(), "marker")
		if err := os.WriteFile(marker, []byte("on"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(notes, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.note, []byte("from the snapshot"), 0o600); err != nil {
			t.Fatal(err)
		}
		id, err := b.Snapshot(t.Context(), "with-notes")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(notes); err != nil {
			t.Fatal(err)
		}
		h.seen, h.refuse = nil, refuse
		out, err := b.Restore(t.Context(), b.snapshotDir(id), Restoring{Others: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if refuse == nil {
			if len(out.Failed) != 0 || len(out.Parked) != 0 || out.Written != 2 {
				t.Fatalf("Restore = (%+v, %v), want both files written", out, err)
			}
			if want := []string{"held none", "let go from the snapshot"}; !slices.Equal(h.seen, want) {
				t.Fatalf("the notes were held as %q, want %q: around putting the staged note in place", h.seen, want)
			}
			continue
		}
		if len(out.Parked) != 1 || !strings.Contains(out.Parked[0].Reason, "The notes are busy.") || fsx.Lexists(h.note) {
			t.Fatalf("Restore = (%+v, %v), want the note left staged because the notes are busy", out, err)
		}
	}
}

// The note a staged file of a held store replaces is saved into the pre-restore snapshot while the store is held, not before.
func TestUnparkSavesTheReplacedFileWhileTheStoreIsHeld(t *testing.T) {
	b := planHost(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	notes := filepath.Join(home, "notes")
	h := &heldNotes{follows: follows{root: b.root(), path: notes}, note: filepath.Join(notes, "today.txt")}
	b.Register(fixedKept{{Path: "marker", Shared: true, Kind: State}})
	b.Register(h)
	marker := filepath.Join(b.root(), "marker")
	if err := os.WriteFile(marker, []byte("on"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(notes, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.note, []byte("from the snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := b.Snapshot(t.Context(), "with-notes")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.note, []byte("local"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.seen = nil
	h.saved = func() bool {
		snapshots, _ := b.Snapshots()
		return slices.ContainsFunc(snapshots, func(s Snapshot) bool {
			return s.ID != id && fsx.Exists(filepath.Join(s.Dir, filepath.FromSlash(outsideName(fsx.Resolved(h.note)))))
		})
	}
	out, err := b.Restore(t.Context(), b.snapshotDir(id), Restoring{Others: true}, nil)
	if err != nil || len(out.Failed) != 0 || len(out.Parked) != 0 {
		t.Fatalf("Restore = (%+v, %v), want the note put in place", out, err)
	}
	if want := []string{"saved false", "held local", "let go from the snapshot"}; !slices.Equal(h.seen, want) {
		t.Fatalf("the notes were held as %q, want %q: held before the local note was saved, and let go once the staged one was in place",
			h.seen, want)
	}
}

// A file outside the icebath folder that a Holder declares by itself is copied while it is held.
func TestSnapshotHoldsAHeldFileOutside(t *testing.T) {
	b := planHost(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	note := filepath.Join(home, "today.txt")
	h := &heldNotes{follows: follows{root: b.root(), path: note}, note: note}
	b.Register(fixedKept{{Path: "marker", Shared: true, Kind: State}})
	b.Register(h)
	for path, data := range map[string]string{filepath.Join(b.root(), "marker"): "on", note: "today"} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Snapshot(t.Context(), "file"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"held today", "let go today"}; !slices.Equal(h.seen, want) {
		t.Fatalf("the file was held as %q, want %q", h.seen, want)
	}
}

// A store whose hold cannot be had is left as it was by a restore, each of its files named as failed for the hold's reason, while the
// rest of the backup is put back; the pre-restore snapshot names the store's files as failed for the same reason.
func TestRestoreLeavesAStoreItCannotHoldAsItWas(t *testing.T) {
	b, g := guardedHost(t)
	b.Register(fixedKept{{Path: "note.txt", Kind: State, Title: "Note"}})
	note := filepath.Join(g.dir, "note.txt")
	if err := os.WriteFile(note, []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := b.Snapshot(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	g.move(t, "a", "c", "object c")
	if err := os.WriteFile(note, []byte("after"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.refuse, g.calls = errors.New("The store is busy"), 0
	out, err := b.Restore(t.Context(), b.snapshotDir(id), Restoring{Profiles: []string{"default"}, Alone: true, Others: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if g.calls != 1 {
		t.Fatalf("the store's hold was asked for %d times, want once, for the pre-restore snapshot and the restore", g.calls)
	}
	for _, name := range []string{"profiles/default/store/ref", "profiles/default/store/objects/a"} {
		if !failedWith(out, name, "The store is busy.") {
			t.Fatalf("Restore failed %q, want %s failed because the store is busy", out.Failed, name)
		}
	}
	if len(out.Failed) != 2 || out.Written != 1 {
		t.Fatalf("Restore wrote %d files and failed %q, want the note written and the store's two files failed", out.Written, out.Failed)
	}
	unchanged(t, note, []byte("before"))
	if g.ref() != "c" || fsx.Lexists(filepath.Join(g.dir, "store", "objects", "a")) {
		t.Fatalf("the store names %q after a restore that could not hold it, want c and no object a", g.ref())
	}
	undo, _, err := b.read(folder{dir: b.snapshotDir(out.Undo)})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"profiles/default/store/ref", "profiles/default/store/objects/c"} {
		if !slices.Contains(undo.Failed, name+": The store is busy.") {
			t.Fatalf("the pre-restore snapshot failed %q, want %s failed because the store is busy", undo.Failed, name)
		}
	}
}
