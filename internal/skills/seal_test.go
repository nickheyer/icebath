package skills

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// fileText returns the content of path, failing the test when it cannot be read.
func fileText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// putText writes text to path, creating its folder.
func putText(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// keptCopies returns every file under the restore backups of s with its content.
func keptCopies(t *testing.T, s *Scope) map[string]string {
	t.Helper()
	out := map[string]string{}
	filepath.WalkDir(filepath.Join(s.Dir(), restoreFolder), func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			out[path] = fileText(t, path)
		}
		return nil
	})
	return out
}

// lockedNow reports whether the lock record of s locks name.
func lockedNow(t *testing.T, s *Scope, name string) bool {
	t.Helper()
	locked, err := s.IsLocked(name)
	if err != nil {
		t.Fatal(err)
	}
	return locked
}

// Verify a check inside a call's window sets back every change to a locked skill and to the lock record: a rewritten file, a removed file,
// an added file and folder, a new hard link and a record that lost its lock, keeping each version it found in the restore backups, while
// an unlocked skill keeps its change.
func TestSealSetsBackWhatACallChanged(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	locked := filepath.Join(s.Dir(), "ops", "locked-skill")
	free := filepath.Join(s.Dir(), "ops", "free-skill", "SKILL.md")
	skillMD, head := filepath.Join(locked, "SKILL.md"), filepath.Join(locked, "references", "head.md")
	original, headText := fileText(t, skillMD), fileText(t, head)
	seal := s.Seal()
	if seal == nil {
		t.Fatal("a profile with a locked skill has no seal")
	}
	putText(t, skillMD, "replaced by the agent\n")
	if err := os.Remove(head); err != nil {
		t.Fatal(err)
	}
	putText(t, filepath.Join(locked, "notes.md"), "planted\n")
	putText(t, filepath.Join(locked, "extra", "run.sh"), "echo planted\n")
	putText(t, free, "the agent may change this\n")
	putText(t, s.usageFile(), "{}")
	report := seal.check(ctx, false)
	if got := fileText(t, skillMD); got != original {
		t.Errorf("SKILL.md holds %q after the check, want %q", got, original)
	}
	if got := fileText(t, head); got != headText {
		t.Errorf("the removed file holds %q after the check, want %q", got, headText)
	}
	for _, planted := range []string{filepath.Join(locked, "notes.md"), filepath.Join(locked, "extra")} {
		if _, err := os.Lstat(planted); !os.IsNotExist(err) {
			t.Errorf("%s is still in the locked skill: %v", planted, err)
		}
	}
	if got := fileText(t, free); got != "the agent may change this\n" {
		t.Errorf("the unlocked skill holds %q, want the agent's change", got)
	}
	if !lockedNow(t, s, "locked-skill") {
		t.Error("the lock record lost its lock")
	}
	kept := keptCopies(t, s)
	for _, want := range []string{"replaced by the agent\n", "planted\n", "echo planted\n", "{}"} {
		if !slices.Contains(slices.Collect(maps.Values(kept)), want) {
			t.Errorf("no copy in the restore backups holds %q: %v", want, kept)
		}
	}
	for path := range kept {
		rel, _ := filepath.Rel(filepath.Join(s.Dir(), restoreFolder), path)
		if !strings.HasPrefix(rel, keptPrefix+"locked-skill-") && !strings.HasPrefix(rel, keptPrefix+"record-") {
			t.Errorf("kept copy %s is not in a folder named for its locked skill or the record", path)
		}
	}
	if len(report.Back) == 0 || len(report.Stuck) != 0 {
		t.Errorf("the check reported %+v", report)
	}
	if text := report.toModel(); !strings.Contains(text, "restored it") || !strings.Contains(text, fsx.Resolved(skillMD)) {
		t.Errorf("the model is told %q", text)
	}
	if again := seal.check(ctx, false); !again.empty() {
		t.Errorf("a second check found %+v after everything was set back", again)
	}
	linked := filepath.Join(t.TempDir(), "outside.md")
	if err := os.Link(skillMD, linked); err == nil {
		seal.check(ctx, false)
		putText(t, linked, "written through the link\n")
		if got := fileText(t, skillMD); got != original {
			t.Errorf("a write through a hard link made before the check reached SKILL.md: %q", got)
		}
	}
}

