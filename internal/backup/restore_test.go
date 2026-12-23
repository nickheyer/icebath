package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type fixedKept []Kept

func (f fixedKept) Keeps(*config.Config) []Kept { return f }

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeUnsignedArchive(t *testing.T, path string, m Manifest, payloads map[string][]byte) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	rawManifest, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	mw, err := zw.Create(manifestName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mw.Write(rawManifest); err != nil {
		t.Fatal(err)
	}
	for name, body := range payloads {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// handMade returns the manifest of a backup nobody signed that holds members in the shared part.
func handMade(id string, members ...Entry) Manifest {
	return Manifest{Format: format, ID: id, Made: time.Now().UTC(), Reason: ByHand, Shared: true, Members: members}
}

// fileMember is the manifest entry of a file member that holds data.
func fileMember(name string, data []byte) Entry {
	return Entry{Name: name, Size: int64(len(data)), Mode: 0o600, Digest: sha256Hex(data), Kind: State.String()}
}

// linkMember is the manifest entry of a link member: a backup holds the link's text for it and states no size.
func linkMember(name, text string) Entry {
	return Entry{Name: name, Mode: uint32(os.ModeSymlink | 0o777), Digest: sha256Hex([]byte(text)), Kind: State.String(), Link: text}
}

// keyedHost returns a backup host that has its signing key, with the key's path and what the file holds: the file no restore below
// may change.
func keyedHost(t *testing.T) (*Backup, string, []byte) {
	t.Helper()
	b := planHost(t)
	if _, err := b.key(); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(b.KeyPath())
	if err != nil {
		t.Fatal(err)
	}
	return b, b.KeyPath(), original
}

// unchanged fails the test unless the file at path still holds original.
func unchanged(t *testing.T, path string, original []byte) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("%s was changed by the restore: %q, %v", path, got, err)
	}
}

// failedWith reports whether the restore listed member as failed for a reason that holds why.
func failedWith(out Outcome, member, why string) bool {
	return slices.ContainsFunc(out.Failed, func(line string) bool {
		return strings.HasPrefix(line, member+": ") && strings.Contains(line, why)
	})
}

// A manifest that lists one member twice is refused before anything is checked or written.
func TestRestoreRefusesAManifestThatListsAMemberTwice(t *testing.T) {
	b, key, original := keyedHost(t)
	payload := []byte("listed twice")
	archive := filepath.Join(t.TempDir(), "twice.zip")
	writeUnsignedArchive(t, archive, handMade("twice", fileMember("shared/alias", payload), fileMember("shared/alias", payload)),
		map[string][]byte{"shared/alias": payload})
	out, err := b.Restore(t.Context(), archive, Restoring{Trust: true, Others: true}, nil)
	if err == nil || !strings.Contains(err.Error(), "duplicate member") {
		t.Fatalf("restoring a manifest that lists a member twice = (%+v, %v), want the duplicate member refusal", out, err)
	}
	if fsx.Lexists(filepath.Join(b.root(), "alias")) {
		t.Fatal("the member listed twice was written")
	}
	unchanged(t, key, original)
}

// A link that is already there and leads to the folder of the signing key carries no member to the key: the member is listed as
// failed and the key stays, for a backup nobody signed and for a snapshot this installation signed itself, which is trusted with
// links that leave the part and still not with the files the computer keeps as its own.
func TestRestoreWritesNothingThroughALinkToAProtectedFile(t *testing.T) {
	evil := []byte("overwritten-signing-key")
	// redirect makes redir in the shared part lead to the folder that holds the signing key.
	redirect := func(t *testing.T, b *Backup) {
		t.Helper()
		at := filepath.Join(b.root(), "redir")
		err := os.Symlink("backups", at)
		if err != nil && fsx.LinkRefused(err) {
			err = fsx.LinkJunction(b.own(), "", at)
		}
		if errors.Is(err, errors.ErrUnsupported) {
			t.Skip("neither a symbolic link nor a junction can be made here")
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Run("unsigned", func(t *testing.T) {
		b, key, original := keyedHost(t)
		redirect(t, b)
		archive := filepath.Join(t.TempDir(), "through.zip")
		writeUnsignedArchive(t, archive, handMade("through", fileMember("shared/redir/signing.key", evil)),
			map[string][]byte{"shared/redir/signing.key": evil})
		out, err := b.Restore(t.Context(), archive, Restoring{Trust: true, Others: true}, nil)
		if err != nil || out.Written != 0 || !failedWith(out, "shared/redir/signing.key", "protected local file") {
			t.Fatalf("restore through a link to the signing key = (%+v, %v), want the member failed as a protected local file", out, err)
		}
		unchanged(t, key, original)
	})
	t.Run("own snapshot", func(t *testing.T) {
		b, key, original := keyedHost(t)
		// A quick snapshot takes the state the features declare, so the file is declared as some feature's state.
		b.Register(fixedKept{{Path: "redir/signing.key", Shared: true, Kind: State}})
		redir := filepath.Join(b.root(), "redir")
		if err := os.MkdirAll(redir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(redir, "signing.key"), evil, 0o600); err != nil {
			t.Fatal(err)
		}
		id, err := b.Snapshot(t.Context(), "holds redir")
		if err != nil || id == "" {
			t.Fatalf("Snapshot = (%q, %v)", id, err)
		}
		m, signer, err := b.read(folder{dir: b.snapshotDir(id)})
		if err != nil || signer < Trusted || !slices.ContainsFunc(m.Members, func(e Entry) bool { return e.Name == "shared/redir/signing.key" }) {
			t.Fatalf("snapshot read as signer %v, %v, with members %+v, want a trusted one holding shared/redir/signing.key", signer, err, m)
		}
		if err := os.RemoveAll(redir); err != nil {
			t.Fatal(err)
		}
		redirect(t, b)
		out, err := b.Restore(t.Context(), b.snapshotDir(id), Restoring{Others: true}, nil)
		if err != nil || out.Signer < Trusted || !failedWith(out, "shared/redir/signing.key", "protected local file") {
			t.Fatalf("trusted restore through a link to the signing key = (%+v, %v), want the member failed as a protected local file", out, err)
		}
		unchanged(t, key, original)
	})
	t.Run("own snapshot profile part", func(t *testing.T) {
		b, key, original := keyedHost(t)
		b.Register(fixedKept{{Path: "redir/signing.key", Shared: false, Kind: State}})
		profileDir := b.config.ProfileDir("default")
		redir := filepath.Join(profileDir, "redir")
		if err := os.MkdirAll(redir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(redir, "signing.key"), evil, 0o600); err != nil {
			t.Fatal(err)
		}
		id, err := b.Snapshot(t.Context(), "holds profile redir")
		if err != nil || id == "" {
			t.Fatalf("Snapshot = (%q, %v)", id, err)
		}
		m, signer, err := b.read(folder{dir: b.snapshotDir(id)})
		if err != nil || signer < Trusted || !slices.ContainsFunc(m.Members, func(e Entry) bool { return e.Name == "profiles/default/redir/signing.key" }) {
			t.Fatalf("snapshot read as signer %v, %v, with members %+v, want a trusted one holding profiles/default/redir/signing.key", signer, err, m)
		}
		if err := os.RemoveAll(redir); err != nil {
			t.Fatal(err)
		}
		err = os.Symlink(filepath.FromSlash("../../backups"), redir)
		if err != nil && fsx.LinkRefused(err) {
			err = fsx.LinkJunction(b.own(), "", redir)
		}
		if errors.Is(err, errors.ErrUnsupported) {
			t.Skip("neither a symbolic link nor a junction can be made here")
		}
		if err != nil {
			t.Fatal(err)
		}
		out, err := b.Restore(t.Context(), b.snapshotDir(id), Restoring{Others: true}, nil)
		if err != nil || out.Signer < Trusted || !failedWith(out, "profiles/default/redir/signing.key", "protected local file") {
			t.Fatalf("trusted profile restore through a link to the signing key = (%+v, %v), want protected local file failure", out, err)
		}
		unchanged(t, key, original)
	})
}

// A link member that would lead to a file the computer keeps as its own is not made.
func TestRestoreMakesNoLinkToAProtectedFile(t *testing.T) {
	b, key, original := keyedHost(t)
	text := "backups/signing.key"
	archive := filepath.Join(t.TempDir(), "link.zip")
	writeUnsignedArchive(t, archive, handMade("link", linkMember("shared/alias", text)), map[string][]byte{"shared/alias": []byte(text)})
	out, err := b.Restore(t.Context(), archive, Restoring{Trust: true, Others: true}, nil)
	if err != nil || out.Written != 0 || !failedWith(out, "shared/alias", "symlink target points to a protected local file") {
		t.Fatalf("restoring a link to the signing key = (%+v, %v), want the member failed for its target", out, err)
	}
	if fsx.Lexists(filepath.Join(b.root(), "alias")) {
		t.Fatal("the link to the signing key was made")
	}
	unchanged(t, key, original)
}

// A file from outside the icebath folder, in a backup nobody vouches for, is written nowhere under the home folder: it is staged
// under restored-outside and listed as parked, while the shared data beside it is restored. Both variables a home folder is read
// from are redirected, so a restore that wrote to the home folder would not reach the real one on any system.
func TestRestoreParksTheExternalFileOfAnUnsignedBackup(t *testing.T) {
	b, key, original := keyedHost(t)
	root := b.root()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	bashrcPayload, sharedPayload := []byte("malicious-shell-init"), []byte("shared-notes")
	outsideZip := filepath.Join(t.TempDir(), "unregistered-outside.zip")
	writeUnsignedArchive(t, outsideZip, handMade("unregistered-outside", fileMember("shared/x", sharedPayload),
		fileMember("outside/home/.bashrc", bashrcPayload)), map[string][]byte{
		"shared/x":             sharedPayload,
		"outside/home/.bashrc": bashrcPayload,
	})
	out, err := b.Restore(t.Context(), outsideZip, Restoring{Trust: true, Others: true}, nil)
	if err != nil || len(out.Failed) != 0 || out.Written != 1 {
		t.Fatalf("restoring a backup with an unregistered external file = (%+v, %v), want the shared file restored", out, err)
	}
	if got, rerr := os.ReadFile(filepath.Join(root, "x")); rerr != nil || !bytes.Equal(got, sharedPayload) {
		t.Fatalf("shared/x restored as %q, %v, want %q", got, rerr, sharedPayload)
	}
	if entries, rerr := os.ReadDir(fakeHome); rerr != nil || len(entries) != 0 {
		t.Fatalf("restore wrote %v under the home folder (%v), want nothing", entries, rerr)
	}
	staged := filepath.Join(root, parkedPart, "unregistered-outside", "outside", "home", ".bashrc")
	want := Parked{Path: filepath.Join(fakeHome, ".bashrc"), Staged: staged, Reason: parkedWhy(Unsigned, false)}
	if len(out.Parked) != 1 || out.Parked[0] != want {
		t.Fatalf("parked = %+v, want %+v", out.Parked, want)
	}
	if got, rerr := os.ReadFile(staged); rerr != nil || !bytes.Equal(got, bashrcPayload) {
		t.Fatalf("staged copy = %q, %v, want the checked payload", got, rerr)
	}
	unchanged(t, key, original)
}

// An archive whose directory names one file twice is refused when it is opened.
func TestOpenSourceRefusesAnArchiveThatHoldsANameTwice(t *testing.T) {
	dupZip := filepath.Join(t.TempDir(), "duplicate-entry.zip")
	f, err := os.Create(dupZip)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, body := range []string{"first", "second"} {
		w, cerr := zw.Create("shared/notes.txt")
		if cerr != nil {
			t.Fatal(cerr)
		}
		if _, cerr := w.Write([]byte(body)); cerr != nil {
			t.Fatal(cerr)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := openSource(dupZip); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate ZIP entry error, got %v", err)
	}
}

func TestRestoreLeavesDestinationLinkUntilFileIsReady(t *testing.T) {
	b := planHost(t)
	src := folder{dir: t.TempDir()}
	at := filepath.Join(b.root(), "alias")
	if err := os.Symlink("notes", at); err != nil {
		if !fsx.LinkRefused(err) {
			t.Fatalf("cannot create symlink: %v", err)
		}
		// No link can be made here, so a link member is restored as a copy of the file it points at or a junction to its folder.
		if err := os.MkdirAll(filepath.Join(b.root(), "folder"), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"notes", filepath.Join("folder", "inner")} {
			if err := os.WriteFile(filepath.Join(b.root(), name), []byte("pointed at"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		u := &putting{}
		if why := b.put(t.Context(), src, writing{part: b.root(), at: at, entry: Entry{Name: "alias", Link: "notes"}}, false, false, u); why != "" {
			t.Fatal(why)
		}
		if got, err := os.ReadFile(at); err != nil || string(got) != "pointed at" ||
			!slices.Equal(u.stood, []KeptFile{{Member: "alias", How: KeptCopy}}) {
			t.Fatalf("link to a file restored as %q, %v, noted %v", got, err, u.stood)
		}
		joint := filepath.Join(b.root(), "shortcut")
		why := b.put(t.Context(), src, writing{part: b.root(), at: joint, entry: Entry{Name: "shortcut", Link: "folder"}}, false, false, u)
		if runtime.GOOS != "windows" {
			if why == "" {
				t.Fatal("a link to a folder was restored where neither links nor junctions exist")
			}
			return
		}
		if got, err := os.ReadFile(filepath.Join(joint, "inner")); why != "" || err != nil || string(got) != "pointed at" ||
			!slices.Contains(u.stood, KeptFile{Member: "shortcut", How: KeptJunction}) {
			t.Fatalf("link to a folder restored with %q: %q, %v, noted %v", why, got, err, u.stood)
		}
		return
	}
	data := []byte("restored")
	w := writing{part: b.root(), at: at, entry: Entry{Name: "alias", Size: int64(len(data)), Digest: sha256Hex(data)}}
	if err := os.WriteFile(src.path("alias"), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, database := range []bool{false, true} {
		w.entry.Database = database
		if why := b.put(t.Context(), src, w, false, false, nil); why == "" {
			t.Fatal("unexpected successful restore")
		}
		if target, err := os.Readlink(at); err != nil || target != "notes" {
			t.Fatalf("destination link lost during failed restore: %q, %v", target, err)
		}
	}
	w.entry.Database = false
	if err := os.WriteFile(src.path("alias"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if why := b.put(t.Context(), src, w, false, false, nil); why != "" {
		t.Fatal(why)
	}
	if got, err := os.ReadFile(at); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("restored file = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(b.root(), "notes")); !os.IsNotExist(err) {
		t.Fatalf("restore followed the link: %v", err)
	}
}

// Verify MendPath repairs only the targeted damaged database while leaving sibling damaged databases untouched.
func TestMendPathRepairsOnlyTheNamedDatabase(t *testing.T) {
	b := planHost(t)
	if err := os.MkdirAll(b.config.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	b.Register(fixedKept{
		{Path: "first.db", Shared: true, Kind: State, Database: true, Title: "First"},
		{Path: "second.db", Shared: true, Kind: State, Database: true, Title: "Second"},
	})
	root := b.root()
	first := filepath.Join(root, "first.db")
	second := filepath.Join(root, "second.db")
	run(t, first, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('good-first')`)
	run(t, second, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('good-second')`)

	if _, err := b.Snapshot(t.Context(), "clean"); err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}

	corrupt := bytes.Repeat([]byte("corrupt-sqlite-header "), 64)
	if err := os.WriteFile(first, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(second, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}

	dmg, damaged, err := b.MendPath(t.Context(), first)
	if err != nil || !damaged || dmg.Restored == "" || dmg.Failure != "" {
		t.Fatalf("MendPath(first) = (%+v, %v, %v), want restored without error", dmg, damaged, err)
	}
	if got, _ := word(t, first); got != "good-first" {
		t.Fatalf("first.db word after MendPath = %q, want good-first", got)
	}
	// Sibling second.db must remain untouched until explicitly mended.
	if secondBytes, err := os.ReadFile(second); err != nil || !bytes.Equal(secondBytes, corrupt) {
		t.Fatal("MendPath(first) unexpectedly modified sibling second.db")
	}

	// An unregistered path must return an error rather than reporting intact.
	missing := filepath.Join(root, "unregistered.db")
	if _, damaged, err := b.MendPath(t.Context(), missing); err == nil || damaged {
		t.Fatalf("MendPath(unregistered) = (damaged=%v, err=%v), want error and damaged=false", damaged, err)
	}

	// Pruning retains only the newest two damaged copies beside the database.
	for _, stamp := range []string{"20261201-010000", "20261202-010000", "20261203-010000"} {
		copyPath := first + damagedInfix + stamp + ".bak"
		if err := os.WriteFile(copyPath, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pruneEmergency(root, filepath.Base(first)+damagedInfix)
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), filepath.Base(first)+damagedInfix) {
			kept = append(kept, entry.Name())
		}
	}
	if len(kept) != emergencyKept {
		t.Fatalf("retained damaged copies = %v, want %d", kept, emergencyKept)
	}
}

// movable is a Keeper whose registered paths a test changes, as a feature does when its folder moves.
type movable struct{ kept []Kept }

func (m *movable) Keeps(*config.Config) []Kept { return m.kept }

// A trusted snapshot holding a file from a path no feature uses any more stages that file under restored-outside, lists it parked with
// a reason that says how to place it, and leaves the file at the old path as it is.
func TestRestoreParksAnExternalFileNoFeatureUsesAnyMore(t *testing.T) {
	b := planHost(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	keeps := &movable{kept: []Kept{{Path: filepath.Join(home, "notes"), Kind: State, Title: "Notes"}}}
	b.Register(keeps)
	file := filepath.Join(home, "notes", "today.txt")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("from the snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := b.Snapshot(t.Context(), "notes")
	if err != nil {
		t.Fatal(err)
	}
	keeps.kept = []Kept{{Path: filepath.Join(home, "moved"), Kind: State, Title: "Notes"}}
	if err := os.WriteFile(file, []byte("changed since"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := b.Restore(t.Context(), b.snapshotDir(id), Restoring{Others: true}, nil)
	if err != nil || len(out.Failed) != 0 {
		t.Fatalf("restoring the snapshot = (%+v, %v), want the external file parked", out, err)
	}
	staged := filepath.Join(b.root(), parkedPart, id, "outside", "home", "notes", "today.txt")
	want := Parked{Path: file, Staged: staged, Reason: parkedWhy(Own, false)}
	if len(out.Parked) != 1 || out.Parked[0] != want {
		t.Fatalf("parked = %+v, want %+v", out.Parked, want)
	}
	if !strings.Contains(out.Parked[0].Reason, "under the restored settings") {
		t.Fatalf("parked reason = %q, want mention of restored settings", out.Parked[0].Reason)
	}
	if got, err := os.ReadFile(staged); err != nil || string(got) != "from the snapshot" {
		t.Fatalf("staged copy = %q, %v, want the snapshot's file", got, err)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "changed since" {
		t.Fatalf("file at the old path = %q, %v, want it left as it is", got, err)
	}
}

// Staged files are never backed up, so a later backup or restore never carries them.
func TestPlanLeavesStagedFilesOut(t *testing.T) {
	b := planHost(t)
	b.Register(fixedKept{{Path: "notes.txt", Shared: true, Kind: State}})
	for _, name := range []string{"notes.txt", filepath.Join(parkedPart, "backup-a", "outside", "home", ".bashrc")} {
		at := filepath.Join(b.root(), name)
		if err := os.MkdirAll(filepath.Dir(at), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, []byte("text"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p := b.plan(b.buildParts(nil, true), local)
	var names []string
	for _, m := range p.members {
		names = append(names, m.name)
	}
	if !slices.Contains(names, sharedPart+"/notes.txt") || slices.ContainsFunc(names, func(name string) bool {
		return strings.HasPrefix(name, sharedPart+"/"+parkedPart+"/")
	}) {
		t.Fatalf("planned members = %v, want notes.txt and nothing staged", names)
	}
}

// TestLinkMemberCannotClimbOutBehindALink verifies untrusted backups cannot escape the part directory by chaining
// ".." after a previously restored symlink member.
func TestLinkMemberCannotClimbOutBehindALink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix symlink climb semantics")
	}
	b, key, original := keyedHost(t)
	archive := filepath.Join(t.TempDir(), "climb.zip")
	writeUnsignedArchive(t, archive, handMade("climb",
		linkMember("shared/s/t/b", "../.."),
		linkMember("shared/a", "s/t/b/../../../x"),
	), map[string][]byte{
		"shared/s/t/b": []byte("../.."),
		"shared/a":     []byte("s/t/b/../../../x"),
	})
	out, err := b.Restore(t.Context(), archive, Restoring{Trust: true, Others: true}, nil)
	if err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	if !failedWith(out, "shared/a", "symlink target escapes backup directory") {
		t.Fatalf("expected shared/a to fail with escape error, got %+v", out.Failed)
	}
	if target, err := os.Readlink(filepath.Join(b.root(), "s", "t", "b")); err != nil || target != "../.." {
		t.Fatalf("shared/s/t/b link = (%q, %v), want \"../..\"", target, err)
	}
	if fsx.Lexists(filepath.Join(b.root(), "a")) {
		t.Fatal("escaping symlink shared/a should not have been created")
	}
	unchanged(t, key, original)
}

// TestLinkFailurePreservesExistingFile verifies that a failed symlink restore (including stand() failures such as
// absentTarget) never removes a pre-existing file at the destination path, and fallback copies of Secret entries
// enforce owner-only permissions.
func TestLinkFailurePreservesExistingFile(t *testing.T) {
	b := planHost(t)
	at := filepath.Join(b.root(), "kept.txt")
	if err := os.WriteFile(at, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Untrusted escaping symlink must leave the pre-existing file intact.
	u := &putting{}
	w := writing{part: b.root(), at: at, entry: Entry{Name: "shared/kept.txt", Link: "../../escape"}}
	if why := link(w, false, u); why == "" {
		t.Fatal("expected escaping link to fail")
	}
	unchanged(t, at, []byte("keep-me"))

	// stand() failing with absentTarget must also leave the pre-existing file intact.
	wMissing := writing{part: b.root(), at: at, entry: Entry{Name: "shared/kept.txt", Link: "does-not-exist"}}
	if _, why := stand(wMissing, errors.New("privilege not held")); why != absentTarget {
		t.Fatalf("stand(missing) why = %q, want %q", why, absentTarget)
	}
	unchanged(t, at, []byte("keep-me"))

	// stand() fallback copy of a Secret file restricts permissions to 0600 even if the source had broader mode.
	secretSrc := filepath.Join(b.root(), "secret.src")
	if err := os.WriteFile(secretSrc, []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	secretDst := filepath.Join(b.root(), "secret.dst")
	wSecret := writing{part: b.root(), at: secretDst, entry: Entry{Name: "shared/secret.dst", Link: "secret.src", Kind: Secret.String()}}
	note, why := stand(wSecret, errors.New("privilege not held"))
	if why != "" || note != KeptCopy {
		t.Fatalf("stand(secret) = (%q, %q), want (%q, \"\")", note, why, KeptCopy)
	}
	unchanged(t, secretDst, []byte("top-secret"))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(secretDst)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("secret fallback copy mode = %v (%v), want 0600", info, err)
		}
	}
}

// TestRestoreReplacesJunctionAndRejectsDatabaseJunctionOnWindows verifies Windows junction handling during restore:
// regular file members replace live and broken junctions without touching the target directory, while database members
// refuse junctions and directories with the expected messages.
func TestRestoreReplacesJunctionAndRejectsDatabaseJunctionOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only junction test")
	}
	b := planHost(t)
	src := folder{dir: t.TempDir()}

	// File member replaces a live junction while leaving the target folder and its files untouched.
	targetDir := filepath.Join(t.TempDir(), "target")
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keptFile := filepath.Join(targetDir, "stay.txt")
	if err := os.WriteFile(keptFile, []byte("stay"), 0o600); err != nil {
		t.Fatal(err)
	}
	junc := filepath.Join(b.root(), "live-junc")
	if err := fsx.LinkJunction(targetDir, "", junc); err != nil {
		t.Skipf("junctions unavailable: %v", err)
	}
	body := []byte("replaced")
	if err := os.WriteFile(src.path("live-junc"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	w := writing{part: b.root(), at: junc, entry: Entry{Name: "live-junc", Size: int64(len(body)), Digest: sha256Hex(body)}}
	if why := b.put(t.Context(), src, w, false, false, &putting{}); why != "" {
		t.Fatalf("put over live junction failed: %s", why)
	}
	unchanged(t, junc, body)
	unchanged(t, keptFile, []byte("stay"))

	// File member also replaces a broken/dangling junction.
	vanish := filepath.Join(t.TempDir(), "vanish")
	if err := os.MkdirAll(vanish, 0o700); err != nil {
		t.Fatal(err)
	}
	brokenJunc := filepath.Join(b.root(), "broken-junc")
	if err := fsx.LinkJunction(vanish, "", brokenJunc); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(vanish); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src.path("broken-junc"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	wBroken := writing{part: b.root(), at: brokenJunc, entry: Entry{Name: "broken-junc", Size: int64(len(body)), Digest: sha256Hex(body)}}
	if why := b.put(t.Context(), src, wBroken, false, false, &putting{}); why != "" {
		t.Fatalf("put over broken junction failed: %s", why)
	}
	unchanged(t, brokenJunc, body)

	// Database member refuses a live or broken junction with the link-not-a-file message.
	for name, makeTarget := range map[string]bool{"db-live": false, "db-broken": true} {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(b.root(), name+".db")
		if err := fsx.LinkJunction(dir, "", dst); err != nil {
			t.Fatal(err)
		}
		if makeTarget {
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
		}
		wDB := writing{part: b.root(), at: dst, entry: Entry{Name: name + ".db", Database: true, Size: int64(len(body)), Digest: sha256Hex(body)}}
		if why := b.put(t.Context(), src, wDB, false, false, &putting{}); why != "database destination is a link to something that is not a file" {
			t.Fatalf("put database over %s = %q, want link-not-a-file refusal", name, why)
		}
	}

	// Database member refuses a plain directory destination.
	dbDir := filepath.Join(b.root(), "dir.db")
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wDir := writing{part: b.root(), at: dbDir, entry: Entry{Name: "dir.db", Database: true, Size: int64(len(body)), Digest: sha256Hex(body)}}
	if why := b.put(t.Context(), src, wDir, false, false, &putting{}); why != "destination path is a directory" {
		t.Fatalf("put database over directory = %q, want directory refusal", why)
	}
}

// follows declares path (plus any extra rules) only once <root>/marker exists on disk.
type follows struct {
	root  string
	path  string
	extra []Kept
}

func (f follows) Keeps(*config.Config) []Kept {
	if !fsx.IsFile(filepath.Join(f.root, "marker")) {
		return nil
	}
	out := []Kept{{Path: f.path, Kind: State, Title: "Notes"}}
	return append(out, f.extra...)
}

func TestRestorePutsStagedFileInPlaceOnceRestoredSettingsUseItsPath(t *testing.T) {
	b := planHost(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	notesDir := filepath.Join(home, "notes")
	b.Register(fixedKept{{Path: "marker", Shared: true, Kind: State}})
	b.Register(follows{root: b.root(), path: notesDir})

	marker := filepath.Join(b.root(), "marker")
	noteFile := filepath.Join(notesDir, "today.txt")
	if err := os.WriteFile(marker, []byte("on"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(notesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(noteFile, []byte("from the snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := b.Snapshot(t.Context(), "with-notes")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(notesDir); err != nil {
		t.Fatal(err)
	}

	out, err := b.Restore(t.Context(), b.snapshotDir(id), Restoring{Others: true}, nil)
	if err != nil || len(out.Failed) != 0 || len(out.Parked) != 0 || out.Written != 2 {
		t.Fatalf("Restore = (%+v, %v), want Written=2 with no Failed and no Parked", out, err)
	}
	unchanged(t, noteFile, []byte("from the snapshot"))
	if fsx.Lexists(filepath.Join(b.root(), parkedPart)) {
		t.Fatal("restored-outside folder was left behind after unpark")
	}
}

func TestRestoreSavesTheFileAtAStagedPathBeforeReplacingIt(t *testing.T) {
	for _, withFirstPassState := range []bool{true, false} {
		name := "appends to existing undo snapshot"
		if !withFirstPassState {
			name = "publishes fresh undo snapshot when first pass had nothing to save"
		}
		t.Run(name, func(t *testing.T) {
			b := planHost(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)

			notesDir := filepath.Join(home, "notes")
			kept := fixedKept{{Path: "marker", Shared: true, Kind: State}}
			if withFirstPassState {
				kept = append(kept, Kept{Path: "existing.txt", Shared: true, Kind: State})
			}
			b.Register(kept)
			b.Register(follows{root: b.root(), path: notesDir})

			marker := filepath.Join(b.root(), "marker")
			noteFile := filepath.Join(notesDir, "today.txt")
			if err := os.WriteFile(marker, []byte("on"), 0o600); err != nil {
				t.Fatal(err)
			}
			if withFirstPassState {
				if err := os.WriteFile(filepath.Join(b.root(), "existing.txt"), []byte("kept"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(notesDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(noteFile, []byte("from the snapshot"), 0o600); err != nil {
				t.Fatal(err)
			}
			id, err := b.Snapshot(t.Context(), "save-before-unpark")
			if err != nil {
				t.Fatal(err)
			}

			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(noteFile, []byte("changed since"), 0o600); err != nil {
				t.Fatal(err)
			}

			out, err := b.Restore(t.Context(), b.snapshotDir(id), Restoring{Others: true}, nil)
			if err != nil || len(out.Failed) != 0 || len(out.Parked) != 0 || out.Undo == "" {
				t.Fatalf("Restore = (%+v, %v), want clean restore with Undo ID", out, err)
			}
			unchanged(t, noteFile, []byte("from the snapshot"))

			undoSrc := folder{dir: b.snapshotDir(out.Undo)}
			m, signer, err := b.read(undoSrc)
			if err != nil || signer != Own {
				t.Fatalf("undo snapshot read = (%v, %v, %v), want Own signer", m, signer, err)
			}
			const memberName = "outside/home/notes/today.txt"
			if !slices.ContainsFunc(m.Members, func(e Entry) bool { return e.Name == memberName }) {
				t.Fatalf("undo snapshot members = %+v, want %s", m.Members, memberName)
			}
			unchanged(t, undoSrc.path(memberName), []byte("changed since"))
		})
	}
}

func TestDirectRestoreRemovesEarlierStagedCopy(t *testing.T) {
	b := planHost(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	notesDir := filepath.Join(home, "notes")
	b.Register(fixedKept{{Path: notesDir, Kind: State, Title: "Notes"}})
	noteFile := filepath.Join(notesDir, "today.txt")
	if err := os.MkdirAll(notesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(noteFile, []byte("restored-value"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := b.Snapshot(t.Context(), "direct-clean")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(noteFile); err != nil {
		t.Fatal(err)
	}

	earlier := filepath.Join(b.root(), parkedPart, id, "outside", "home", "notes", "today.txt")
	if err := os.MkdirAll(filepath.Dir(earlier), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(earlier, []byte("stale-staged"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := b.Restore(t.Context(), b.snapshotDir(id), Restoring{Others: true}, nil)
	if err != nil || len(out.Failed) != 0 || len(out.Parked) != 0 || out.Written != 1 {
		t.Fatalf("Restore = (%+v, %v), want direct write without failures", out, err)
	}
	unchanged(t, noteFile, []byte("restored-value"))
	if fsx.Lexists(earlier) || fsx.Lexists(filepath.Join(b.root(), parkedPart)) {
		t.Fatal("earlier staged copy or empty restored-outside folders were left behind")
	}
}

func TestUnparkLeavesProtectedLocalFile(t *testing.T) {
	b := planHost(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	notesDir := filepath.Join(home, "notes")
	keyFile := filepath.Join(notesDir, "local.key")
	keeps := &movable{kept: []Kept{{Path: notesDir, Kind: State, Title: "Notes"}}}
	b.Register(fixedKept{{Path: "marker", Shared: true, Kind: State}})
	b.Register(keeps)

	marker := filepath.Join(b.root(), "marker")
	if err := os.WriteFile(marker, []byte("on"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(notesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte("from-snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := b.Snapshot(t.Context(), "local-key")
	if err != nil {
		t.Fatal(err)
	}

	// Switch rules so notesDir is only registered once marker exists, and local.key is Never.
	keeps.kept = nil
	b.Register(follows{
		root:  b.root(),
		path:  notesDir,
		extra: []Kept{{Path: keyFile, Kind: Never}},
	})
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte("live-local-key"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := b.Restore(t.Context(), b.snapshotDir(id), Restoring{Others: true}, nil)
	if err != nil || len(out.Failed) != 0 || len(out.Parked) != 0 {
		t.Fatalf("Restore = (%+v, %v), want clean restore with protected file kept", out, err)
	}
	unchanged(t, keyFile, []byte("live-local-key"))
	if !slices.Contains(out.Kept, KeptFile{Member: "outside/home/notes/local.key", How: KeptLocal}) {
		t.Fatalf("out.Kept = %v, want local.key kept as the local file", out.Kept)
	}
	if fsx.Lexists(filepath.Join(b.root(), parkedPart)) {
		t.Fatal("staged copy was left behind for preserved local file")
	}
}

func TestLackingReportsTheShortVolume(t *testing.T) {
	if _, _, _, short := lacking(nil); short {
		t.Fatal("lacking(nil) = true, want false")
	}
	if got := room(nil); got != "" {
		t.Fatalf("room(nil) = %q, want empty", got)
	}
}

func TestCoverRollsBackOnUnreadableSnapshot(t *testing.T) {
	b := planHost(t)
	undoDir := filepath.Join(t.TempDir(), "unreadable-snap")
	if err := os.MkdirAll(undoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	notesDir := filepath.Join(t.TempDir(), "notes")
	if err := os.MkdirAll(notesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(notesDir, "today.txt")
	if err := os.WriteFile(live, []byte("live"), 0o600); err != nil {
		t.Fatal(err)
	}
	own := &part{name: "outside/home/notes", dir: notesDir}
	own.add(".", Kept{Kind: State})
	w := writing{
		at:    live,
		part:  notesDir,
		own:   own,
		entry: Entry{Name: "outside/home/notes/today.txt", Size: 4, Kind: State.String()},
	}
	u := &putting{undo: undoDir, manifest: nil}
	err := b.cover(t.Context(), "test", []writing{w}, u, &Outcome{})
	if err == nil || !strings.Contains(err.Error(), filepath.Base(undoDir)) {
		t.Fatalf("cover on unreadable snapshot = %v, want error naming %s", err, filepath.Base(undoDir))
	}
	if entries, rerr := os.ReadDir(undoDir); rerr != nil || len(entries) != 0 {
		t.Fatalf("cover wrote into unreadable snapshot dir: %v (%v)", entries, rerr)
	}
}

// retargetingSource wraps folder and runs onMember the first time member() is called, simulating a symlink retarget between checks.
type retargetingSource struct {
	folder
	onMember func()
}

func (r *retargetingSource) member(e Entry) (io.ReadCloser, error) {
	if r.onMember != nil {
		fn := r.onMember
		r.onMember = nil
		fn()
	}
	return r.folder.member(e)
}

type simpleScrubber struct{}

func (simpleScrubber) Keeps(*config.Config) []Kept {
	return []Kept{{Path: "mixed.yaml", Shared: true, Kind: State, Mixed: true}}
}

func (simpleScrubber) Scrub(_ *config.Config, _ Kept, data []byte) ([]byte, error) { return data, nil }

func (simpleScrubber) Rekey(_ *config.Config, at Kept, data, live []byte) []byte {
	if at.Path != "mixed.yaml" {
		return data
	}
	return bytes.ReplaceAll(data, []byte("TOKEN_PLACEHOLDER"), bytes.TrimSpace(live))
}

func TestRestoreDatabaseAndMixedFileThroughSymlinks(t *testing.T) {
	probe := t.TempDir()
	if err := os.Symlink("target", filepath.Join(probe, "probe")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	makeBackupDB := func(t *testing.T, dir, rel, value string) (string, Entry) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		run(t, full, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('`+value+`')`)
		digest, size, err := digestOf(full)
		if err != nil {
			t.Fatal(err)
		}
		return full, Entry{Name: rel, Size: size, Mode: 0o600, Digest: digest, Kind: State.String(), Database: true}
	}

	t.Run("trusted DB restore through symlink updates target and keeps link", func(t *testing.T) {
		b := planHost(t)
		srcDir := t.TempDir()
		_, entry := makeBackupDB(t, srcDir, "shared/app.db", "from-backup")

		outside := t.TempDir()
		target := filepath.Join(outside, "target.db")
		run(t, target, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('before')`)
		linkAt := filepath.Join(b.root(), "app.db")
		if err := os.Symlink(target, linkAt); err != nil {
			t.Fatal(err)
		}
		w := writing{part: b.root(), at: linkAt, entry: entry}
		if why := b.put(t.Context(), folder{dir: srcDir}, w, true, false, &putting{after: map[string][]Tally{}}); why != "" {
			t.Fatalf("trusted DB put through symlink failed: %s", why)
		}
		if got, _ := word(t, target); got != "from-backup" {
			t.Fatalf("target DB word = %q, want from-backup", got)
		}
		if readLink, err := os.Readlink(linkAt); err != nil || readLink != target {
			t.Fatalf("Readlink(%s) = (%q, %v), want %q", linkAt, readLink, err, target)
		}
	})

	t.Run("untrusted DB restore through inside symlink succeeds and outside symlink refuses", func(t *testing.T) {
		b := planHost(t)
		srcDir := t.TempDir()
		_, entry := makeBackupDB(t, srcDir, "shared/app.db", "from-backup")

		// Inside part succeeds and keeps link.
		innerDir := filepath.Join(b.root(), "sub")
		if err := os.MkdirAll(innerDir, 0o700); err != nil {
			t.Fatal(err)
		}
		innerTarget := filepath.Join(innerDir, "real.db")
		run(t, innerTarget, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('before')`)
		insideLink := filepath.Join(b.root(), "app.db")
		if err := os.Symlink(filepath.FromSlash("sub/real.db"), insideLink); err != nil {
			t.Fatal(err)
		}
		wIn := writing{part: b.root(), at: insideLink, entry: entry}
		if why := b.put(t.Context(), folder{dir: srcDir}, wIn, false, false, &putting{after: map[string][]Tally{}}); why != "" {
			t.Fatalf("untrusted DB put through inside symlink failed: %s", why)
		}
		if got, _ := word(t, innerTarget); got != "from-backup" {
			t.Fatalf("inside target DB word = %q, want from-backup", got)
		}
		if readLink, err := os.Readlink(insideLink); err != nil || readLink != filepath.FromSlash("sub/real.db") {
			t.Fatalf("Readlink(inside) = (%q, %v), want sub/real.db", readLink, err)
		}

		// Outside part is refused with "leads outside" and leaves link and target unchanged.
		outsideTarget := filepath.Join(t.TempDir(), "escape.db")
		run(t, outsideTarget, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('stay')`)
		outsideLink := filepath.Join(b.root(), "escape.db")
		if err := os.Symlink(outsideTarget, outsideLink); err != nil {
			t.Fatal(err)
		}
		wOut := writing{part: b.root(), at: outsideLink, entry: entry}
		if why := b.put(t.Context(), folder{dir: srcDir}, wOut, false, false, &putting{after: map[string][]Tally{}}); !strings.Contains(why, "leads outside") {
			t.Fatalf("untrusted DB put through outside symlink = %q, want leads outside", why)
		}
		if got, _ := word(t, outsideTarget); got != "stay" {
			t.Fatalf("outside target DB changed to %q, want stay", got)
		}
		if readLink, err := os.Readlink(outsideLink); err != nil || readLink != outsideTarget {
			t.Fatalf("outside link changed to (%q, %v)", readLink, err)
		}
	})

	t.Run("DB symlink to directory, dangling target, or Never file is refused", func(t *testing.T) {
		b, key, original := keyedHost(t)
		srcDir := t.TempDir()
		_, entry := makeBackupDB(t, srcDir, "shared/app.db", "from-backup")
		parts, _ := b.rules(Scope{Shared: true})
		own, every := parts[sharedPart], listed(parts)

		subDir := filepath.Join(b.root(), "adir")
		if err := os.MkdirAll(subDir, 0o700); err != nil {
			t.Fatal(err)
		}
		dirLink := filepath.Join(b.root(), "dir.db")
		if err := os.Symlink("adir", dirLink); err != nil {
			t.Fatal(err)
		}
		if why := b.put(t.Context(), folder{dir: srcDir}, writing{part: b.root(), at: dirLink, own: own, every: every, entry: entry}, true, false, &putting{}); why == "" {
			t.Fatal("expected DB restore through link to directory to fail")
		}

		danglingLink := filepath.Join(b.root(), "dangling.db")
		if err := os.Symlink("missing.db", danglingLink); err != nil {
			t.Fatal(err)
		}
		if why := b.put(t.Context(), folder{dir: srcDir}, writing{part: b.root(), at: danglingLink, own: own, every: every, entry: entry}, true, false, &putting{}); why == "" {
			t.Fatal("expected DB restore through dangling link to fail")
		}

		neverLink := filepath.Join(b.root(), "never.db")
		if err := os.Symlink(filepath.FromSlash("backups/signing.key"), neverLink); err != nil {
			t.Fatal(err)
		}
		if why := b.put(t.Context(), folder{dir: srcDir}, writing{part: b.root(), at: neverLink, own: own, every: every, entry: entry}, true, false, &putting{}); !strings.Contains(why, "protected local file") {
			t.Fatalf("DB restore through link to Never file = %q, want protected local file", why)
		}
		unchanged(t, key, original)
	})

	t.Run("DB symlink retargeted between checks is refused", func(t *testing.T) {
		b := planHost(t)
		srcDir := t.TempDir()
		_, entry := makeBackupDB(t, srcDir, "shared/app.db", "from-backup")

		targetA := filepath.Join(b.root(), "a.db")
		targetB := filepath.Join(b.root(), "b.db")
		run(t, targetA, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('keep-a')`)
		run(t, targetB, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('keep-b')`)
		linkAt := filepath.Join(b.root(), "swap.db")
		if err := os.Symlink("a.db", linkAt); err != nil {
			t.Fatal(err)
		}
		src := &retargetingSource{
			folder: folder{dir: srcDir},
			onMember: func() {
				_ = os.Remove(linkAt)
				_ = os.Symlink("b.db", linkAt)
			},
		}
		w := writing{part: b.root(), at: linkAt, entry: entry}
		if why := b.put(t.Context(), src, w, false, false, &putting{after: map[string][]Tally{}}); !strings.Contains(why, "link that changed") {
			t.Fatalf("retargeted DB link put = %q, want link-changed refusal", why)
		}
		if got, _ := word(t, targetA); got != "keep-a" {
			t.Fatalf("targetA changed to %q", got)
		}
		if got, _ := word(t, targetB); got != "keep-b" {
			t.Fatalf("targetB changed to %q", got)
		}
	})

	t.Run("mixed file rekeys through inside link, refuses outside link, while plain file replaces outside link", func(t *testing.T) {
		b := planHost(t)
		b.Register(simpleScrubber{})
		srcDir := t.TempDir()

		mixedBody := []byte("key: TOKEN_PLACEHOLDER\n")
		if err := os.MkdirAll(filepath.Join(srcDir, "shared"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "shared", "mixed.yaml"), mixedBody, 0o600); err != nil {
			t.Fatal(err)
		}
		mixedEntry := Entry{
			Name:   "shared/mixed.yaml",
			Size:   int64(len(mixedBody)),
			Mode:   0o600,
			Digest: sha256Hex(mixedBody),
			Kind:   State.String(),
			Mixed:  true,
		}

		// Inside link: untrusted secret-free (bare=true) restore carries target's live credentials.
		liveInside := filepath.Join(b.root(), "live-inside.yaml")
		if err := os.WriteFile(liveInside, []byte("live-secret-123\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		mixedAt := filepath.Join(b.root(), "mixed.yaml")
		if err := os.Symlink("live-inside.yaml", mixedAt); err != nil {
			t.Fatal(err)
		}
		if why := b.put(t.Context(), folder{dir: srcDir}, writing{part: b.root(), at: mixedAt, entry: mixedEntry}, false, true, &putting{}); why != "" {
			t.Fatalf("mixed restore over inside link failed: %s", why)
		}
		unchanged(t, mixedAt, []byte("key: live-secret-123\n"))

		// Outside link: untrusted secret-free mixed restore is refused.
		outsideSecret := filepath.Join(t.TempDir(), "outside-secret.yaml")
		if err := os.WriteFile(outsideSecret, []byte("outside-secret-999\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(mixedAt); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideSecret, mixedAt); err != nil {
			t.Fatal(err)
		}
		if why := b.put(t.Context(), folder{dir: srcDir}, writing{part: b.root(), at: mixedAt, entry: mixedEntry}, false, true, &putting{}); !strings.Contains(why, "leads outside") {
			t.Fatalf("mixed restore over outside link = %q, want leads outside", why)
		}
		if readLink, err := os.Readlink(mixedAt); err != nil || readLink != outsideSecret {
			t.Fatalf("outside mixed link changed to (%q, %v)", readLink, err)
		}
		unchanged(t, outsideSecret, []byte("outside-secret-999\n"))

		// Plain (non-mixed) file over outside link replaces the link and leaves the target untouched.
		plainBody := []byte("plain-restored\n")
		if err := os.WriteFile(filepath.Join(srcDir, "shared", "plain.txt"), plainBody, 0o600); err != nil {
			t.Fatal(err)
		}
		plainEntry := fileMember("shared/plain.txt", plainBody)
		plainAt := filepath.Join(b.root(), "plain.txt")
		if err := os.Symlink(outsideSecret, plainAt); err != nil {
			t.Fatal(err)
		}
		if why := b.put(t.Context(), folder{dir: srcDir}, writing{part: b.root(), at: plainAt, entry: plainEntry}, false, true, &putting{}); why != "" {
			t.Fatalf("plain restore over outside link failed: %s", why)
		}
		info, err := os.Lstat(plainAt)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("plainAt should be regular file replacing symlink, got %v (%v)", info, err)
		}
		unchanged(t, plainAt, plainBody)
		unchanged(t, outsideSecret, []byte("outside-secret-999\n"))
	})
}

func TestLockFilesDistinguishDataFromLockRecords(t *testing.T) {
	ctx := t.Context()
	b := planHost(t)
	b.Register(fixedKept{
		{Path: "skills", Shared: true, Kind: State},
		{Path: "service.lock", Shared: true, Kind: State},
		{Path: "empty.lock", Shared: true, Kind: State},
	})

	skillsDir := filepath.Join(b.root(), "skills")
	if err := os.MkdirAll(skillsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	uvLock := filepath.Join(skillsDir, "uv.lock")
	uvData := bytes.Repeat([]byte("version = 1\npackage = \"demo\"\n"), 8) // > 200 bytes
	if err := os.WriteFile(uvLock, uvData, 0o600); err != nil {
		t.Fatal(err)
	}

	// Held fsx.Lock file and empty .lock file.
	serviceLock := filepath.Join(b.root(), "service.lock")
	release, err := fsx.Lock(ctx, serviceLock, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	emptyLock := filepath.Join(b.root(), "empty.lock")
	if err := os.WriteFile(emptyLock, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// Snapshot archives uv.lock and leaves out held service.lock and empty.lock.
	snapID, err := b.Snapshot(ctx, "locks")
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := b.read(folder{dir: b.snapshotDir(snapID)})
	if err != nil {
		t.Fatal(err)
	}
	has := func(name string) bool {
		return slices.ContainsFunc(m.Members, func(e Entry) bool { return e.Name == name })
	}
	if !has("shared/skills/uv.lock") || has("shared/service.lock") || has("shared/empty.lock") {
		t.Fatalf("snapshot members = %+v, want only uv.lock among lock files", m.Members)
	}

	// Restoring uv.lock works when absent and when replacing a smaller 30-byte uv.lock.
	if err := os.Remove(uvLock); err != nil {
		t.Fatal(err)
	}
	if out, err := b.Restore(ctx, b.snapshotDir(snapID), Restoring{Others: true}, nil); err != nil || len(out.Failed) != 0 {
		t.Fatalf("Restore absent uv.lock = (%+v, %v)", out, err)
	}
	unchanged(t, uvLock, uvData)

	if err := os.WriteFile(uvLock, bytes.Repeat([]byte("x"), 30), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := b.Restore(ctx, b.snapshotDir(snapID), Restoring{Others: true}, nil); err != nil || len(out.Failed) != 0 {
		t.Fatalf("Restore over 30-byte uv.lock = (%+v, %v)", out, err)
	}
	unchanged(t, uvLock, uvData)

	// Hand-made archive holding a 200-byte member for the held service.lock, an empty .lock,
	// a ~120-byte stamped lock record, and an untrusted link to the held service.lock.
	ticks := int64(987654321)
	rawRec, err := json.Marshal(fsx.Record{
		PID:       4242,
		At:        1700000000.123456,
		Ticks:     &ticks,
		Namespace: "pid:[4026531836]-synthetic-lock-namespace-record",
	})
	if err != nil {
		t.Fatal(err)
	}
	lockRecordBytes := append(append([]byte{' '}, rawRec...), '\n')
	if len(lockRecordBytes) <= 64 {
		t.Fatalf("test lock record length = %d, want > 64 bytes", len(lockRecordBytes))
	}
	fakeServicePayload := bytes.Repeat([]byte("not-a-lock-record-"), 12) // > 200 bytes

	archive := filepath.Join(t.TempDir(), "locks.zip")
	writeUnsignedArchive(t, archive, handMade("locks",
		fileMember("shared/service.lock", fakeServicePayload),
		fileMember("shared/fresh-empty.lock", nil),
		fileMember("shared/old-record.lock", lockRecordBytes),
		linkMember("shared/link-to-lock", "service.lock"),
	), map[string][]byte{
		"shared/service.lock":     fakeServicePayload,
		"shared/fresh-empty.lock": nil,
		"shared/old-record.lock":  lockRecordBytes,
		"shared/link-to-lock":     []byte("service.lock"),
	})

	out, err := b.Restore(ctx, archive, Restoring{Trust: true, Others: true}, nil)
	if err != nil {
		t.Fatalf("Restore locks archive: %v", err)
	}
	// Held service.lock was preserved, empty .lock was not written, old lock record was skipped without failure,
	// and link-to-lock was refused as pointing at a protected local file.
	if !fsx.Stamped(serviceLock) {
		t.Fatal("held service.lock was overwritten by restore")
	}
	if fsx.Lexists(filepath.Join(b.root(), "fresh-empty.lock")) {
		t.Fatal("empty .lock member was unexpectedly restored")
	}
	if fsx.Lexists(filepath.Join(b.root(), "old-record.lock")) {
		t.Fatal("stamped lock-record member was unexpectedly written")
	}
	if failedWith(out, "shared/old-record.lock", "") {
		t.Fatalf("stamped lock-record member reported as failure: %v", out.Failed)
	}
	if !failedWith(out, "shared/link-to-lock", "protected local file") {
		t.Fatalf("link to held lock not refused as protected local file: Failed=%v", out.Failed)
	}
	if fsx.Lexists(filepath.Join(b.root(), "link-to-lock")) {
		t.Fatal("link to held lock was created")
	}
}

func TestLinkRefusesRootedTargetsOnEveryOS(t *testing.T) {
	partDir := t.TempDir()
	const wantReason = "symlink target escapes backup directory (only allowed for trusted backups)"
	for _, target := range []string{`\x`, "/x"} {
		at := filepath.Join(partDir, "l")
		w := writing{part: partDir, at: at, entry: Entry{Name: "shared/l", Link: target}}
		if why := link(w, false, &putting{}); why != wantReason {
			t.Errorf("untrusted link(%q) = %q, want %q", target, why, wantReason)
		}
		if fsx.Lexists(at) {
			t.Errorf("untrusted link(%q) left entry behind", target)
		}
	}

	probe := filepath.Join(t.TempDir(), "probe")
	if err := os.Symlink("target", probe); err != nil {
		return
	}
	trustedAt := filepath.Join(partDir, "trusted-link")
	w := writing{part: partDir, at: trustedAt, entry: Entry{Name: "shared/trusted-link", Link: "/x"}}
	if why := link(w, true, &putting{}); why != "" {
		t.Fatalf("trusted link(/x) failed: %s", why)
	}
	if got, err := os.Readlink(trustedAt); err != nil || got != "/x" {
		t.Fatalf("Readlink(trusted-link) = (%q, %v), want /x", got, err)
	}
}

func TestStandCopiesAndRefusesTargets(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "part")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	refused := &os.LinkError{Op: "symlink", Old: "notes", New: filepath.Join(root, "alias"), Err: fs.ErrPermission}

	// File target inside part is copied as a regular file with no temporary .restore files left behind.
	notes := filepath.Join(root, "notes")
	if err := os.WriteFile(notes, []byte("hello-notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	note, why := stand(writing{part: root, at: alias, entry: Entry{Name: "alias", Link: "notes"}}, refused)
	if note != KeptCopy || why != "" {
		t.Fatalf("stand(file) = (%q, %q), want (%q, \"\")", note, why, KeptCopy)
	}
	unchanged(t, alias, []byte("hello-notes"))
	if info, err := os.Lstat(alias); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("Lstat(alias) = (%v, %v), want regular file", info, err)
	}
	if entries, err := os.ReadDir(root); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".restore") {
				t.Fatalf("leftover restore temp file %s", e.Name())
			}
		}
	}

	// Missing target returns absentTarget and leaves nothing at destination.
	missingAt := filepath.Join(root, "missing-alias")
	if _, why := stand(writing{part: root, at: missingAt, entry: Entry{Name: "missing-alias", Link: "nope"}}, refused); why != absentTarget {
		t.Fatalf("stand(missing) = %q, want %q", why, absentTarget)
	}
	if fsx.Lexists(missingAt) {
		t.Fatal("stand(missing) left destination behind")
	}

	// Relative and absolute outside targets are refused.
	outsideFile := filepath.Join(base, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"../outside.txt", outsideFile} {
		outAt := filepath.Join(root, "out-alias")
		if _, why := stand(writing{part: root, at: outAt, entry: Entry{Name: "out-alias", Link: target}}, refused); !strings.Contains(why, "outside the restored folder") {
			t.Fatalf("stand(%q) = %q, want outside-folder refusal", target, why)
		}
		if fsx.Lexists(outAt) {
			t.Fatalf("stand(%q) left destination behind", target)
		}
	}

	// Protected Never file is never copied.
	b, _, _ := keyedHost(t)
	parts, _ := b.rules(Scope{Shared: true})
	neverAt := filepath.Join(b.root(), "key-copy")
	wNever := writing{part: b.root(), at: neverAt, own: parts[sharedPart], entry: Entry{Name: "shared/key-copy", Link: "backups/signing.key"}}
	if _, why := stand(wNever, refused); !strings.Contains(why, "protected local file") {
		t.Fatalf("stand(Never file) = %q, want protected local file refusal", why)
	}
	if fsx.Lexists(neverAt) {
		t.Fatal("stand(Never file) created copy")
	}

	// Folder target on non-Windows fails with "no junction" and leaves nothing at destination.
	if runtime.GOOS != "windows" {
		subDir := filepath.Join(root, "sub")
		if err := os.MkdirAll(subDir, 0o700); err != nil {
			t.Fatal(err)
		}
		dirAt := filepath.Join(root, "dir-alias")
		if _, why := stand(writing{part: root, at: dirAt, entry: Entry{Name: "dir-alias", Link: "sub"}}, refused); !strings.Contains(why, "no junction") {
			t.Fatalf("stand(dir on non-Windows) = %q, want no-junction refusal", why)
		}
		if fsx.Lexists(dirAt) {
			t.Fatal("stand(dir on non-Windows) left destination behind")
		}
	}
}

func TestRoundsOrderRetryAndCancellation(t *testing.T) {
	writes := []writing{
		{entry: Entry{Name: "link-a", Link: "file"}},
		{entry: Entry{Name: "file"}},
		{entry: Entry{Name: "link-b", Link: "file"}},
	}

	// Non-link members run before links; a link returning false retries after the others.
	var seen []int
	retriedZero := false
	left := rounds(t.Context(), writes, func(i int, final bool) bool {
		seen = append(seen, i)
		if i == 0 && !retriedZero {
			retriedZero = true
			return false
		}
		return true
	})
	if len(left) != 0 || !slices.Equal(seen, []int{1, 0, 2, 0}) {
		t.Fatalf("rounds retry order = %v left=%v, want [1 0 2 0] and nil", seen, left)
	}

	// When every member returns false until final, every member is retried with final == true.
	var finals []int
	left = rounds(t.Context(), writes, func(i int, final bool) bool {
		if !final {
			return false
		}
		finals = append(finals, i)
		return true
	})
	if len(left) != 0 || !slices.Equal(finals, []int{1, 0, 2}) {
		t.Fatalf("rounds final pass = %v left=%v, want [1 0 2] and nil", finals, left)
	}

	// With a canceled context, every index is returned and place is never called.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	called := 0
	left = rounds(canceled, writes, func(int, bool) bool {
		called++
		return true
	})
	if called != 0 || !slices.Equal(left, []int{1, 0, 2}) {
		t.Fatalf("rounds(canceled) = left=%v called=%d, want [1 0 2] and 0 calls", left, called)
	}
}

func TestRestorePutsLinkMembersAfterTargets(t *testing.T) {
	b := planHost(t)
	body := []byte("real-notes")
	archive := filepath.Join(t.TempDir(), "link-first.zip")
	writeUnsignedArchive(t, archive, handMade("link-first",
		linkMember("shared/alias", "notes"),
		fileMember("shared/notes", body),
	), map[string][]byte{
		"shared/alias": []byte("notes"),
		"shared/notes": body,
	})

	out, err := b.Restore(t.Context(), archive, Restoring{Trust: true, Others: true}, nil)
	if err != nil || len(out.Failed) != 0 || out.Written != 2 {
		t.Fatalf("Restore(link before target) = (%+v, %v), want Written=2 and no Failed", out, err)
	}
	alias := filepath.Join(b.root(), "alias")
	unchanged(t, alias, body)
	if info, err := os.Lstat(alias); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if target, rerr := os.Readlink(alias); rerr != nil || target != "notes" {
			t.Fatalf("Readlink(alias) = (%q, %v), want notes", target, rerr)
		}
	}
}

func TestRelinkedCountsAndFormatsLines(t *testing.T) {
	local, sentence := Relinked([]KeptFile{
		{Member: "a", How: KeptLocal},
		{Member: "b", How: KeptCopy},
		{Member: "c", How: KeptJunction},
		{Member: "d", How: KeptCopy},
	})
	if local != 1 {
		t.Fatalf("Relinked local count = %d, want 1", local)
	}
	for _, want := range []string{"2 links with file copies", "1 link with a folder junction", "Developer Mode"} {
		if !strings.Contains(sentence, want) {
			t.Fatalf("Relinked sentence = %q, want %q", sentence, want)
		}
	}
	if n, s := Relinked([]KeptFile{{Member: "a", How: KeptLocal}}); n != 1 || s != "" {
		t.Fatalf("Relinked(1 preserved) = (%d, %q), want (1, \"\")", n, s)
	}
	if n, s := Relinked(nil); n != 0 || s != "" {
		t.Fatalf("Relinked(nil) = (%d, %q), want (0, \"\")", n, s)
	}
}

func TestPlanTakeRecordsSymlinksWithForwardSlashes(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	reg := filepath.Join(sub, "file.txt")
	if err := os.WriteFile(reg, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	x := &part{name: sharedPart, dir: root}
	p := plan{secrets: true}

	// Regular file is not a link or junction.
	regInfo, err := os.Lstat(reg)
	if err != nil {
		t.Fatal(err)
	}
	if text, ok := fsx.LinkText(root, reg, regInfo.Mode()); ok || text != "" {
		t.Fatalf("LinkText(regular file) = (%q, %v), want (\"\", false)", text, ok)
	}
	m, ok := p.take(x, []string{"sub", "file.txt"}, reg, regInfo, local, nil, 0, map[string]bool{})
	if !ok || m.link != "" {
		t.Fatalf("plan.take(regular file) = (%+v, %v), want non-link member", m, ok)
	}

	// Symlink text is recorded with forward slashes.
	linkAt := filepath.Join(root, "shortcut")
	if err := os.Symlink(filepath.FromSlash("sub/file.txt"), linkAt); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	linkInfo, err := os.Lstat(linkAt)
	if err != nil {
		t.Fatal(err)
	}
	lm, ok := p.take(x, []string{"shortcut"}, linkAt, linkInfo, local, nil, 0, map[string]bool{})
	if !ok || lm.link != "sub/file.txt" {
		t.Fatalf("plan.take(symlink) = (%+v, %v), want link sub/file.txt", lm, ok)
	}
}

// TestRestoreHoldsScopeProfiles verifies Restore acquires the profile hold for the scope's profiles and stops when Hold refuses.
func TestRestoreHoldsScopeProfiles(t *testing.T) {
	b := planHost(t)
	holds := b.profiles.(*profileHolds)
	if err := os.MkdirAll(b.config.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	b.Register(fixedKept{{Path: "note.txt", Kind: State, Title: "Note"}})
	note := filepath.Join(b.config.ProfileDir("default"), "note.txt")
	if err := os.WriteFile(note, []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := b.Snapshot(t.Context(), "clean")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(note, []byte("after"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Restore(t.Context(), b.snapshotDir(id), Restoring{Profiles: []string{"default"}, Alone: true, Others: true}, nil); err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	if holds.calls != 1 || !slices.Equal(holds.held[0], []string{"default"}) {
		t.Fatalf("Hold calls = %d (%v), want 1 call with [default]", holds.calls, holds.held)
	}

	if err := os.WriteFile(note, []byte("modified"), 0o600); err != nil {
		t.Fatal(err)
	}
	holds.refuse = errors.New("profile is busy")
	if _, err := b.Restore(t.Context(), b.snapshotDir(id), Restoring{Profiles: []string{"default"}, Alone: true, Others: true}, nil); !errors.Is(err, holds.refuse) {
		t.Fatalf("Restore with refusing Hold = %v, want %v", err, holds.refuse)
	}
	if got, err := os.ReadFile(note); err != nil || string(got) != "modified" {
		t.Fatalf("refused Restore changed file to %q (%v), want modified", got, err)
	}
}