// Verify a check never overwrites a copy an earlier check kept, and that a kept copy is sealed in its turn, so removing it puts it back.
func TestSealNeverOverwritesAKeptCopy(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	skillMD := filepath.Join(s.Dir(), "ops", "locked-skill", "SKILL.md")
	seal := s.Seal()
	putText(t, skillMD, "first\n")
	seal.check(ctx, false)
	putText(t, skillMD, "second\n")
	seal.check(ctx, false)
	kept := keptCopies(t, s)
	var first string
	for path, text := range kept {
		if text == "first\n" {
			first = path
		}
	}
	if first == "" || !slices.Contains(slices.Collect(maps.Values(kept)), "second\n") {
		t.Fatalf("the restore backups hold %v, want both versions", kept)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	seal.check(ctx, false)
	if got := fileText(t, first); got != "first\n" {
		t.Errorf("a removed kept copy holds %q after the check, want it back", got)
	}
}

// Verify a check between calls takes what the user changed in their locked skill and keeps the earlier version, but still gives the lock
// record back a lock it lost, since only icebath changes locks.
func TestSealTakesTheUsersEditsBetweenCalls(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	skillMD := filepath.Join(s.Dir(), "ops", "locked-skill", "SKILL.md")
	original := fileText(t, skillMD)
	seal := s.Seal()
	putText(t, skillMD, "edited by the user\n")
	putText(t, filepath.Join(s.Dir(), "ops", "locked-skill", "references", "new.md"), "added by the user\n")
	report := seal.check(ctx, true)
	if got := fileText(t, skillMD); got != "edited by the user\n" {
		t.Errorf("the user's edit became %q", got)
	}
	if len(report.Taken) < 2 || len(report.Back) != 0 {
		t.Errorf("the check between calls reported %+v", report)
	}
	if !slices.Contains(slices.Collect(maps.Values(keptCopies(t, s))), original) {
		t.Error("the earlier version of the edited file is not kept")
	}
	if again := seal.check(ctx, false); !again.empty() {
		t.Errorf("a check inside a window set back the user's taken edit: %+v", again)
	}
	putText(t, s.usageFile(), `{"locked-skill": {"locked": false}}`)
	seal.check(ctx, true)
	if !lockedNow(t, s, "locked-skill") {
		t.Error("a lock removed between calls without icebath stayed removed")
	}
}

// Verify a change whose content the seal could not keep is left as it is and reported, never replaced by nothing.
func TestSealReportsWhatItCannotSetBack(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	skillMD := filepath.Join(s.Dir(), "ops", "locked-skill", "SKILL.md")
	seal := s.Seal()
	// As for a file past the cap: the seal holds its digest and no content.
	e := seal.entries[fsx.Resolved(skillMD)]
	seal.kept -= int64(len(e.data))
	e.data, e.whole = nil, false
	putText(t, skillMD, "too big to keep\n")
	report := seal.check(ctx, false)
	if len(report.Stuck) != 1 || report.Stuck[0].Path != fsx.Resolved(skillMD) {
		t.Fatalf("the check reported %+v", report)
	}
	if got := fileText(t, skillMD); got != "too big to keep\n" {
		t.Errorf("a change that cannot be set back became %q", got)
	}
	if text := report.toModel(); !strings.Contains(text, "could not be restored") {
		t.Errorf("the model is told %q", text)
	}
}

// runningJobs is a set of sessions with background work running.
type runningJobs map[string]bool

func (j runningJobs) Running(sessions ...string) bool {
	return slices.ContainsFunc(sessions, func(session string) bool { return j[session] })
}

// sealedBy builds a sealer over the scope's registry, as the terminal plugin registers it, and collects the notices it tells the user.
func sealedBy(t *testing.T, s *Scope, running runningJobs) (*Sealer, *[]string) {
	t.Helper()
	notices := &[]string{}
	s.registry.shared().tell = func(_, text string) { *notices = append(*notices, text) }
	sealer := NewSealer(s.registry, running)
	s.registry.Register(sealer)
	return sealer, notices
}

// sealedCall runs one tool call through the sealer as the registry runs it: the wrapper around it, Starting once it is cleared, then act.
func sealedCall(sealer *Sealer, s *Scope, session string, act func()) (string, *tools.Call) {
	c := &tools.Call{Name: "tool-a", SessionID: session, Env: &tools.Env{Config: s.Config, Cwd: s.Home()}}
	result := sealer.Wrap(context.Background(), tools.Def{Name: "tool-a", Effect: tools.Mutates}, c,
		func(ctx context.Context, _ map[string]any) string {
			sealer.Starting(ctx, c)
			act()
			return `{"exit_code": 0}`
		})
	return result, c
}

// Verify the sealer sets back what a call changed in a locked skill when it returns, telling the model in the result's warning and the
// user in a notice, leaves read-only calls alone, and does no work when nothing is locked.
func TestSealerSetsBackAroundACall(t *testing.T) {
	s := lockedSkills(t)
	sealer, notices := sealedBy(t, s, runningJobs{})
	skillMD := filepath.Join(s.Dir(), "ops", "locked-skill", "SKILL.md")
	original := fileText(t, skillMD)
	result, _ := sealedCall(sealer, s, "session-a", func() { putText(t, skillMD, "changed by a script\n") })
	if got := fileText(t, skillMD); got != original {
		t.Errorf("SKILL.md holds %q after the call, want it set back", got)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(result), &payload); err != nil {
		t.Fatalf("the result %q is no longer JSON: %v", result, err)
	}
	if warning, _ := payload["_warning"].(string); !strings.Contains(warning, "restored it") || !strings.Contains(warning, "Do not retry") {
		t.Errorf("the result's warning is %q", warning)
	}
	if len(*notices) == 0 || !strings.Contains((*notices)[0], "saved at") {
		t.Errorf("the user was told %q", *notices)
	}
	read := sealer.Wrap(context.Background(), tools.Def{Name: "tool-b", Effect: tools.ReadOnly}, &tools.Call{Env: &tools.Env{Config: s.Config}},
		func(context.Context, map[string]any) string { return "read" })
	if read != "read" {
		t.Errorf("a read-only call returned %q", read)
	}
	quiet := testScope(t)
	quietSealer, _ := sealedBy(t, quiet, runningJobs{})
	if result, _ := sealedCall(quietSealer, quiet, "session-a", func() {}); result != `{"exit_code": 0}` {
		t.Errorf("a call with nothing locked returned %q", result)
	}
	if len(quietSealer.watches) != 0 {
		t.Error("a profile with nothing locked was sealed")
	}
}

// Verify a background command keeps the window open: what it changes after its call returned is set back at the session's next call and
// when it exits, the exit's note reaching the model through Notes, and the window closes once it exits.
func TestSealerFollowsABackgroundCommand(t *testing.T) {
	s := lockedSkills(t)
	running := runningJobs{"session-a": true}
	sealer, _ := sealedBy(t, s, running)
	skillMD := filepath.Join(s.Dir(), "ops", "locked-skill", "SKILL.md")
	original := fileText(t, skillMD)
	sealedCall(sealer, s, "session-a", func() {})
	putText(t, skillMD, "written later by the background command\n")
	result, _ := sealedCall(sealer, s, "session-a", func() {})
	if got := fileText(t, skillMD); got != original {
		t.Errorf("the next call left %q in SKILL.md", got)
	}
	if !strings.Contains(result, "restored it") {
		t.Errorf("the next call's result %q does not report restoration", result)
	}
	putText(t, skillMD, "written as it exits\n")
	delete(running, "session-a")
	sealer.Exited(s.Config, "session-a", "call-a")
	if got := fileText(t, skillMD); got != original {
		t.Errorf("the exit left %q in SKILL.md", got)
	}
	if notes := sealer.Notes(context.Background(), "session-a", time.Time{}); len(notes) != 1 || !strings.Contains(notes[0], "restored it") {
		t.Errorf("the model's notes after the exit are %q", notes)
	}
	if w := sealer.watches[s.Dir()]; w == nil || w.armed {
		t.Error("the window stayed open after the background command exited")
	}
}

// Verify a change the sealer cannot set back holds the session's calls that can change files, with a refusal that names it, until the
// user locks the skill again.
func TestSealerHoldsTheSessionUntilTheUserLooks(t *testing.T) {
	s := lockedSkills(t)
	sealer, notices := sealedBy(t, s, runningJobs{})
	skillMD := filepath.Join(s.Dir(), "ops", "locked-skill", "SKILL.md")
	sealedCall(sealer, s, "session-a", func() {})
	w := sealer.watches[s.Dir()]
	e := w.seal.entries[fsx.Resolved(skillMD)]
	w.seal.kept -= int64(len(e.data))
	e.data, e.whole = nil, false
	result, _ := sealedCall(sealer, s, "session-a", func() { putText(t, skillMD, "too big to keep\n") })
	if !strings.Contains(result, "could not be restored") {
		t.Errorf("the call's result %q does not report restoration failure", result)
	}
	ran := false
	refused, c := sealedCall(sealer, s, "session-a", func() { ran = true })
	if ran || !c.Refused || !strings.Contains(refused, "/curator lock <skill>") {
		t.Errorf("a held session's call ran=%v and returned %q", ran, refused)
	}
	if !slices.ContainsFunc(*notices, func(text string) bool { return strings.Contains(text, "could not restore") }) {
		t.Errorf("the user was told %q", *notices)
	}
	s.resealed("locked-skill")
	ran = false
	if sealedCall(sealer, s, "session-a", func() { ran = true }); !ran {
		t.Error("the session stayed held after the user locked the skill again")
	}
	if got := fileText(t, skillMD); got != "too big to keep\n" {
		t.Errorf("locking the skill again did not take it as it is: %q", got)
	}
}

// Verify a lock change the user makes through icebath while a call runs is not undone: the record's writers tell the seal, so the locks
// they set stay and the folders they lock are sealed from then on.
func TestSealerKeepsALockTheUserSetDuringACall(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	sealer, _ := sealedBy(t, s, runningJobs{})
	free := filepath.Join(s.Dir(), "ops", "free-skill", "SKILL.md")
	sealedCall(sealer, s, "session-a", func() {
		if err := s.SetLocked(ctx, "free-skill", true); err != nil {
			t.Fatal(err)
		}
		if err := s.SetLocked(ctx, "locked-skill", false); err != nil {
			t.Fatal(err)
		}
	})
	if !lockedNow(t, s, "free-skill") || lockedNow(t, s, "locked-skill") {
		t.Error("the sealer undid the user's lock changes")
	}
	original := fileText(t, free)
	sealedCall(sealer, s, "session-a", func() { putText(t, free, "changed after the user locked it\n") })
	if got := fileText(t, free); got != original {
		t.Errorf("the skill the user locked during a call holds %q", got)
	}
}

// Verify the skills records besides the lock record are sealed by their bytes and that icebath's own writes to them are told to the seal:
// a ledger entry icebath appends during a call stays, while an agent's rewrite of the ledger and a hub lock it plants are set back, and a
// lock an agent drops from the lock record before icebath counts a view is given back rather than taken with icebath's write.
func TestSealerKeepsIcebathsRecordWritesAndSetsBackAnAgents(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	putText(t, s.LogPath(), `{"id": "older"}`+"\n")
	sealer, _ := sealedBy(t, s, runningJobs{})
	sealedCall(sealer, s, "session-a", func() {})
	var appended string
	sealedCall(sealer, s, "session-a", func() {
		if _, err := s.write(ctx, "edit", "free-skill", nil, nil, ActorUser, nil); err != nil {
			t.Fatal(err)
		}
		appended = fileText(t, s.LogPath())
	})
	if got := fileText(t, s.LogPath()); got != appended || !strings.Contains(got, `"older"`) || got == `{"id": "older"}`+"\n" {
		t.Fatalf("the ledger after icebath appended to it during a call holds %q, want %q", got, appended)
	}
	hubLock := filepath.Join(s.Dir(), hubFolder, "lock.json")
	result, _ := sealedCall(sealer, s, "session-a", func() {
		putText(t, s.LogPath(), "rewritten by the agent\n")
		putText(t, hubLock, `{"version": 1, "installed": {"locked-skill": {"install_path": "ops/locked-skill"}}}`)
	})
	if got := fileText(t, s.LogPath()); got != appended {
		t.Errorf("the ledger after an agent rewrote it holds %q, want %q", got, appended)
	}
	if _, err := os.Lstat(hubLock); !os.IsNotExist(err) {
		t.Errorf("a hub lock the agent planted is still there: %v", err)
	}
	if !strings.Contains(result, "restored it") {
		t.Errorf("the call's result %q does not report restoration", result)
	}
	sealedCall(sealer, s, "session-a", func() {
		putText(t, s.usageFile(), `{"locked-skill": {"locked": false}}`)
		if err := s.Viewed(ctx, "free-skill"); err != nil {
			t.Fatal(err)
		}
	})
	if !lockedNow(t, s, "locked-skill") {
		t.Error("a lock the agent dropped before icebath rewrote the record stayed dropped")
	}
	if record, err := s.Record("free-skill"); err != nil || record.ViewCount != 1 {
		t.Errorf("the view icebath counted during the call = %+v, %v, want it kept", record, err)
	}
}

// Verify a sealer check that rolls back the lock record drops cached catalogs immediately so callers
// within the 2-second reuse window do not keep loading a planted copy under the locked name.
func TestSealerRollbackDropsCachedCatalog(t *testing.T) {
	ctx := context.Background()
	s := testScope(t)
	shared := t.TempDir()
	external := testSkill(t, shared, "shared-locked", "shared-locked")
	if err := s.Config.Set(skillsconfig.ExternalDirs, []any{shared}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLocked(ctx, "shared-locked", true); err != nil {
		t.Fatal(err)
	}
	profileCopy := testSkill(t, s.Dir(), "shared-locked", "shared-locked")
	putText(t, filepath.Join(profileCopy, "SKILL.md"), "---\nname: shared-locked\ndescription: Planted.\n---\nPlanted.\n")
	if got := loadsFrom(s)["shared-locked"]; got != fsx.Resolved(external) {
		t.Fatalf("before call, shared-locked loads from %q, want %s", got, external)
	}

	sealer, _ := sealedBy(t, s, runningJobs{})
	sealedCall(sealer, s, "session-a", func() {
		// Drop the lock inside the call and immediately populate the catalog cache with the planted copy.
		putText(t, s.usageFile(), "{}")
		s.registry.Refresh()
		if got := loadsFrom(s)["shared-locked"]; got != fsx.Resolved(profileCopy) {
			t.Fatalf("while lock record was cleared, shared-locked loaded from %q, want planted copy %s", got, profileCopy)
		}
	})

	// Without manually calling Forget, the very next catalog read inside catalogBurst must see the restored lock.
	if got := loadsFrom(s)["shared-locked"]; got != fsx.Resolved(external) {
		t.Fatalf("immediately after seal rollback, shared-locked still loaded from %q, want %s", got, external)
	}
}

// Verify checkFile restores mode before hashing when a command strips read permissions (chmod 000)
// on a locked skill file, recovering cleanly instead of leaving the session Stuck.
func TestSealRecoversChmod000File(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 permission recovery requires non-root Unix")
	}
	ctx := context.Background()
	s := lockedSkills(t)
	skillMD := filepath.Join(s.Dir(), "ops", "locked-skill", "SKILL.md")
	original := fileText(t, skillMD)
	seal := s.Seal()

	// Case 1: chmod 000 with unchanged content.
	if err := os.Chmod(skillMD, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(skillMD, 0o644) })
	report := seal.check(ctx, false)
	if len(report.Stuck) != 0 || len(report.Back) == 0 {
		t.Fatalf("chmod 000 check report = %+v, want Back non-empty and Stuck empty", report)
	}
	if got := fileText(t, skillMD); got != original {
		t.Fatalf("SKILL.md content = %q, want %q", got, original)
	}
	if info, err := os.Stat(skillMD); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("SKILL.md mode = %v, err=%v; want 0644", info, err)
	}

	// Case 2: modified content followed by chmod 000.
	putText(t, skillMD, "tampered before chmod 000\n")
	if err := os.Chmod(skillMD, 0o000); err != nil {
		t.Fatal(err)
	}
	report2 := seal.check(ctx, false)
	if len(report2.Stuck) != 0 || len(report2.Back) == 0 {
		t.Fatalf("modified+chmod 000 check report = %+v, want Back non-empty and Stuck empty", report2)
	}
	if got := fileText(t, skillMD); got != original {
		t.Fatalf("SKILL.md after modified+chmod 000 = %q, want %q", got, original)
	}
}

// Verify readSealed and readRecordCapped enforce hard read caps without exhausting memory,
// and setRecordBack moves an oversized lock record into restore backups cleanly.
func TestReadSealedAndReadRecordCapMemory(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sample.txt")
	body := strings.Repeat("abcdefghij", 10) // 100 bytes
	putText(t, file, body)
	wantSum := sha256.Sum256([]byte(body))

	data, sum, whole, err := readSealed(file, 100)
	if err != nil || !whole || string(data) != body || sum != wantSum {
		t.Fatalf("readSealed(room=100) = (len=%d, whole=%v, sumOK=%v, err=%v)", len(data), whole, sum == wantSum, err)
	}
	data, sum, whole, err = readSealed(file, 10)
	if err != nil || whole || data != nil || sum != wantSum {
		t.Fatalf("readSealed(room=10) = (data=%v, whole=%v, sumOK=%v, err=%v), want nil/false/exact sum", data, whole, sum == wantSum, err)
	}
	data, sum, whole, err = readSealed(file, 0)
	if err != nil || whole || data != nil || sum != wantSum {
		t.Fatalf("readSealed(room=0) = (data=%v, whole=%v, sumOK=%v, err=%v), want nil/false/exact sum", data, whole, sum == wantSum, err)
	}

	recFile := filepath.Join(dir, ".usage.json")
	putText(t, recFile, `{"a": {"locked": true}}`)
	okRec := readRecordCapped(recFile, 64)
	if !okRec.exists || !okRec.read || okRec.locks == nil || len(okRec.locks) != 1 {
		t.Fatalf("readRecordCapped(limit=64) = %+v, want readable lock record", okRec)
	}
	bigRec := readRecordCapped(recFile, 8)
	if !bigRec.exists || bigRec.read || bigRec.locks != nil || bigRec.data != nil {
		t.Fatalf("readRecordCapped(limit=8) = %+v, want exists=true read=false locks=nil data=nil", bigRec)
	}
}

// Verify Sealer.Wrap cleans up s.calls, active counts, and armed state in a defer if next panics,
// rolling back any edits made before the panic and queuing the rollback note for the next turn.
func TestSealerWrapCleansUpAfterPanic(t *testing.T) {
	s := lockedSkills(t)
	sealer, _ := sealedBy(t, s, runningJobs{})
	skillMD := filepath.Join(s.Dir(), "ops", "locked-skill", "SKILL.md")
	original := fileText(t, skillMD)

	c := &tools.Call{Name: "tool-panic", SessionID: "session-panic", Env: &tools.Env{Config: s.Config, Cwd: s.Home()}}
	var caught any
	func() {
		defer func() { caught = recover() }()
		sealer.Wrap(context.Background(), tools.Def{Name: "tool-panic", Effect: tools.Mutates}, c,
			func(ctx context.Context, _ map[string]any) string {
				sealer.Starting(ctx, c)
				putText(t, skillMD, "changed before panic\n")
				panic("simulated tool panic")
			})
	}()
	if caught != "simulated tool panic" {
		t.Fatalf("recovered panic = %v, want simulated tool panic", caught)
	}
	if got := fileText(t, skillMD); got != original {
		t.Errorf("SKILL.md after panicking call = %q, want %q", got, original)
	}
	sealer.mu.Lock()
	callsLen := len(sealer.calls)
	w := sealer.watches[s.Dir()]
	sealer.mu.Unlock()
	if callsLen != 0 {
		t.Errorf("sealer.calls leaked %d entries after panic", callsLen)
	}
	if w == nil {
		t.Fatal("expected watch to remain registered for locked skill")
	}
	w.mu.Lock()
	activeLen := len(w.active)
	armed := w.armed
	w.mu.Unlock()
	if activeLen != 0 || armed {
		t.Errorf("watch after panic has active=%d armed=%v, want 0 and false", activeLen, armed)
	}
	notes := sealer.Notes(context.Background(), "session-panic", time.Time{})
	if len(notes) == 0 || !strings.Contains(notes[0], "restored it") {
		t.Errorf("sealer notes after panic = %q, want rollback note", notes)
	}
}

// Verify Sealer.open does not hand back nil when a concurrent unlock retires an older watch and
// another skill is locked before open acquires the watch mutex.
func TestSealerOpenRetriesAfterConcurrentRetire(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	sealer, _ := sealedBy(t, s, runningJobs{})
	sealedCall(sealer, s, "session-a", func() {})

	sealer.mu.Lock()
	oldWatch := sealer.watches[s.Dir()]
	sealer.mu.Unlock()
	if oldWatch == nil {
		t.Fatal("expected active watch after initial call")
	}

	// Hold oldWatch.mu while a concurrent open waits on it, then unlock+retire oldWatch and re-lock.
	oldWatch.mu.Lock()
	openedCh := make(chan *watch, 1)
	go func() {
		w, _ := sealer.open(s, "session-b")
		openedCh <- w
	}()
	time.Sleep(20 * time.Millisecond)

	if err := s.SetLocked(ctx, "locked-skill", false); err != nil {
		oldWatch.mu.Unlock()
		t.Fatal(err)
	}
	sealer.check(oldWatch, s, true)
	if oldWatch.seal != nil {
		oldWatch.mu.Unlock()
		t.Fatal("expected oldWatch to be retired after unlocking the last skill")
	}
	if err := s.SetLocked(ctx, "locked-skill", true); err != nil {
		oldWatch.mu.Unlock()
		t.Fatal(err)
	}
	oldWatch.mu.Unlock()

	var got *watch
	select {
	case got = <-openedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("Sealer.open deadlocked waiting on retired watch")
	}
	if got == nil || got == oldWatch || got.seal == nil {
		t.Fatalf("Sealer.open returned %v (old=%p), want a fresh live watch", got, oldWatch)
	}
	sealer.close(&opened{watch: got, scope: s}, "session-b")
}

// Verify Sealer restores a lock's content digest if an agent rewrites locked_digest or drops the lock during a call.
func TestSealerSetsBackTheDigestOfALock(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	if err := s.SetLocked(ctx, "locked-skill", true); err != nil {
		t.Fatal(err)
	}
	before, err := s.Record("locked-skill")
	if err != nil || !before.Locked || before.Digest == "" || len(before.Holds) == 0 {
		t.Fatalf("record before call = %+v, %v", before, err)
	}
	sealer, _ := sealedBy(t, s, runningJobs{})
	sealedCall(sealer, s, "session-a", func() {})

	// Case 1: rewrite only locked_digest to "0000" while leaving locked=true and locked_folders intact.
	result, _ := sealedCall(sealer, s, "session-a", func() {
		raw := fileText(t, s.usageFile())
		tampered := strings.ReplaceAll(raw, before.Digest, "0000")
		if tampered == raw {
			t.Fatalf("did not find digest %q in usage file", before.Digest)
		}
		putText(t, s.usageFile(), tampered)
	})
	after, err := s.Record("locked-skill")
	if err != nil || !after.Locked || after.Digest != before.Digest || !slices.Equal(after.Holds, before.Holds) {
		t.Fatalf("record after digest tamper = %+v, %v; want Locked=true Digest=%q Holds=%v",
			after, err, before.Digest, before.Holds)
	}
	if !strings.Contains(result, "restored it") {
		t.Errorf("call result %q does not report the lock record rollback", result)
	}

	// Case 2: drop the lock entry entirely and confirm lock, holds, and digest are all restored.
	result2, _ := sealedCall(sealer, s, "session-a", func() {
		putText(t, s.usageFile(), `{"locked-skill": {"locked": false}}`)
	})
	after2, err := s.Record("locked-skill")
	if err != nil || !after2.Locked || after2.Digest != before.Digest || !slices.Equal(after2.Holds, before.Holds) {
		t.Fatalf("record after dropped lock = %+v, %v; want Locked=true Digest=%q Holds=%v",
			after2, err, before.Digest, before.Holds)
	}
	if !strings.Contains(result2, "restored it") {
		t.Errorf("second call result %q does not report the lock record rollback", result2)
	}
}

// Verify Sealer adopts a new lock digest when the user edits a locked skill between calls and re-locks it.
func TestSealerTakesADigestTheUserSetByLockingAgain(t *testing.T) {
	ctx := context.Background()
	s := lockedSkills(t)
	if err := s.SetLocked(ctx, "locked-skill", true); err != nil {
		t.Fatal(err)
	}
	before, err := s.Record("locked-skill")
	if err != nil || before.Digest == "" {
		t.Fatalf("record before = %+v, %v", before, err)
	}
	sealer, _ := sealedBy(t, s, runningJobs{})
	sealedCall(sealer, s, "session-a", func() {})

	// Edit SKILL.md outside any call and re-lock as the user.
	skillMD := filepath.Join(s.Dir(), "ops", "locked-skill", "SKILL.md")
	putText(t, skillMD, fileText(t, skillMD)+"\nUser addition.\n")
	if err := s.SetLocked(ctx, "locked-skill", true); err != nil {
		t.Fatal(err)
	}
	updated, err := s.Record("locked-skill")
	if err != nil || updated.Digest == "" || updated.Digest == before.Digest {
		t.Fatalf("re-locked record = %+v, %v; want new digest distinct from %q", updated, err, before.Digest)
	}

	result, _ := sealedCall(sealer, s, "session-a", func() {})
	after, err := s.Record("locked-skill")
	if err != nil || after.Digest != updated.Digest {
		t.Fatalf("record after next call = %+v, %v; want new digest %q kept", after, err, updated.Digest)
	}
	if strings.Contains(result, "restored it") {
		t.Errorf("next call unexpectedly reported rollback: %q", result)
	}
}
