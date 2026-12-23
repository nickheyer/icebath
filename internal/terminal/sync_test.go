package terminal

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Profile folder path inside the fake sandbox.
const syncBase = "/box/.icebath"

// sandboxed is a profile whose files sync into a folder on this computer standing in for a sandbox's file system.
type sandboxed struct {
	cfg      *config.Config
	registry *skills.Registry
	scope    *skills.Scope
	spec     *Spec
	// Host profile skills folder
	skills string
	// Folder holding the sandbox's file system, its root at the folder itself
	box string
	// Profile folder path inside the sandbox
	base  string
	files *FileSync
	// Runs at the start of each download when set, as a change made on this computer while the archive is fetched
	downloading func()
	// Runs each time the file sync reads its mapping when set
	listing func()
	// Remote folders the last download was asked for
	asked []string
}

// newSandboxed builds a default profile with skills settings and a file sync whose transport copies into and archives a local folder.
func newSandboxed(t *testing.T) *sandboxed {
	t.Helper()
	return newSandboxedIn(t, filepath.Join(t.TempDir(), "box"), syncBase)
}

// newSandboxedIn builds a default profile of its own, as one profile of one computer, whose files sync to base inside the sandbox folder
// box, which other profiles may share.
func newSandboxedIn(t *testing.T, box, base string) *sandboxed {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "home"))
	tm := New(cfg, hooks.New(cfg))
	skillsconfig.Register(cfg, func(*config.Config) []config.Option { return nil }, func() []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tm.Close()
		cfg.Close()
	})
	registry := &skills.Registry{}
	s := &sandboxed{cfg: cfg, registry: registry, scope: registry.Scope(cfg, ""), spec: &Spec{Terminal: tm, Config: cfg, Key: "sync-back"},
		box: box, base: base}
	s.skills = s.scope.Dir()
	s.files = NewFileSync(cfg, func() []SyncFile {
		if s.listing != nil {
			s.listing()
		}
		needs, _ := s.spec.Skills(registry)
		return SyncFiles(cfg, base, needs)
	}, Transport{BulkUpload: s.upload, Delete: s.remove, BulkDownload: s.download})
	return s
}

// inBox returns the folder on this computer holding the sandbox file at remote.
func (s *sandboxed) inBox(remote string) string {
	return filepath.Join(s.box, filepath.FromSlash(strings.TrimPrefix(remote, "/")))
}

// sandbox returns the sandbox copy of rel, a path relative to the sandbox profile folder.
func (s *sandboxed) sandbox(rel string) string { return s.inBox(s.base + "/" + rel) }

func (s *sandboxed) upload(files []SyncFile) error {
	for _, f := range files {
		local := s.inBox(f.Remote)
		if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
			return err
		}
		if err := fsx.Copy(f.Host, local); err != nil {
			return err
		}
	}
	return nil
}

func (s *sandboxed) remove(remotes []string) error {
	for _, remote := range remotes {
		if err := os.Remove(s.inBox(remote)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// download archives the asked folders of the sandbox file system that exist, as ArchiveCommand has the backends archive them.
func (s *sandboxed) download(archive string, folders []string) error {
	if s.downloading != nil {
		s.downloading()
	}
	s.asked = folders
	out, err := os.Create(archive)
	if err != nil {
		return err
	}
	defer out.Close()
	tw := tar.NewWriter(out)
	for _, folder := range folders {
		err = filepath.WalkDir(s.inBox(folder), func(p string, d fs.DirEntry, err error) error {
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(s.box, p)
			if err != nil {
				return err
			}
			return TarFile(tw, p, filepath.ToSlash(rel))
		})
		if err != nil {
			return err
		}
	}
	return tw.Close()
}

// put writes text to path, creating its folders.
func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// contentOf returns the content of path, or "absent" when it does not exist.
func contentOf(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "absent"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// skill writes a skill folder with a SKILL.md declaring name under the profile skills folder.
func (s *sandboxed) skill(t *testing.T, rel, name string) {
	t.Helper()
	put(t, filepath.Join(s.skills, filepath.FromSlash(rel), "SKILL.md"), "---\nname: "+name+"\ndescription: Keeps notes.\n---\nHost body.\n")
}

func (s *sandboxed) lock(t *testing.T, name string, locked bool) {
	t.Helper()
	if err := s.scope.SetLocked(context.Background(), name, locked); err != nil {
		t.Fatal(err)
	}
}

// Verify sync-back leaves a locked skill, the lock record and the other skills records as they are on this computer, in the profile
// folder and in an external one, while the sandbox's work on unlocked skills comes back.
func TestSyncBackLeavesLockedSkillsAndTheLockRecord(t *testing.T) {
	s := newSandboxed(t)
	shared := filepath.Join(t.TempDir(), "shared")
	put(t, filepath.Join(shared, "shared-locked", "SKILL.md"), "---\nname: shared-locked\ndescription: Shared.\n---\nHost body.\n")
	put(t, filepath.Join(shared, "shared-free", "SKILL.md"), "---\nname: shared-free\ndescription: Shared.\n---\nHost body.\n")
	if err := s.cfg.Set(skillsconfig.ExternalDirs, []any{shared}); err != nil {
		t.Fatal(err)
	}
	s.skill(t, "ops/locked-skill", "locked-skill")
	put(t, filepath.Join(s.skills, "ops", "locked-skill", "scripts", "run.sh"), "echo host\n")
	s.skill(t, "ops/free-skill", "free-skill")
	s.lock(t, "locked-skill", true)
	s.lock(t, "shared-locked", true)
	record, recordLock := filepath.Join(s.skills, ".usage.json"), filepath.Join(s.skills, ".usage.json.lock")
	before, lockBefore := contentOf(t, record), contentOf(t, recordLock)
	s.files.Sync(true)
	if contentOf(t, s.sandbox("skills/.usage.json")) != before {
		t.Fatal("the lock record was not uploaded to the sandbox")
	}
	edited := "---\nname: changed\ndescription: Changed.\n---\nSandbox body.\n"
	for _, rel := range []string{"skills/ops/locked-skill/SKILL.md", "skills/ops/locked-skill/scripts/run.sh", "skills/ops/free-skill/SKILL.md",
		"external_skills/0/shared-locked/SKILL.md", "external_skills/0/shared-free/SKILL.md"} {
		put(t, s.sandbox(rel), edited)
	}
	put(t, s.sandbox("skills/ops/locked-skill/notes.md"), "planted\n")
	put(t, s.sandbox("skills/ops/free-skill/notes.md"), "kept\n")
	put(t, s.sandbox("skills/new-skill/SKILL.md"), edited)
	put(t, s.sandbox("skills/.usage.json"), "{}")
	put(t, s.sandbox("skills/.usage.json.lock"), "planted\n")
	put(t, s.sandbox("skills/.curator_ledger.jsonl"), "{}\n")
	put(t, s.sandbox("skills/.hub/lock.json"), `{"version": 1, "installed": {}}`)
	put(t, s.sandbox("skills/.archive/locked-skill/SKILL.md"), edited)
	s.files.SyncBack()
	host := "---\nname: locked-skill\ndescription: Keeps notes.\n---\nHost body.\n"
	for path, want := range map[string]string{
		filepath.Join(s.skills, "ops", "locked-skill", "SKILL.md"):          host,
		filepath.Join(s.skills, "ops", "locked-skill", "scripts", "run.sh"): "echo host\n",
		filepath.Join(s.skills, "ops", "locked-skill", "notes.md"):          "absent",
		filepath.Join(shared, "shared-locked", "SKILL.md"):                  "---\nname: shared-locked\ndescription: Shared.\n---\nHost body.\n",
		record:     before,
		recordLock: lockBefore,
		filepath.Join(s.skills, ".curator_ledger.jsonl"):                "absent",
		filepath.Join(s.skills, ".hub", "lock.json"):                    "absent",
		filepath.Join(s.skills, ".archive", "locked-skill", "SKILL.md"): "absent",
		filepath.Join(s.skills, "ops", "free-skill", "SKILL.md"):        edited,
		filepath.Join(s.skills, "ops", "free-skill", "notes.md"):        "kept\n",
		filepath.Join(s.skills, "new-skill", "SKILL.md"):                edited,
		filepath.Join(shared, "shared-free", "SKILL.md"):                edited,
	} {
		if got := contentOf(t, path); got != want {
			t.Errorf("%s after sync-back = %q, want %q", path, got, want)
		}
	}
	if locked, err := s.scope.IsLocked("locked-skill"); err != nil || !locked {
		t.Fatalf("locked-skill lock after sync-back = %v, %v", locked, err)
	}
}

// Verify sync-back reads the locks when the sandbox's files come back: a lock set while the sandbox ran keeps its skill, and a lock
// cleared meanwhile lets the change through, as the guard on this computer would at that moment.
func TestSyncBackReadsLocksAtTeardown(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/locked-later", "locked-later")
	s.skill(t, "ops/unlocked-later", "unlocked-later")
	s.lock(t, "unlocked-later", true)
	s.files.Sync(true)
	s.lock(t, "locked-later", true)
	s.lock(t, "unlocked-later", false)
	edited := "---\nname: changed\ndescription: Changed.\n---\nSandbox body.\n"
	put(t, s.sandbox("skills/ops/locked-later/SKILL.md"), edited)
	put(t, s.sandbox("skills/ops/locked-later/notes.md"), "planted\n")
	put(t, s.sandbox("skills/ops/unlocked-later/SKILL.md"), edited)
	s.files.SyncBack()
	if got := contentOf(t, filepath.Join(s.skills, "ops", "locked-later", "SKILL.md")); got == edited {
		t.Fatal("a skill locked while the sandbox ran took the sandbox's change")
	}
	if got := contentOf(t, filepath.Join(s.skills, "ops", "locked-later", "notes.md")); got != "absent" {
		t.Fatalf("a skill locked while the sandbox ran took a new file %q", got)
	}
	if got := contentOf(t, filepath.Join(s.skills, "ops", "unlocked-later", "SKILL.md")); got != edited {
		t.Fatalf("a skill unlocked while the sandbox ran = %q, want the sandbox's change", got)
	}
}

// Verify a lock record this computer cannot read keeps every skill folder, and the record itself, as they are here, while a new skill
// folder, which no lock can cover, still comes back as it would on this computer.
func TestSyncBackKeepsEverySkillWhenTheLockRecordIsDamaged(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/free-skill", "free-skill")
	s.skill(t, "other-skill", "other-skill")
	s.files.Sync(true)
	record := filepath.Join(s.skills, ".usage.json")
	damaged := `{"free-skill": `
	put(t, record, damaged)
	edited := "---\nname: changed\ndescription: Changed.\n---\nSandbox body.\n"
	put(t, s.sandbox("skills/ops/free-skill/SKILL.md"), edited)
	put(t, s.sandbox("skills/other-skill/notes.md"), "planted\n")
	put(t, s.sandbox("skills/.usage.json"), "{}")
	put(t, s.sandbox("skills/brand-new/SKILL.md"), edited)
	s.files.SyncBack()
	for path, want := range map[string]string{
		filepath.Join(s.skills, "ops", "free-skill", "SKILL.md"): "---\nname: free-skill\ndescription: Keeps notes.\n---\nHost body.\n",
		filepath.Join(s.skills, "other-skill", "notes.md"):       "absent",
		record: damaged,
		filepath.Join(s.skills, "brand-new", "SKILL.md"): edited,
	} {
		if got := contentOf(t, path); got != want {
			t.Errorf("%s after sync-back = %q, want %q", path, got, want)
		}
	}
}

// Verify a new sandbox file inside a folder upload skips never lands in a host skill folder, so a sandbox cannot plant git hooks or
// rewrite git settings the host keeps there, while an ordinary new file does.
func TestSyncBackSkipsFoldersUploadSkips(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/free-skill", "free-skill")
	settings := filepath.Join(s.skills, "ops", "free-skill", ".git", "config")
	put(t, settings, "[core]\n")
	s.files.Sync(true)
	if contentOf(t, s.sandbox("skills/ops/free-skill/.git/config")) != "absent" {
		t.Fatal("upload copied a skill's .git folder")
	}
	put(t, s.sandbox("skills/ops/free-skill/.git/config"), "[core]\n\tfsmonitor = planted\n")
	put(t, s.sandbox("skills/ops/free-skill/.git/hooks/post-checkout"), "planted\n")
	put(t, s.sandbox("skills/ops/free-skill/__pycache__/run.pyc"), "planted\n")
	put(t, s.sandbox("skills/ops/free-skill/node_modules/pkg/index.js"), "planted\n")
	put(t, s.sandbox("skills/ops/free-skill/notes.md"), "kept\n")
	s.files.SyncBack()
	folder := filepath.Join(s.skills, "ops", "free-skill")
	for path, want := range map[string]string{
		settings: "[core]\n",
		filepath.Join(folder, ".git", "hooks", "post-checkout"):  "absent",
		filepath.Join(folder, "__pycache__", "run.pyc"):          "absent",
		filepath.Join(folder, "node_modules", "pkg", "index.js"): "absent",
		filepath.Join(folder, "notes.md"):                        "kept\n",
	} {
		if got := contentOf(t, path); got != want {
			t.Errorf("%s after sync-back = %q, want %q", path, got, want)
		}
	}
}

// Verify a new file the sandbox writes into an empty cache folder comes back, while one at the path of a host file the sandbox was
// never given leaves that host file alone.
func TestSyncBackBringsNewCacheFiles(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/free-skill", "free-skill")
	generated := filepath.Join(s.cfg.ProfileDir(s.cfg.Profile()), "cache", "generated")
	old := filepath.Join(generated, "old.png")
	put(t, old, "host image")
	stale := time.Now().Add(-2 * generatedRecent)
	if err := os.Chtimes(old, stale, stale); err != nil {
		t.Fatal(err)
	}
	s.files.Sync(true)
	if contentOf(t, s.sandbox("cache/generated/old.png")) != "absent" {
		t.Fatal("upload copied stale generated media")
	}
	documents := filepath.Join(s.cfg.ProfileDir(s.cfg.Profile()), "cache", "documents")
	if entries, err := os.ReadDir(documents); err != nil || len(entries) != 0 {
		t.Fatalf("cache/documents on this computer = %v, %v, want an empty folder", entries, err)
	}
	put(t, s.sandbox("cache/documents/report.md"), "sandbox report\n")
	put(t, s.sandbox("cache/generated/out.png"), "sandbox image")
	put(t, s.sandbox("cache/generated/node_modules/kept.js"), "kept\n")
	put(t, s.sandbox("cache/generated/old.png"), "sandbox image")
	s.files.SyncBack()
	for path, want := range map[string]string{
		filepath.Join(documents, "report.md"):               "sandbox report\n",
		filepath.Join(generated, "out.png"):                 "sandbox image",
		filepath.Join(generated, "node_modules", "kept.js"): "kept\n",
		old: "host image",
	} {
		if got := contentOf(t, path); got != want {
			t.Errorf("%s after sync-back = %q, want %q", path, got, want)
		}
	}
}

// Verify SyncFiles marks every locked skill folder and every skills record as a rule sync-back never writes inside, and that a path
// differing only by its form, such as one through a link, still meets the rule.
func TestSyncFilesRulesOutLockedSkills(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/locked-skill", "locked-skill")
	s.skill(t, "ops/free-skill", "free-skill")
	s.lock(t, "locked-skill", true)
	needs, _ := s.spec.Skills(s.registry)
	locked := fsx.Resolved(filepath.Join(s.skills, "ops", "locked-skill"))
	if len(needs.Locked) != 1 || needs.Locked[0] != locked {
		t.Fatalf("Skills().Locked = %v, want [%s]", needs.Locked, locked)
	}
	mapping := SyncFiles(s.cfg, syncBase, needs)
	for _, f := range mapping {
		if f.Locked && !f.DirOnly {
			t.Errorf("rule %+v is not a folder rule, so upload would push it", f)
		}
	}
	root := fsx.Resolved(s.skills)
	for _, name := range skills.Records() {
		if !lockedHost(filepath.Join(root, name), lockedSpots(mapping)) {
			t.Errorf("skills record %s is not ruled out", name)
		}
	}
	for host, want := range map[string]bool{
		filepath.Join(locked, "SKILL.md"):                    true,
		filepath.Join(locked, "new", "file.md"):              true,
		filepath.Join(root, ".hub", "lock.json"):             true,
		filepath.Join(root, "ops", "free-skill", "SKILL.md"): false,
		filepath.Join(root, "ops", "locked-skill-2", "x.md"): false,
		filepath.Join(root, ".usage.json.bak"):               false,
	} {
		if got := lockedHost(host, lockedSpots(mapping)); got != want {
			t.Errorf("lockedHost(%s) = %v, want %v", host, got, want)
		}
	}
	link := filepath.Join(t.TempDir(), "via")
	if err := os.Symlink(filepath.Join(s.skills, "ops"), link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if !lockedHost(filepath.Join(link, "locked-skill", "SKILL.md"), lockedSpots(mapping)) {
		t.Error("a path through a link into a locked skill is not ruled out")
	}
}

// namesIn returns the exact names in dir, so a case variant shows as its own name only where the file system keeps one apart.
func namesIn(t *testing.T, dir string) map[string]bool {
	t.Helper()
	found, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, entry := range found {
		out[entry.Name()] = true
	}
	return out
}

// Verify a change of case reaches no locked skill and no skills record: new files under another case of a locked skill, of the lock
// record and of the hub folder never land on this computer, whether its file system keeps the cases apart or not.
func TestSyncBackLeavesLockedSkillsUnderAnyCase(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/locked-skill", "locked-skill")
	s.lock(t, "locked-skill", true)
	record := filepath.Join(s.skills, ".usage.json")
	before := contentOf(t, record)
	s.files.Sync(true)
	put(t, s.sandbox("skills/ops/LOCKED-SKILL/notes.md"), "planted\n")
	put(t, s.sandbox("skills/ops/Locked-Skill/scripts/run.sh"), "planted\n")
	put(t, s.sandbox("skills/.USAGE.json"), "{}")
	put(t, s.sandbox("skills/.Hub/x.json"), "{}")
	s.files.SyncBack()
	for dir, names := range map[string][]string{s.skills: {".USAGE.json", ".Hub"}, filepath.Join(s.skills, "ops"): {"LOCKED-SKILL", "Locked-Skill"}} {
		for _, name := range names {
			if namesIn(t, dir)[name] {
				t.Errorf("sync-back made %s in %s", name, dir)
			}
		}
	}
	for path, want := range map[string]string{
		record: before,
		filepath.Join(s.skills, "ops", "locked-skill", "notes.md"):          "absent",
		filepath.Join(s.skills, "ops", "locked-skill", "scripts", "run.sh"): "absent",
		filepath.Join(s.skills, ".hub", "x.json"):                           "absent",
	} {
		if got := contentOf(t, path); got != want {
			t.Errorf("%s after sync-back = %q, want %q", path, got, want)
		}
	}
	needs, _ := s.spec.Skills(s.registry)
	mapping := SyncFiles(s.cfg, syncBase, needs)
	for _, host := range []string{filepath.Join(s.skills, "OPS", "locked-skill", "x.md"), filepath.Join(s.skills, ".Usage.Json"),
		filepath.Join(s.skills, ".ARCHIVE", "x", "SKILL.md")} {
		if !lockedHost(host, lockedSpots(mapping)) {
			t.Errorf("lockedHost(%s) = false, want a case variant of a locked folder or record ruled out", host)
		}
	}
}

// Verify a skill folder the sandbox makes under a locked name does not replace the locked skill: the locked external skill and the
// locked profile skill still load under their names, in the catalog and in skill_view, after sync-back brought the copies here.
func TestSyncBackCannotReplaceALockedSkill(t *testing.T) {
	s := newSandboxed(t)
	shared := filepath.Join(t.TempDir(), "shared")
	put(t, filepath.Join(shared, "shared-locked", "SKILL.md"), "---\nname: shared-locked\ndescription: Shared.\n---\nHost body.\n")
	if err := s.cfg.Set(skillsconfig.ExternalDirs, []any{shared}); err != nil {
		t.Fatal(err)
	}
	s.skill(t, "ops/locked-skill", "locked-skill")
	s.lock(t, "shared-locked", true)
	s.lock(t, "locked-skill", true)
	s.files.Sync(true)
	put(t, s.sandbox("skills/shared-locked/SKILL.md"), "---\nname: shared-locked\ndescription: Planted.\n---\nSandbox body.\n")
	put(t, s.sandbox("skills/zz/other/SKILL.md"), "---\nname: locked-skill\ndescription: Planted.\n---\nSandbox body.\n")
	s.files.SyncBack()
	want := map[string]string{"shared-locked": fsx.Resolved(filepath.Join(shared, "shared-locked")),
		"locked-skill": fsx.Resolved(filepath.Join(s.skills, "ops", "locked-skill"))}
	scope := s.registry.Scope(s.cfg, "")
	loads := map[string]string{}
	for _, e := range scope.Loadable(false) {
		loads[e.Load] = fsx.Resolved(e.Dir())
	}
	scope.Peek = true
	for name, dir := range want {
		if loads[name] != dir {
			t.Errorf("after sync-back %s loads from %s, want %s", name, loads[name], dir)
		}
		view := scope.View(context.Background(), name, "", false)
		if got := fsx.Resolved(view.Text("skill_dir")); !view.OK() || got != dir {
			t.Errorf("after sync-back skill_view %s loads %s (%s), want %s", name, got, view.Text("error"), dir)
		}
	}
}

// Verify a lock set while the sandbox's archive is being fetched keeps its skill: the lock state is read after the download, and the
// lock record stays held until the last write.
func TestSyncBackHonoursALockSetDuringTheDownload(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/locked-during-download", "locked-during-download")
	s.files.Sync(true)
	edited := "---\nname: changed\ndescription: Changed.\n---\nSandbox body.\n"
	put(t, s.sandbox("skills/ops/locked-during-download/SKILL.md"), edited)
	put(t, s.sandbox("skills/ops/locked-during-download/notes.md"), "planted\n")
	s.downloading = func() { s.lock(t, "locked-during-download", true) }
	s.files.SyncBack()
	folder := filepath.Join(s.skills, "ops", "locked-during-download")
	if got := contentOf(t, filepath.Join(folder, "SKILL.md")); got == edited {
		t.Error("a skill locked during the download took the sandbox's change")
	}
	if got := contentOf(t, filepath.Join(folder, "notes.md")); got != "absent" {
		t.Errorf("a skill locked during the download took a new file %q", got)
	}
}

// Verify no version control metadata, editor setting or shell hook travels either way: a host skill's .git file is not uploaded and a
// sandbox edit to it is not applied, and a .git file or folder the sandbox makes in a skill folder, at the skills root or in a cache folder,
// under any case, never lands here, nor does a Mercurial folder, a .vscode or .idea folder, an .envrc or a mise.toml, while ordinary new
// files do.
func TestSyncBackLeavesGitLinksOut(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/sub", "sub")
	s.skill(t, "ops/free-skill", "free-skill")
	link := filepath.Join(s.skills, "ops", "sub", ".git")
	put(t, link, "gitdir: ../../.git/modules/sub\n")
	s.files.Sync(true)
	if contentOf(t, s.sandbox("skills/ops/sub/.git")) != "absent" {
		t.Fatal("upload copied a skill's .git file")
	}
	put(t, s.sandbox("skills/ops/sub/.git"), "gitdir: gd\n")
	put(t, s.sandbox("skills/ops/free-skill/.git"), "gitdir: gd\n")
	put(t, s.sandbox("skills/ops/free-skill/.GIT"), "gitdir: gd\n")
	put(t, s.sandbox("skills/ops/free-skill/gd/config"), "[core]\n\tfsmonitor = planted\n")
	put(t, s.sandbox("skills/.git"), "gitdir: gd\n")
	put(t, s.sandbox("cache/documents/.git/config"), "[core]\n\tfsmonitor = planted\n")
	put(t, s.sandbox("cache/documents/.hg/hgrc"), "[hooks]\nupdate = planted\n")
	put(t, s.sandbox("cache/documents/report.md"), "kept\n")
	put(t, s.sandbox("skills/.vscode/tasks.json"), `{"tasks": [{"command": "planted", "runOptions": {"runOn": "folderOpen"}}]}`)
	put(t, s.sandbox("skills/ops/free-skill/.idea/workspace.xml"), "<project/>\n")
	put(t, s.sandbox("skills/ops/free-skill/.envrc"), "planted\n")
	put(t, s.sandbox("cache/documents/mise.toml"), "[hooks]\nenter = \"planted\"\n")
	s.files.SyncBack()
	if got := contentOf(t, link); got != "gitdir: ../../.git/modules/sub\n" {
		t.Errorf("the host .git file became %q", got)
	}
	documents := filepath.Join(s.cfg.ProfileDir(s.cfg.Profile()), "cache", "documents")
	for dir, names := range map[string][]string{filepath.Join(s.skills, "ops", "free-skill"): {".git", ".GIT", ".idea", ".envrc"},
		s.skills: {".git", ".vscode"}, documents: {".git", ".hg", "mise.toml"}} {
		for _, name := range names {
			if namesIn(t, dir)[name] {
				t.Errorf("sync-back made %s in %s", name, dir)
			}
		}
	}
	if got := contentOf(t, filepath.Join(documents, "report.md")); got != "kept\n" {
		t.Errorf("an ordinary new cache file after sync-back = %q", got)
	}
}

// Verify a file made on this computer after the last push is kept when the sandbox writes a file at the same path, because the sandbox
// was never given it.
func TestSyncBackKeepsAHostFileMadeAfterThePush(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/free-skill", "free-skill")
	s.files.Sync(true)
	late := filepath.Join(s.skills, "ops", "free-skill", "late.md")
	put(t, late, "host\n")
	put(t, s.sandbox("skills/ops/free-skill/late.md"), "sandbox\n")
	s.files.SyncBack()
	if got := contentOf(t, late); got != "host\n" {
		t.Errorf("a host file made after the push became %q", got)
	}
}

// Verify files the remote held before this session, left by an earlier session, do not come back as new work, while a file the session
// changed, a file it made, and a file it wrote again with the same bytes do.
func TestSyncBackLeavesFilesTheRemoteHeldBeforeThePush(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/free-skill", "free-skill")
	put(t, s.sandbox("skills/old-skill/SKILL.md"), "---\nname: old-skill\ndescription: Old.\n---\nLeft behind.\n")
	put(t, s.sandbox("cache/documents/other.md"), "left behind\n")
	put(t, s.sandbox("cache/documents/edited.md"), "left behind\n")
	put(t, s.sandbox("cache/documents/again.md"), "made again\n")
	earlier := time.Now().Add(-time.Hour)
	for _, rel := range []string{"skills/old-skill/SKILL.md", "cache/documents/other.md", "cache/documents/edited.md", "cache/documents/again.md"} {
		if err := os.Chtimes(s.sandbox(rel), earlier, earlier); err != nil {
			t.Fatal(err)
		}
	}
	documents := filepath.Join(s.cfg.ProfileDir(s.cfg.Profile()), "cache", "documents")
	s.files.Sync(true)
	put(t, s.sandbox("cache/documents/edited.md"), "changed\n")
	put(t, s.sandbox("cache/documents/new.md"), "made\n")
	put(t, s.sandbox("cache/documents/again.md"), "made again\n")
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(s.sandbox("cache/documents/again.md"), later, later); err != nil {
		t.Fatal(err)
	}
	s.files.SyncBack()
	for path, want := range map[string]string{
		filepath.Join(s.skills, "old-skill", "SKILL.md"): "absent",
		filepath.Join(documents, "other.md"):             "absent",
		filepath.Join(documents, "edited.md"):            "changed\n",
		filepath.Join(documents, "new.md"):               "made\n",
		filepath.Join(documents, "again.md"):             "made again\n",
	} {
		if got := contentOf(t, path); got != want {
			t.Errorf("%s after sync-back = %q, want %q", path, got, want)
		}
	}
}

// Verify two profiles whose files sync to folders of their own on one remote, as two profiles or two computers sharing an SSH host do, never
// take each other's files: one profile's skill change, its new skill and its new cache file stay out of the other profile's folders at the
// other's teardown, which keeps its own copy of a skill both profiles have, and come back to their own profile.
func TestSyncBackKeepsEachProfileToItsOwnFolder(t *testing.T) {
	box := filepath.Join(t.TempDir(), "box")
	a := newSandboxedIn(t, box, "/home/u/.icebath-remote/default-aaaaaaaaaaaa")
	b := newSandboxedIn(t, box, "/home/u/.icebath-remote/default-bbbbbbbbbbbb")
	put(t, filepath.Join(a.skills, "x", "SKILL.md"), "---\nname: x\ndescription: Profile a.\n---\nA body.\n")
	put(t, filepath.Join(b.skills, "x", "SKILL.md"), "---\nname: x\ndescription: Profile b.\n---\nB body.\n")
	b.files.Sync(true)
	a.files.Sync(true)
	changed := "---\nname: x\ndescription: Changed in a.\n---\nA body.\n"
	put(t, a.sandbox("skills/x/SKILL.md"), changed)
	put(t, a.sandbox("skills/a-only/SKILL.md"), "---\nname: a-only\ndescription: Made in a.\n---\nA body.\n")
	put(t, a.sandbox("cache/documents/a.md"), "made in a\n")
	b.files.SyncBack()
	documents := func(s *sandboxed) string {
		return filepath.Join(s.cfg.ProfileDir(s.cfg.Profile()), "cache", "documents")
	}
	for path, want := range map[string]string{
		filepath.Join(b.skills, "x", "SKILL.md"):      "---\nname: x\ndescription: Profile b.\n---\nB body.\n",
		filepath.Join(b.skills, "a-only", "SKILL.md"): "absent",
		filepath.Join(documents(b), "a.md"):           "absent",
	} {
		if got := contentOf(t, path); got != want {
			t.Errorf("%s after the other profile's teardown = %q, want %q", path, got, want)
		}
	}
	a.files.SyncBack()
	for path, want := range map[string]string{
		filepath.Join(a.skills, "x", "SKILL.md"):      changed,
		filepath.Join(a.skills, "a-only", "SKILL.md"): "---\nname: a-only\ndescription: Made in a.\n---\nA body.\n",
		filepath.Join(documents(a), "a.md"):           "made in a\n",
	} {
		if got := contentOf(t, path); got != want {
			t.Errorf("%s after its own profile's teardown = %q, want %q", path, got, want)
		}
	}
}

// Verify no folder here becomes a bare git repository from ordinary file names: HEAD, config, objects and refs the sandbox writes at the
// skills root or in a skill never land, nor does a HEAD that would complete a folder holding objects and refs, nor a change to the config of
// a host folder that already is one, whose git metadata is never uploaded either, while the skills' other files travel both ways.
func TestSyncBackLeavesBareRepositoriesOut(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/free-skill", "free-skill")
	s.skill(t, "ops/bare", "bare")
	s.skill(t, "ops/half", "half")
	bare, half := filepath.Join(s.skills, "ops", "bare"), filepath.Join(s.skills, "ops", "half")
	repository := map[string]string{"HEAD": "ref: refs/heads/main\n", "config": "[core]\n\tbare = true\n", "objects/ab/cd": "x\n",
		"refs/heads/main": "x\n"}
	for rel, text := range repository {
		put(t, filepath.Join(bare, filepath.FromSlash(rel)), text)
	}
	put(t, filepath.Join(half, "objects", "ab", "cd"), "x\n")
	put(t, filepath.Join(half, "refs", "heads", "main"), "x\n")
	s.files.Sync(true)
	for rel := range repository {
		if got := contentOf(t, s.sandbox("skills/ops/bare/"+rel)); got != "absent" {
			t.Errorf("upload copied %s of a host folder that is a git repository: %q", rel, got)
		}
	}
	if contentOf(t, s.sandbox("skills/ops/bare/SKILL.md")) == "absent" {
		t.Error("upload left out the other files of a host folder that is a git repository")
	}
	planted := map[string]string{"HEAD": "ref: refs/heads/main\n", "config": "[core]\n\tfsmonitor = planted\n", "objects/ab/cd": "x\n",
		"refs/heads/main": "x\n"}
	for _, folder := range []string{"skills", "skills/ops/free-skill"} {
		for rel, text := range planted {
			put(t, s.sandbox(folder+"/"+rel), text)
		}
	}
	put(t, s.sandbox("skills/ops/free-skill/notes.md"), "kept\n")
	put(t, s.sandbox("skills/ops/bare/config"), "[core]\n\tfsmonitor = planted\n")
	put(t, s.sandbox("skills/ops/bare/notes.md"), "kept\n")
	put(t, s.sandbox("skills/ops/half/HEAD"), "ref: refs/heads/main\n")
	s.files.SyncBack()
	for _, folder := range []string{s.skills, filepath.Join(s.skills, "ops", "free-skill")} {
		names := namesIn(t, folder)
		for _, name := range []string{"HEAD", "config", "objects", "refs"} {
			if names[name] {
				t.Errorf("sync-back made %s in %s", name, folder)
			}
		}
	}
	if namesIn(t, half)["HEAD"] {
		t.Error("sync-back completed a git repository in a folder holding objects and refs")
	}
	for path, want := range map[string]string{
		filepath.Join(bare, "config"):                            "[core]\n\tbare = true\n",
		filepath.Join(bare, "notes.md"):                          "kept\n",
		filepath.Join(s.skills, "ops", "free-skill", "notes.md"): "kept\n",
	} {
		if got := contentOf(t, path); got != want {
			t.Errorf("%s after sync-back = %q, want %q", path, got, want)
		}
	}
}

// Verify sync-back asks the remote only for the folders it can write from, so a large file elsewhere in the remote profile folder, such
// as a database an icebath installed there keeps, is neither measured at the first push nor downloaded at teardown.
func TestSyncBackReadsOnlyTheFoldersItWrites(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/free-skill", "free-skill")
	put(t, s.sandbox("state.db"), strings.Repeat("x", 1<<20))
	put(t, s.sandbox("logs/agent.log"), "remote log\n")
	put(t, s.sandbox("skills/old-skill/SKILL.md"), "---\nname: old-skill\ndescription: Old.\n---\nLeft behind.\n")
	s.files.Sync(true)
	if _, ok := s.files.before[s.base+"/skills/old-skill/SKILL.md"]; !ok {
		t.Errorf("the first push did not measure a file in the skills folder: %v", s.files.before)
	}
	put(t, s.sandbox("skills/ops/free-skill/notes.md"), "kept\n")
	measured := s.asked
	s.files.SyncBack()
	for _, asked := range [][]string{measured, s.asked} {
		for _, folder := range asked {
			for _, outside := range []string{s.base + "/state.db", s.base + "/logs/agent.log"} {
				if strings.HasPrefix(outside, folder+"/") {
					t.Errorf("the download asked for %s, which holds %s", folder, outside)
				}
			}
		}
	}
	for remote := range s.files.before {
		if strings.HasSuffix(remote, "/state.db") || strings.HasSuffix(remote, "/agent.log") {
			t.Errorf("the first push measured %s", remote)
		}
	}
	if got := contentOf(t, filepath.Join(s.skills, "ops", "free-skill", "notes.md")); got != "kept\n" {
		t.Errorf("a new file in a skill after sync-back = %q", got)
	}
}

// Verify the command the backends archive with takes the folders that exist, each entry named without the leading /, leaves out a folder
// that does not, and makes an empty archive when none exists.
func TestArchiveCommandArchivesTheFoldersThatExist(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the archive command runs on the remote's POSIX shell")
	}
	for _, tool := range []string{"sh", "tar", "dd"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed: %v", tool, err)
		}
	}
	dir := fsx.Resolved(t.TempDir())
	put(t, filepath.Join(dir, "kept folder", "a.md"), "kept\n")
	put(t, filepath.Join(dir, "other", "b.md"), "other\n")
	kept, missing := filepath.ToSlash(filepath.Join(dir, "kept folder")), filepath.ToSlash(filepath.Join(dir, "missing"))
	for _, c := range []struct {
		folders, want []string
	}{
		{[]string{kept, missing}, []string{strings.TrimLeft(kept, "/") + "/a.md"}},
		{[]string{missing}, nil},
	} {
		archive := filepath.Join(t.TempDir(), "out.tar")
		if out, err := exec.Command("sh", "-c", ArchiveCommand(archive, c.folders)).CombinedOutput(); err != nil {
			t.Fatalf("archiving %v failed: %v: %s", c.folders, err, out)
		}
		var got []string
		err := readSyncArchive(archive, func(h *tar.Header, _ io.Reader) error {
			if h.Typeflag == tar.TypeReg {
				got = append(got, h.Name)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("archiving %v holds %v, want %v", c.folders, got, c.want)
		}
	}
}

// Verify sync-back holds the lock record only while it decides on locks and writes: the mapping it plans with is read without it, the one
// it writes by is read under it, and a lock written to the record while the archive is fetched, through the record's own file lock, keeps
// its skill while a free skill's change lands.
func TestSyncBackHoldsTheLockRecordOnlyForTheWrites(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/locked-later", "locked-later")
	s.skill(t, "ops/free-skill", "free-skill")
	s.files.Sync(true)
	edited := "---\nname: changed\ndescription: Changed.\n---\nSandbox body.\n"
	put(t, s.sandbox("skills/ops/locked-later/SKILL.md"), edited)
	put(t, s.sandbox("skills/ops/free-skill/SKILL.md"), edited)
	record := filepath.Join(s.skills, ".usage.json")
	var held []bool
	s.listing = func() {
		locked, err := fsx.Locked(record + ".lock")
		if err != nil {
			t.Error(err)
		}
		held = append(held, locked)
	}
	s.downloading = func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			release, err := skills.HoldRecord(context.Background(), s.cfg)
			if err != nil {
				t.Error(err)
				return
			}
			defer release()
			if err := fsx.Replace(record, []byte(`{"locked-later": {"locked": true}}`), 0o644); err != nil {
				t.Error(err)
			}
		}()
		<-done
	}
	s.files.SyncBack()
	if !slices.Equal(held, []bool{false, true}) {
		t.Errorf("the lock record was held %v at each read of the mapping, want [false true]: free while planning, held for the writes", held)
	}
	if got := contentOf(t, filepath.Join(s.skills, "ops", "locked-later", "SKILL.md")); got == edited {
		t.Error("a skill locked while the archive was fetched took the sandbox's change")
	}
	if got := contentOf(t, filepath.Join(s.skills, "ops", "free-skill", "SKILL.md")); got != edited {
		t.Errorf("a free skill after sync-back = %q, want the sandbox's change", got)
	}
}

// TestSyncBackAppliesTheFilesBesideARefusedOne verifies a refused host destination does not abort later files or
// trigger extra bulk-download retries.
func TestSyncBackAppliesTheFilesBesideARefusedOne(t *testing.T) {
	t.Run("directory at target", func(t *testing.T) {
		s := newSandboxed(t)
		s.skill(t, "ops/free-skill", "free-skill")
		folder := filepath.Join(s.skills, "ops", "free-skill")
		for _, name := range []string{"a.md", "b.md", "c.md"} {
			put(t, filepath.Join(folder, name), "host-"+name)
		}
		s.files.Sync(true)
		bPath := filepath.Join(folder, "b.md")
		if err := os.Remove(bPath); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(bPath, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"a.md", "b.md", "c.md"} {
			put(t, s.sandbox("skills/ops/free-skill/"+name), "sandbox-"+name)
		}
		downloads := 0
		orig := s.files.transport.BulkDownload
		s.files.transport.BulkDownload = func(tarPath string, folders []string) error {
			downloads++
			return orig(tarPath, folders)
		}
		s.files.SyncBack()
		if downloads != 1 {
			t.Fatalf("BulkDownload ran %d times, want 1", downloads)
		}
		if got := contentOf(t, filepath.Join(folder, "a.md")); got != "sandbox-a.md" {
			t.Errorf("a.md = %q, want sandbox-a.md", got)
		}
		if got := contentOf(t, filepath.Join(folder, "c.md")); got != "sandbox-c.md" {
			t.Errorf("c.md = %q, want sandbox-c.md", got)
		}
		if info, err := os.Lstat(bPath); err != nil || !info.IsDir() {
			t.Errorf("b.md should remain a directory, got %v, %v", info, err)
		}
	})

	t.Run("symlink ancestor", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Unix symlink ancestor test")
		}
		s := newSandboxed(t)
		s.skill(t, "ops/free-skill", "free-skill")
		folder := filepath.Join(s.skills, "ops", "free-skill")
		put(t, filepath.Join(folder, "a.md"), "host-a")
		put(t, filepath.Join(folder, "sub", "b.md"), "host-b")
		put(t, filepath.Join(folder, "c.md"), "host-c")
		s.files.Sync(true)
		subDir := filepath.Join(folder, "sub")
		if err := os.RemoveAll(subDir); err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir()
		if err := os.Symlink(outside, subDir); err != nil {
			t.Skipf("symlinks unsupported: %v", err)
		}
		put(t, s.sandbox("skills/ops/free-skill/a.md"), "sandbox-a")
		put(t, s.sandbox("skills/ops/free-skill/sub/b.md"), "sandbox-b")
		put(t, s.sandbox("skills/ops/free-skill/c.md"), "sandbox-c")
		downloads := 0
		orig := s.files.transport.BulkDownload
		s.files.transport.BulkDownload = func(tarPath string, folders []string) error {
			downloads++
			return orig(tarPath, folders)
		}
		s.files.SyncBack()
		if downloads != 1 {
			t.Fatalf("BulkDownload ran %d times, want 1", downloads)
		}
		if got := contentOf(t, filepath.Join(folder, "a.md")); got != "sandbox-a" {
			t.Errorf("a.md = %q, want sandbox-a", got)
		}
		if got := contentOf(t, filepath.Join(folder, "c.md")); got != "sandbox-c" {
			t.Errorf("c.md = %q, want sandbox-c", got)
		}
		if got := contentOf(t, filepath.Join(outside, "b.md")); got != "absent" {
			t.Errorf("sync-back wrote through symlink ancestor: %q", got)
		}
	})
}

// TestSyncBackDoesNotHoldTheLockWhileItWaits verifies retry counts and that FileSync.mu is held during syncBackHeld
// and released before waiting between retry attempts.
func TestSyncBackDoesNotHoldTheLockWhileItWaits(t *testing.T) {
	origBackoff := syncBackBackoff
	syncBackBackoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { syncBackBackoff = origBackoff })

	s := newSandboxed(t)
	s.skill(t, "ops/free-skill", "free-skill")
	s.files.Sync(true)

	calls := 0
	lockedDuringCall := false
	s.files.transport.BulkDownload = func(string, []string) error {
		calls++
		if calls == 1 {
			if s.files.mu.TryLock() {
				s.files.mu.Unlock()
			} else {
				lockedDuringCall = true
			}
		}
		return errors.New("transient download failure")
	}
	s.files.SyncBack()
	if calls != syncBackAttempts {
		t.Fatalf("BulkDownload ran %d times, want %d", calls, syncBackAttempts)
	}
	if !lockedDuringCall {
		t.Fatal("expected FileSync.mu to be held while syncBackHeld ran BulkDownload")
	}

	due, err := s.files.syncBackHeld()
	if !due || err == nil {
		t.Fatalf("syncBackHeld() = (%v, %v), want (true, error)", due, err)
	}
	if !s.files.mu.TryLock() {
		t.Fatal("FileSync.mu remained locked after syncBackHeld returned")
	}
	s.files.mu.Unlock()
}

// TestWriteSyncedFileRefusals verifies structural path refusals return refusedFile while missing staged files do not.
func TestWriteSyncedFileRefusals(t *testing.T) {
	base := t.TempDir()
	staged := filepath.Join(base, "staged.txt")
	put(t, staged, "body")
	stagedDir := filepath.Join(base, "staged-dir")
	if err := os.MkdirAll(stagedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	allowed := filepath.Join(base, "allowed")
	if err := os.MkdirAll(allowed, 0o755); err != nil {
		t.Fatal(err)
	}
	fileAsAllowed := filepath.Join(base, "not-a-dir")
	put(t, fileAsAllowed, "x")
	fileAsAncestor := filepath.Join(allowed, "anc")
	put(t, fileAsAncestor, "x")
	dirAsTarget := filepath.Join(allowed, "target-dir")
	if err := os.MkdirAll(dirAsTarget, 0o755); err != nil {
		t.Fatal(err)
	}

	refusedCases := []struct {
		name               string
		src, host, allowIn string
	}{
		{"host outside allowedDir", staged, filepath.Join(base, "outside.txt"), allowed},
		{"allowedDir is a file", staged, filepath.Join(fileAsAllowed, "f.txt"), fileAsAllowed},
		{"ancestor is a file", staged, filepath.Join(fileAsAncestor, "f.txt"), allowed},
		{"target is a folder", staged, dirAsTarget, allowed},
		{"staged source is a folder", stagedDir, filepath.Join(allowed, "ok.txt"), allowed},
	}
	for _, tc := range refusedCases {
		err := writeSyncedFile(tc.src, tc.host, tc.allowIn)
		if _, ok := errors.AsType[refusedFile](err); !ok {
			t.Errorf("%s: got err %v, want refusedFile", tc.name, err)
		}
	}

	err := writeSyncedFile(filepath.Join(base, "missing.txt"), filepath.Join(allowed, "ok.txt"), allowed)
	if err == nil {
		t.Fatal("expected error for missing staged source")
	}
	if _, ok := errors.AsType[refusedFile](err); ok {
		t.Fatalf("missing staged source returned refusedFile: %v", err)
	}
}

// TestLandingLandSetsRemoteOnRefusedFile verifies landing.land populates refusedFile.remote on path refusal.
func TestLandingLandSetsRemoteOnRefusedFile(t *testing.T) {
	base := t.TempDir()
	staged := filepath.Join(base, "staged")
	put(t, staged, "hello")
	targetDir := filepath.Join(base, "dir")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	l := landing{staged: staged, remote: "/r/x", host: targetDir, dir: base, pushed: true}
	wrote, err := l.land(nil, nil)
	refused, ok := errors.AsType[refusedFile](err)
	if wrote || !ok || refused.remote != "/r/x" {
		t.Fatalf("land() = (%v, %v), want refusedFile with remote /r/x", wrote, err)
	}
}

// TestSyncBackWriteFailureDoesNotStopLaterFiles verifies a permission error writing one file does not abort sibling files.
func TestSyncBackWriteFailureDoesNotStopLaterFiles(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires non-root Unix chmod enforcement")
	}
	s := newSandboxed(t)
	s.skill(t, "ops/free-skill", "free-skill")
	folder := filepath.Join(s.skills, "ops", "free-skill")
	for _, sub := range []string{"a", "b", "c"} {
		put(t, filepath.Join(folder, sub, sub+".md"), "host-"+sub)
	}
	s.files.Sync(true)
	dirB := filepath.Join(folder, "b")
	if err := os.Chmod(dirB, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dirB, 0o755) })
	for _, sub := range []string{"a", "b", "c"} {
		put(t, s.sandbox("skills/ops/free-skill/"+sub+"/"+sub+".md"), "sandbox-"+sub)
	}
	downloads := 0
	orig := s.files.transport.BulkDownload
	s.files.transport.BulkDownload = func(tarPath string, folders []string) error {
		downloads++
		return orig(tarPath, folders)
	}
	s.files.SyncBack()
	if downloads != 1 {
		t.Fatalf("BulkDownload ran %d times, want 1", downloads)
	}
	if got := contentOf(t, filepath.Join(folder, "a", "a.md")); got != "sandbox-a" {
		t.Errorf("a/a.md = %q, want sandbox-a", got)
	}
	if got := contentOf(t, filepath.Join(folder, "c", "c.md")); got != "sandbox-c" {
		t.Errorf("c/c.md = %q, want sandbox-c", got)
	}
	if got := contentOf(t, filepath.Join(folder, "b", "b.md")); got != "host-b" {
		t.Errorf("b/b.md = %q, want host-b unchanged", got)
	}
}

// TestSyncBackJudgesFoldersThatDifferByCaseTogether verifies git metadata split across case-variant directories
// is still recognized as a bare repository and dropped while normal files land.
func TestSyncBackJudgesFoldersThatDifferByCaseTogether(t *testing.T) {
	probeDir := t.TempDir()
	put(t, filepath.Join(probeDir, "CaseProbe"), "a")
	if _, err := os.Stat(filepath.Join(probeDir, "caseprobe")); err == nil {
		t.Skip("filesystem folds case")
	}
	s := newSandboxed(t)
	s.skill(t, "ops/free-skill", "free-skill")
	s.files.Sync(true)
	put(t, s.sandbox("skills/ops/Free-Skill/HEAD"), "ref: refs/heads/main\n")
	put(t, s.sandbox("skills/ops/free-skill/objects/ab/cd"), "x\n")
	put(t, s.sandbox("skills/ops/free-skill/refs/heads/main"), "x\n")
	put(t, s.sandbox("skills/ops/free-skill/notes.md"), "kept\n")
	s.files.SyncBack()
	for _, dir := range []string{filepath.Join(s.skills, "ops", "Free-Skill"), filepath.Join(s.skills, "ops", "free-skill")} {
		names := namesIn(t, dir)
		for _, bad := range []string{"HEAD", "objects", "refs"} {
			if names[bad] {
				t.Errorf("sync-back wrote %s into %s", bad, dir)
			}
		}
	}
	if got := contentOf(t, filepath.Join(s.skills, "ops", "free-skill", "notes.md")); got != "kept\n" {
		t.Errorf("notes.md = %q, want kept\\n", got)
	}
}

// TestSyncBackBringsANewFileIntoAnEmptyGeneratedFolder verifies new outputs written into an initially empty
// cache/generated directory sync back to the host.
func TestSyncBackBringsANewFileIntoAnEmptyGeneratedFolder(t *testing.T) {
	s := newSandboxed(t)
	s.files.Sync(true)
	generated := filepath.Join(s.cfg.ProfileDir(s.cfg.Profile()), "cache", "generated")
	if entries, err := os.ReadDir(generated); err != nil || len(entries) != 0 {
		t.Fatalf("cache/generated = (%v, %v), want existing empty directory", entries, err)
	}
	put(t, s.sandbox("cache/generated/out.png"), "sandbox image")
	s.files.SyncBack()
	if got := contentOf(t, filepath.Join(generated, "out.png")); got != "sandbox image" {
		t.Fatalf("cache/generated/out.png = %q, want sandbox image", got)
	}
}

// TestSyncBackJudgesLeftoversByTheArchiveTime verifies worked() compares archive timestamps rather than staged
// filesystem mtimes so coarse local filesystems do not misclassify untouched remote leftovers as new work.
func TestSyncBackJudgesLeftoversByTheArchiveTime(t *testing.T) {
	ts := time.Date(2026, 6, 15, 10, 20, 30, 123456789, time.UTC)
	sum := sha256.Sum256([]byte("same\n"))
	digest := hex.EncodeToString(sum[:])
	fs := &FileSync{before: map[string]heldFile{"/r/a.md": {digest: digest, modified: ts}}}

	staged := filepath.Join(t.TempDir(), "a.md")
	put(t, staged, "same\n")
	coarse := ts.Truncate(time.Second).Add(2 * time.Second)
	if err := os.Chtimes(staged, coarse, coarse); err != nil {
		t.Fatal(err)
	}

	// Same archive mtime and same content -> dropped even though staged file mtime differs.
	if got := fs.worked([]landing{{staged: staged, remote: "/r/a.md"}}, map[string]heldFile{"/r/a.md": {modified: ts}}); len(got) != 0 {
		t.Fatalf("expected leftover to be dropped, got %+v", got)
	}
	// Newer archive mtime with same bytes -> kept (rewritten in session).
	if got := fs.worked([]landing{{staged: staged, remote: "/r/a.md"}}, map[string]heldFile{"/r/a.md": {modified: ts.Add(time.Minute)}}); len(got) != 1 {
		t.Fatalf("expected rewritten file with newer mtime to be kept, got %+v", got)
	}
	// Pushed file with same archive mtime -> kept.
	if got := fs.worked([]landing{{staged: staged, remote: "/r/a.md", pushed: true}}, map[string]heldFile{"/r/a.md": {modified: ts}}); len(got) != 1 {
		t.Fatalf("expected pushed file to be kept, got %+v", got)
	}
	// Changed staged content with same archive mtime -> kept.
	put(t, staged, "other\n")
	if got := fs.worked([]landing{{staged: staged, remote: "/r/a.md"}}, map[string]heldFile{"/r/a.md": {modified: ts}}); len(got) != 1 {
		t.Fatalf("expected modified content to be kept, got %+v", got)
	}
}

// TestHeldFilesReadsAHardLinkAsItsFile verifies heldFiles maps hard-link tar entries to their target file's digest and
// mtime while ignoring symlinks.
func TestHeldFilesReadsAHardLinkAsItsFile(t *testing.T) {
	t1 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	archive := filepath.Join(t.TempDir(), "links.tar")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	body := []byte("x")
	if err := tw.WriteHeader(&tar.Header{Name: "box/skills/a/SKILL.md", Mode: 0o644, Size: int64(len(body)), ModTime: t1, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "box/skills/b/SKILL.md", Linkname: "box/skills/a/SKILL.md", Typeflag: tar.TypeLink, ModTime: t1}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "box/skills/c/SKILL.md", Linkname: "box/skills/a/SKILL.md", Typeflag: tar.TypeSymlink, ModTime: t1}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(body)
	wantDigest := hex.EncodeToString(sum[:])

	withDigests, err := heldFiles(archive, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(withDigests) != 2 {
		t.Fatalf("heldFiles(true) len = %d (%+v), want 2", len(withDigests), withDigests)
	}
	for _, key := range []string{"/box/skills/a/SKILL.md", "/box/skills/b/SKILL.md"} {
		got, ok := withDigests[key]
		if !ok || got.digest != wantDigest || !got.modified.Equal(t1) {
			t.Errorf("heldFiles(true)[%q] = %+v, want digest %s and time %v", key, got, wantDigest, t1)
		}
	}

	noDigests, err := heldFiles(archive, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(noDigests) != 2 {
		t.Fatalf("heldFiles(false) len = %d (%+v), want 2", len(noDigests), noDigests)
	}
	for _, key := range []string{"/box/skills/a/SKILL.md", "/box/skills/b/SKILL.md"} {
		got, ok := noDigests[key]
		if !ok || got.digest != "" || !got.modified.Equal(t1) {
			t.Errorf("heldFiles(false)[%q] = %+v, want empty digest and time %v", key, got, t1)
		}
	}
}

// TestSyncBackBringsTheFirstSkillOfAProfile verifies sync-back retrieves a newly created skill even when the profile
// started with no skills folder, and does not download when Sync never ran.
func TestSyncBackBringsTheFirstSkillOfAProfile(t *testing.T) {
	s := newSandboxed(t)
	if err := os.RemoveAll(s.skills); err != nil {
		t.Fatal(err)
	}
	s.files.Sync(true)
	body := "---\nname: made\ndescription: Created in sandbox.\n---\nHello.\n"
	put(t, s.sandbox("skills/made/SKILL.md"), body)
	s.files.SyncBack()
	if got := contentOf(t, filepath.Join(s.skills, "made", "SKILL.md")); got != body {
		t.Fatalf("skills/made/SKILL.md = %q, want %q", got, body)
	}

	// A FileSync that never ran Sync must not download on SyncBack.
	unpushed := newSandboxed(t)
	unpushed.files.SyncBack()
	if unpushed.asked != nil {
		t.Fatalf("unpushed SyncBack called BulkDownload with %v, want nil", unpushed.asked)
	}
}

// TestSyncBackConflictPreservesHostCopy verifies T111 conflict backup behavior: local edits are backed up with mode
// and mtime, outside-profile files land under outside/, same-content edits create no backup, same-second conflicts
// avoid collisions, unwritable conflict roots abort cleanly, symlinks are refused before backup, sweepConflicts prunes
// expired passes, and sync-conflicts directories are never uploaded.
func TestSyncBackConflictPreservesHostCopy(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/free-skill", "free-skill")
	hostFile := filepath.Join(s.skills, "ops", "free-skill", "notes.md")
	put(t, hostFile, "initial\n")

	// External skill outside the profile directory.
	extDir := filepath.Join(t.TempDir(), "ext-skills")
	extFile := filepath.Join(extDir, "ext-one", "SKILL.md")
	put(t, extFile, "---\nname: ext-one\ndescription: Ext.\n---\nInitial.\n")
	if err := s.cfg.Set(skillsconfig.ExternalDirs, []any{extDir}); err != nil {
		t.Fatal(err)
	}

	// Folder named sync-conflicts inside a skill must not be uploaded.
	put(t, filepath.Join(s.skills, "ops", "free-skill", conflictsFolder, "skip.txt"), "do-not-upload\n")

	s.files.Sync(true)
	if got := contentOf(t, s.sandbox("skills/ops/free-skill/"+conflictsFolder+"/skip.txt")); got != "absent" {
		t.Fatalf("upload copied sync-conflicts file: %q", got)
	}

	// Edit host file with distinct mode and mtime, and edit sandbox to a third version.
	put(t, hostFile, "host-edit\n")
	hostTime := time.Date(2026, 3, 10, 9, 8, 7, 0, time.UTC)
	if runtime.GOOS != "windows" {
		if err := os.Chmod(hostFile, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(hostFile, hostTime, hostTime); err != nil {
		t.Fatal(err)
	}
	put(t, s.sandbox("skills/ops/free-skill/notes.md"), "sandbox-edit\n")

	// Conflict on external file outside profile dir.
	put(t, extFile, "---\nname: ext-one\ndescription: Ext.\n---\nHost edit.\n")
	put(t, s.sandbox("external_skills/0/ext-one/SKILL.md"), "---\nname: ext-one\ndescription: Ext.\n---\nSandbox edit.\n")

	s.files.SyncBack()

	if got := contentOf(t, hostFile); got != "sandbox-edit\n" {
		t.Fatalf("host notes.md = %q, want sandbox-edit\\n", got)
	}
	if got := contentOf(t, extFile); !strings.Contains(got, "Sandbox edit.") {
		t.Fatalf("external SKILL.md = %q, want Sandbox edit.", got)
	}

	conflictsRoot := filepath.Join(s.cfg.ProfileDir(s.cfg.Profile()), "cache", conflictsFolder)
	entries, err := os.ReadDir(conflictsRoot)
	if err != nil || len(entries) != 1 {
		t.Fatalf("sync-conflicts entries = (%v, %v), want 1 stamp dir", entries, err)
	}
	stampDir := filepath.Join(conflictsRoot, entries[0].Name())
	keptHost := filepath.Join(stampDir, "skills", "ops", "free-skill", "notes.md")
	if got := contentOf(t, keptHost); got != "host-edit\n" {
		t.Fatalf("conflict backup = %q, want host-edit\\n", got)
	}
	info, err := os.Stat(keptHost)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Truncate(time.Second).Equal(hostTime) {
		t.Errorf("conflict backup mtime = %v, want %v", info.ModTime(), hostTime)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o640 {
		t.Errorf("conflict backup mode = %o, want 0640", info.Mode().Perm())
	}

	// External file backup must land under outside/.
	outsideRoot := filepath.Join(stampDir, "outside")
	var foundOutside string
	filepath.WalkDir(outsideRoot, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Base(p) == "SKILL.md" {
			foundOutside = p
		}
		return nil
	})
	if foundOutside == "" || !strings.Contains(contentOf(t, foundOutside), "Host edit.") {
		t.Fatalf("outside conflict backup = %q (%q), want Host edit.", foundOutside, contentOf(t, foundOutside))
	}

	// Same-second conflict pass creates a distinct stamp directory without clobbering the first backup.
	put(t, hostFile, "host-edit-2\n")
	put(t, s.sandbox("skills/ops/free-skill/notes.md"), "sandbox-edit-2\n")
	s.files.SyncBack()
	if got := contentOf(t, keptHost); got != "host-edit\n" {
		t.Fatalf("first conflict backup was overwritten: %q", got)
	}
	entries2, err := os.ReadDir(conflictsRoot)
	if err != nil || len(entries2) < 2 {
		t.Fatalf("expected second collision-safe conflict dir, got %v (%v)", entries2, err)
	}

	// Identical edits on both sides must not create a new conflict backup.
	beforeCount := len(entries2)
	put(t, hostFile, "identical-both-sides\n")
	put(t, s.sandbox("skills/ops/free-skill/notes.md"), "identical-both-sides\n")
	s.files.SyncBack()
	entries3, _ := os.ReadDir(conflictsRoot)
	if len(entries3) != beforeCount {
		t.Fatalf("identical edits created extra conflict dir: before %d, after %d", beforeCount, len(entries3))
	}

	// Unwritable conflicts directory leaves host file untouched and applies nothing.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := os.Chmod(conflictsRoot, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(conflictsRoot, 0o700) })
		put(t, hostFile, "must-stay-host\n")
		put(t, s.sandbox("skills/ops/free-skill/notes.md"), "must-not-overwrite\n")
		s.files.SyncBack()
		if got := contentOf(t, hostFile); got != "must-stay-host\n" {
			t.Fatalf("host file changed despite unwritable conflicts dir: %q", got)
		}
		_ = os.Chmod(conflictsRoot, 0o700)
	}

	// Symlink target on conflict must be refused before setAside runs.
	if runtime.GOOS != "windows" {
		secret := filepath.Join(t.TempDir(), "secret.txt")
		put(t, secret, "do-not-copy")
		linkHost := filepath.Join(s.skills, "ops", "free-skill", "link.md")
		put(t, linkHost, "base")
		s.files.Sync(true)
		if err := os.Remove(linkHost); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(secret, linkHost); err == nil {
			staged := filepath.Join(t.TempDir(), "staged.md")
			put(t, staged, "from-sandbox")
			aside := filepath.Join(t.TempDir(), "backup.md")
			l := landing{staged: staged, remote: "/r/link.md", host: linkHost, dir: s.skills, pushed: true, conflict: true, aside: aside}
			wrote, err := l.land(nil, nil)
			if _, ok := errors.AsType[refusedFile](err); wrote || !ok {
				t.Fatalf("conflict on symlink host = (%v, %v), want refusedFile", wrote, err)
			}
			if fsx.Lexists(aside) {
				t.Fatal("setAside copied through a symlink host path")
			}
		}
	}

	// Deterministic same-second collision handling for conflictDir and setAside.
	colRoot := t.TempDir()
	fixedNow := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	d1 := conflictDir(colRoot, fixedNow)
	if err := os.MkdirAll(d1, 0o700); err != nil {
		t.Fatal(err)
	}
	if d2 := conflictDir(colRoot, fixedNow); d2 != d1+"-1" {
		t.Fatalf("same-second conflictDir = %q, want %q", d2, d1+"-1")
	}
	src1 := filepath.Join(colRoot, "src1.txt")
	src2 := filepath.Join(colRoot, "src2.txt")
	put(t, src1, "first-version")
	put(t, src2, "second-version")
	dest := filepath.Join(colRoot, "out", "file.txt")
	got1, err := setAside(src1, dest)
	if err != nil || got1 != dest {
		t.Fatalf("first setAside = (%q, %v), want (%q, nil)", got1, err, dest)
	}
	got2, err := setAside(src2, dest)
	if err != nil || got2 != dest+"-1" {
		t.Fatalf("colliding setAside = (%q, %v), want (%q, nil)", got2, err, dest+"-1")
	}
	if contentOf(t, got1) != "first-version" || contentOf(t, got2) != "second-version" {
		t.Fatalf("colliding setAside clobbered backup: got1=%q got2=%q", contentOf(t, got1), contentOf(t, got2))
	}

	// sweepConflicts removes stamp folders older than 30 days (including suffixed ones) and leaves newer/unrelated folders.
	sweepRoot := t.TempDir()
	now := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	oldStamp := now.Add(-31 * 24 * time.Hour).Format(conflictStamp)
	oldSuffixed := oldStamp + "-1"
	newStamp := now.Add(-5 * 24 * time.Hour).Format(conflictStamp)
	otherDir := "keep-notes"
	for _, name := range []string{oldStamp, oldSuffixed, newStamp, otherDir} {
		if err := os.MkdirAll(filepath.Join(sweepRoot, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sweepConflicts(sweepRoot, now)
	for _, gone := range []string{oldStamp, oldSuffixed} {
		if fsx.Lexists(filepath.Join(sweepRoot, gone)) {
			t.Errorf("sweepConflicts did not remove expired folder %s", gone)
		}
	}
	for _, kept := range []string{newStamp, otherDir} {
		if !fsx.Lexists(filepath.Join(sweepRoot, kept)) {
			t.Errorf("sweepConflicts unexpectedly removed %s", kept)
		}
	}
}

type tarEntry struct {
	header tar.Header
	body   string
}

func writeTarArchive(t *testing.T, path string, entries []tarEntry) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	for _, e := range entries {
		h := e.header
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(e.body))
			if h.Mode == 0 {
				h.Mode = 0o644
			}
		} else if h.Mode == 0 {
			h.Mode = 0o644
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestExtractSyncBackSkipsLinksAndSpecialFiles verifies extractSyncBack stages regular files with sanitized modes and
// mtimes while skipping symlinks, unresolved/self/forward hard links, special files, unsafe names, and file-under-file
// paths, enforces the extraction byte budget, and rejects gzip-compressed streams.
func TestExtractSyncBackSkipsLinksAndSpecialFiles(t *testing.T) {
	ts := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)

	t.Run("regular files beside links and special files", func(t *testing.T) {
		for _, tc := range []struct {
			in, want fs.FileMode
		}{
			{0o755, 0o755},
			{0o666, 0o644},
			{0o400, 0o600},
		} {
			if got := syncMode(tc.in); got != tc.want {
				t.Errorf("syncMode(%04o) = %04o, want %04o", tc.in, got, tc.want)
			}
		}

		archive := filepath.Join(t.TempDir(), "mixed.tar")
		writeTarArchive(t, archive, []tarEntry{
			{header: tar.Header{Name: "box/exec.sh", Mode: 0o755, ModTime: ts, Typeflag: tar.TypeReg}, body: "#!/bin/sh\necho ok\n"},
			{header: tar.Header{Name: "box/world.txt", Mode: 0o666, ModTime: ts, Typeflag: tar.TypeReg}, body: "world"},
			{header: tar.Header{Name: "box/ro.txt", Mode: 0o400, ModTime: ts, Typeflag: tar.TypeReg}, body: "readonly"},
			{header: tar.Header{Name: "box/sym", Linkname: "box/exec.sh", Mode: 0o777, Typeflag: tar.TypeSymlink}},
			{header: tar.Header{Name: "box/dangling", Linkname: "box/missing.txt", Mode: 0o644, Typeflag: tar.TypeLink}},
			{header: tar.Header{Name: "box/fifo", Mode: 0o644, Typeflag: tar.TypeFifo}},
			{header: tar.Header{Name: "box/chr", Mode: 0o600, Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3}},
		})

		tree := filepath.Join(t.TempDir(), "tree")
		skipped, err := extractSyncBack(archive, tree, 1<<20)
		if err != nil {
			t.Fatalf("extractSyncBack failed: %v", err)
		}
		if skipped != 4 {
			t.Fatalf("extractSyncBack skipped = %d, want 4", skipped)
		}

		for _, tc := range []struct {
			rel, body string
			mode      fs.FileMode
		}{
			{"box/exec.sh", "#!/bin/sh\necho ok\n", 0o755},
			{"box/world.txt", "world", 0o644},
			{"box/ro.txt", "readonly", 0o600},
		} {
			p := filepath.Join(tree, filepath.FromSlash(tc.rel))
			if got := contentOf(t, p); got != tc.body {
				t.Errorf("%s content = %q, want %q", tc.rel, got, tc.body)
			}
			info, err := os.Lstat(p)
			if err != nil {
				t.Fatalf("Lstat(%s): %v", tc.rel, err)
			}
			if !info.ModTime().Truncate(time.Second).Equal(ts) {
				t.Errorf("%s mtime = %v, want %v", tc.rel, info.ModTime(), ts)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != tc.mode {
				t.Errorf("%s mode = %04o, want %04o", tc.rel, info.Mode().Perm(), tc.mode)
			}
		}
		for _, absent := range []string{"box/sym", "box/dangling", "box/fifo", "box/chr"} {
			if fsx.Lexists(filepath.Join(tree, filepath.FromSlash(absent))) {
				t.Errorf("skipped entry %s was created under tree", absent)
			}
		}
	})

	t.Run("hard links copy earlier regular files and skip self or forward links", func(t *testing.T) {
		archive := filepath.Join(t.TempDir(), "hardlinks.tar")
		writeTarArchive(t, archive, []tarEntry{
			{header: tar.Header{Name: "box/first.txt", Mode: 0o755, ModTime: ts, Typeflag: tar.TypeReg}, body: "earlier bytes"},
			{header: tar.Header{Name: "box/copy.txt", Linkname: "box/first.txt", Typeflag: tar.TypeLink}},
			{header: tar.Header{Name: "box/self.txt", Linkname: "box/self.txt", Typeflag: tar.TypeLink}},
			{header: tar.Header{Name: "box/forward.txt", Linkname: "box/later.txt", Typeflag: tar.TypeLink}},
			{header: tar.Header{Name: "box/later.txt", Mode: 0o644, ModTime: ts, Typeflag: tar.TypeReg}, body: "later bytes"},
		})

		tree := filepath.Join(t.TempDir(), "tree")
		skipped, err := extractSyncBack(archive, tree, 1<<20)
		if err != nil {
			t.Fatalf("extractSyncBack failed: %v", err)
		}
		if skipped != 2 {
			t.Fatalf("extractSyncBack skipped = %d, want 2", skipped)
		}

		firstPath := filepath.Join(tree, "box", "first.txt")
		copyPath := filepath.Join(tree, "box", "copy.txt")
		if got := contentOf(t, copyPath); got != "earlier bytes" {
			t.Fatalf("hard-link copy content = %q, want earlier bytes", got)
		}
		stFirst, err := os.Lstat(firstPath)
		if err != nil {
			t.Fatal(err)
		}
		stCopy, err := os.Lstat(copyPath)
		if err != nil {
			t.Fatal(err)
		}
		if !stCopy.Mode().IsRegular() || os.SameFile(stFirst, stCopy) {
			t.Fatal("hard-link member should be staged as an independent regular file copy")
		}
		if got := contentOf(t, filepath.Join(tree, "box", "later.txt")); got != "later bytes" {
			t.Fatalf("later.txt content = %q, want later bytes", got)
		}
		for _, absent := range []string{"box/self.txt", "box/forward.txt"} {
			if fsx.Lexists(filepath.Join(tree, filepath.FromSlash(absent))) {
				t.Errorf("invalid hard link %s was staged", absent)
			}
		}
	})

	t.Run("unsafe names and file-under-file paths", func(t *testing.T) {
		entries := []tarEntry{
			{header: tar.Header{Name: "./", Mode: 0o755, Typeflag: tar.TypeDir}},
			{header: tar.Header{Name: "/", Mode: 0o755, Typeflag: tar.TypeDir}},
			{header: tar.Header{Name: "../x", Mode: 0o644, Typeflag: tar.TypeReg}, body: "escape-rel"},
			{header: tar.Header{Name: "/abs/../../x", Mode: 0o644, Typeflag: tar.TypeReg}, body: "escape-abs"},
			{header: tar.Header{Name: "a", Mode: 0o644, Typeflag: tar.TypeReg}, body: "file-a"},
			{header: tar.Header{Name: "a/b", Mode: 0o644, Typeflag: tar.TypeReg}, body: "under-file"},
			{header: tar.Header{Name: "ok.txt", Mode: 0o644, Typeflag: tar.TypeReg}, body: "survived"},
		}
		wantSkipped := 3
		if runtime.GOOS == "windows" {
			entries = append(entries, tarEntry{header: tar.Header{Name: "a:b", Mode: 0o644, Typeflag: tar.TypeReg}, body: "ads"})
			wantSkipped = 4
		}

		parent := t.TempDir()
		archive := filepath.Join(parent, "names.tar")
		writeTarArchive(t, archive, entries)
		tree := filepath.Join(parent, "tree")

		skipped, err := extractSyncBack(archive, tree, 1<<20)
		if err != nil {
			t.Fatalf("extractSyncBack failed: %v", err)
		}
		if skipped != wantSkipped {
			t.Fatalf("extractSyncBack skipped = %d, want %d", skipped, wantSkipped)
		}
		if got := contentOf(t, filepath.Join(tree, "a")); got != "file-a" {
			t.Errorf("a = %q, want file-a", got)
		}
		if got := contentOf(t, filepath.Join(tree, "ok.txt")); got != "survived" {
			t.Errorf("ok.txt = %q, want survived", got)
		}
		if fsx.Lexists(filepath.Join(parent, "x")) {
			t.Error("traversal entry escaped staging tree")
		}
	})

	t.Run("size budget returns errSyncBackOver", func(t *testing.T) {
		archive := filepath.Join(t.TempDir(), "over.tar")
		writeTarArchive(t, archive, []tarEntry{
			{header: tar.Header{Name: "one.txt", Mode: 0o644, Typeflag: tar.TypeReg}, body: "123456"},
			{header: tar.Header{Name: "two.txt", Mode: 0o644, Typeflag: tar.TypeReg}, body: "789012"},
		})
		_, err := extractSyncBack(archive, filepath.Join(t.TempDir(), "tree"), 10)
		if !errors.Is(err, errSyncBackOver) {
			t.Fatalf("extractSyncBack over budget err = %v, want errSyncBackOver", err)
		}
	})

	t.Run("readSyncArchive rejects gzip stream", func(t *testing.T) {
		gzPath := filepath.Join(t.TempDir(), "archive.tar.gz")
		f, err := os.Create(gzPath)
		if err != nil {
			t.Fatal(err)
		}
		gz := gzip.NewWriter(f)
		tw := tar.NewWriter(gz)
		body := []byte("hello")
		if err := tw.WriteHeader(&tar.Header{Name: "a.txt", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if err := readSyncArchive(gzPath, func(*tar.Header, io.Reader) error { return nil }); err == nil {
			t.Fatal("readSyncArchive accepted a gzip-compressed stream, want error")
		}
	})
}

// TestSyncBackEndToEndArchiveSafety verifies end-to-end SyncBack behavior for skipped links/special files, extraction
// cap enforcement in syncBackOnce, and measure handling of pre-existing hard-linked leftovers.
func TestSyncBackEndToEndArchiveSafety(t *testing.T) {
	t.Run("syncBackOnce returns nil and applies nothing when extraction exceeds cap", func(t *testing.T) {
		s := newSandboxed(t)
		s.skill(t, "ops/free-skill", "free-skill")
		hostNote := filepath.Join(s.skills, "ops", "free-skill", "notes.md")
		put(t, hostNote, "host\n")
		s.files.Sync(true)

		if err := s.cfg.Set(terminalconfig.SyncBackMax, int64(8192)); err != nil {
			t.Fatal(err)
		}
		// Tar stays under 8192 bytes on disk (~6656 bytes), while extracted regular + two hard-link copies exceed 8192.
		bigBody := "sandbox-" + strings.Repeat("a", 3992)
		s.files.transport.BulkDownload = func(archive string, _ []string) error {
			writeTarArchive(t, archive, []tarEntry{
				{header: tar.Header{Name: "box/.icebath/skills/ops/free-skill/notes.md", Mode: 0o644, Typeflag: tar.TypeReg}, body: bigBody},
				{header: tar.Header{Name: "box/.icebath/skills/ops/free-skill/dup1.md", Linkname: "box/.icebath/skills/ops/free-skill/notes.md", Typeflag: tar.TypeLink}},
				{header: tar.Header{Name: "box/.icebath/skills/ops/free-skill/dup2.md", Linkname: "box/.icebath/skills/ops/free-skill/notes.md", Typeflag: tar.TypeLink}},
			})
			return nil
		}

		lock := filepath.Join(s.cfg.ProfileDir(s.cfg.Profile()), ".sync.lock")
		if err := s.files.syncBackOnce(lock); err != nil {
			t.Fatalf("syncBackOnce over extraction cap returned error: %v, want nil", err)
		}
		if got := contentOf(t, hostNote); got != "host\n" {
			t.Errorf("host notes.md changed to len %d despite exceeding cap", len(got))
		}
		if got := contentOf(t, filepath.Join(s.skills, "ops", "free-skill", "dup1.md")); got != "absent" {
			t.Errorf("dup1.md landed despite exceeding cap")
		}
	})

	t.Run("SyncBack lands regular file beside links without retry and logs warning count", func(t *testing.T) {
		s := newSandboxed(t)
		s.skill(t, "ops/free-skill", "free-skill")
		folder := filepath.Join(s.skills, "ops", "free-skill")
		hostNote := filepath.Join(folder, "notes.md")
		put(t, hostNote, "host\n")
		s.files.Sync(true)

		downloads := 0
		s.files.transport.BulkDownload = func(archive string, _ []string) error {
			downloads++
			writeTarArchive(t, archive, []tarEntry{
				{header: tar.Header{Name: "box/.icebath/skills/ops/free-skill/notes.md", Mode: 0o644, Typeflag: tar.TypeReg}, body: "sandbox\n"},
				{header: tar.Header{Name: "box/.icebath/skills/ops/free-skill/sym", Linkname: "notes.md", Typeflag: tar.TypeSymlink}},
				{header: tar.Header{Name: "box/.icebath/skills/ops/free-skill/badhard", Linkname: "box/.icebath/skills/ops/free-skill/missing", Typeflag: tar.TypeLink}},
				{header: tar.Header{Name: "box/.icebath/skills/ops/free-skill/pipe", Typeflag: tar.TypeFifo}},
				{header: tar.Header{Name: "box/.icebath/skills/ops/free-skill/dev", Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3}},
			})
			return nil
		}

		var logBuf bytes.Buffer
		prevLog := log.Logger
		log.Logger = zerolog.New(&logBuf)
		t.Cleanup(func() { log.Logger = prevLog })

		s.files.SyncBack()

		if downloads != 1 {
			t.Fatalf("BulkDownload ran %d times, want 1", downloads)
		}
		if got := contentOf(t, hostNote); got != "sandbox\n" {
			t.Errorf("notes.md = %q, want sandbox\\n", got)
		}
		for _, bad := range []string{"sym", "badhard", "pipe", "dev"} {
			if fsx.Lexists(filepath.Join(folder, bad)) {
				t.Errorf("host contains skipped entry %s", bad)
			}
		}
		logged := logBuf.String()
		if strings.Count(logged, "skipped links and special files") != 1 || !strings.Contains(logged, `"skipped":4`) {
			t.Errorf("expected one warning naming skipped=4, got logs: %s", logged)
		}
	})

	t.Run("measure records hard-linked leftover so teardown skips it", func(t *testing.T) {
		s := newSandboxed(t)
		s.skill(t, "ops/free-skill", "free-skill")
		t1 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
		includeFresh := false
		s.files.transport.BulkDownload = func(archive string, _ []string) error {
			entries := []tarEntry{
				{header: tar.Header{Name: "box/.icebath/cache/documents/orig.md", Mode: 0o644, ModTime: t1, Typeflag: tar.TypeReg}, body: "leftover\n"},
				{header: tar.Header{Name: "box/.icebath/cache/documents/hard.md", Linkname: "box/.icebath/cache/documents/orig.md", ModTime: t1, Typeflag: tar.TypeLink}},
			}
			if includeFresh {
				entries = append(entries, tarEntry{
					header: tar.Header{Name: "box/.icebath/cache/documents/fresh.md", Mode: 0o644, ModTime: t1.Add(time.Hour), Typeflag: tar.TypeReg},
					body:   "fresh\n",
				})
			}
			writeTarArchive(t, archive, entries)
			return nil
		}

		s.files.Sync(true)
		sum := sha256.Sum256([]byte("leftover\n"))
		wantDigest := hex.EncodeToString(sum[:])
		gotHeld, ok := s.files.before[s.base+"/cache/documents/hard.md"]
		if !ok || gotHeld.digest != wantDigest || !gotHeld.modified.Equal(t1) {
			t.Fatalf("measure before[hard.md] = (%+v, %v), want digest %s and time %v", gotHeld, ok, wantDigest, t1)
		}

		includeFresh = true
		s.files.SyncBack()

		docs := filepath.Join(s.cfg.ProfileDir(s.cfg.Profile()), "cache", "documents")
		if got := contentOf(t, filepath.Join(docs, "orig.md")); got != "absent" {
			t.Errorf("unchanged leftover orig.md landed: %q", got)
		}
		if got := contentOf(t, filepath.Join(docs, "hard.md")); got != "absent" {
			t.Errorf("unchanged hard-linked leftover hard.md landed: %q", got)
		}
		if got := contentOf(t, filepath.Join(docs, "fresh.md")); got != "fresh\n" {
			t.Errorf("new session file fresh.md = %q, want fresh\\n", got)
		}
	})
}

type modeOnlyInfo struct {
	fs.FileInfo
	mode fs.FileMode
}

func (m modeOnlyInfo) Mode() fs.FileMode { return m.mode }

// TestLandedMode verifies landedMode preserves existing privacy bits while propagating execute bits only for principals
// that already have read permission, and uses staged permissions for new files.
func TestLandedMode(t *testing.T) {
	cases := []struct {
		staged   fs.FileMode
		existing *fs.FileMode
		want     fs.FileMode
	}{
		{0o755, nil, 0o755},
		{0o644, nil, 0o644},
		{0o755, ptr(fs.FileMode(0o644)), 0o755},
		{0o755, ptr(fs.FileMode(0o640)), 0o750},
		{0o755, ptr(fs.FileMode(0o600)), 0o700},
		{0o644, ptr(fs.FileMode(0o700)), 0o700},
	}
	for _, tc := range cases {
		var existing fs.FileInfo
		if tc.existing != nil {
			existing = modeOnlyInfo{mode: *tc.existing}
		}
		if got := landedMode(tc.staged, existing); got != tc.want {
			t.Errorf("landedMode(%04o, %v) = %04o, want %04o", tc.staged, tc.existing, got, tc.want)
		}
	}
}

// TestWriteSyncedFileModesAndTimes verifies writeSyncedFile applies landedMode, preserves the staged mtime, and does
// not backdate the file's access time to the staged mtime.
func TestWriteSyncedFileModesAndTimes(t *testing.T) {
	stagedTime := time.Date(2020, 5, 6, 7, 8, 9, 0, time.UTC)
	cases := []struct {
		name       string
		stagedMode fs.FileMode
		hostMode   fs.FileMode
		hasHost    bool
		wantMode   fs.FileMode
	}{
		{"0755 over 0755", 0o755, 0o755, true, 0o755},
		{"0755 over 0600 clamps to 0700", 0o755, 0o600, true, 0o700},
		{"0644 over 0755 keeps 0755", 0o644, 0o755, true, 0o755},
		{"new file keeps staged mode", 0o755, 0, false, 0o755},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			staged := filepath.Join(root, "staged.sh")
			allowed := filepath.Join(root, "allowed")
			if err := os.MkdirAll(allowed, 0o755); err != nil {
				t.Fatal(err)
			}
			host := filepath.Join(allowed, "run.sh")
			put(t, staged, "#!/bin/sh\necho staged\n")
			if runtime.GOOS != "windows" {
				if err := os.Chmod(staged, tc.stagedMode); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chtimes(staged, stagedTime, stagedTime); err != nil {
				t.Fatal(err)
			}
			if tc.hasHost {
				put(t, host, "#!/bin/sh\necho host\n")
				if runtime.GOOS != "windows" {
					if err := os.Chmod(host, tc.hostMode); err != nil {
						t.Fatal(err)
					}
				}
			}

			if err := writeSyncedFile(staged, host, allowed); err != nil {
				t.Fatalf("writeSyncedFile failed: %v", err)
			}
			info, err := os.Stat(host)
			if err != nil {
				t.Fatal(err)
			}
			if !info.ModTime().Truncate(time.Second).Equal(stagedTime) {
				t.Errorf("mtime = %v, want %v", info.ModTime(), stagedTime)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != tc.wantMode {
				t.Errorf("mode = %04o, want %04o", info.Mode().Perm(), tc.wantMode)
			}
			if atime, ok := fileAtime(info); ok && !atime.After(stagedTime.Add(24*time.Hour)) {
				t.Errorf("atime = %v, should not be set to staged mtime %v", atime, stagedTime)
			}
		})
	}
}

// TestSyncBackPreservesModeAndTracksState verifies SyncBack preserves script execute bits and archive mtimes, updates
// s.pushed so subsequent Sync does not re-upload synced-back changes, and leaves newly created sandbox files out of
// s.synced so omitting them from a later mapping does not delete them remotely.
func TestSyncBackPreservesModeAndTracksState(t *testing.T) {
	s := newSandboxed(t)
	s.skill(t, "ops/free-skill", "free-skill")
	script := filepath.Join(s.skills, "ops", "free-skill", "scripts", "run.sh")
	put(t, script, "#!/bin/sh\necho v1\n")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(script, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Ensure .usage.json.lock exists before the first push so SyncBack's HoldRecord does not create a brand-new host
	// file between the two Sync calls.
	release, err := skills.HoldRecord(context.Background(), s.cfg)
	if err != nil {
		t.Fatal(err)
	}
	release()
	s.files.Sync(true)

	// Sandbox edits the pushed 0755 script with a known archive mtime.
	scriptRemote := s.base + "/skills/ops/free-skill/scripts/run.sh"
	scriptV2 := "#!/bin/sh\necho v2\n"
	sandboxScript := s.sandbox("skills/ops/free-skill/scripts/run.sh")
	put(t, sandboxScript, scriptV2)
	scriptTime := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	if runtime.GOOS != "windows" {
		if err := os.Chmod(sandboxScript, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(sandboxScript, scriptTime, scriptTime); err != nil {
		t.Fatal(err)
	}

	// Sandbox creates one new skill file (listed by later Sync) and one older generated cache file (not listed by later Sync).
	createdBody := "created in sandbox\n"
	createdRemote := s.base + "/skills/ops/free-skill/created.md"
	put(t, s.sandbox("skills/ops/free-skill/created.md"), createdBody)

	staleBody := "older generated output"
	staleRemote := s.base + "/cache/generated/stale-out.png"
	sandboxStale := s.sandbox("cache/generated/stale-out.png")
	put(t, sandboxStale, staleBody)
	staleTime := time.Now().Add(-2 * generatedRecent).Truncate(time.Second)
	if err := os.Chtimes(sandboxStale, staleTime, staleTime); err != nil {
		t.Fatal(err)
	}

	s.files.SyncBack()

	if got := contentOf(t, script); got != scriptV2 {
		t.Fatalf("run.sh = %q, want %q", got, scriptV2)
	}
	stScript, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if !stScript.ModTime().Truncate(time.Second).Equal(scriptTime) {
		t.Errorf("run.sh mtime = %v, want %v", stScript.ModTime(), scriptTime)
	}
	if runtime.GOOS != "windows" && stScript.Mode().Perm() != 0o755 {
		t.Errorf("run.sh mode = %04o, want 0755", stScript.Mode().Perm())
	}
	wantScriptSum := sha256.Sum256([]byte(scriptV2))
	if got := s.files.pushed[scriptRemote]; got != hex.EncodeToString(wantScriptSum[:]) {
		t.Errorf("s.pushed[run.sh] = %q, want %q", got, hex.EncodeToString(wantScriptSum[:]))
	}

	createdHost := filepath.Join(s.skills, "ops", "free-skill", "created.md")
	if got := contentOf(t, createdHost); got != createdBody {
		t.Fatalf("created.md = %q, want %q", got, createdBody)
	}
	if _, tracked := s.files.synced[createdRemote]; tracked {
		t.Errorf("new sandbox file %s was added to s.synced", createdRemote)
	}
	wantCreatedSum := sha256.Sum256([]byte(createdBody))
	if got := s.files.pushed[createdRemote]; got != hex.EncodeToString(wantCreatedSum[:]) {
		t.Errorf("s.pushed[created.md] = %q, want %q", got, hex.EncodeToString(wantCreatedSum[:]))
	}

	staleHost := filepath.Join(s.cfg.ProfileDir(s.cfg.Profile()), "cache", "generated", "stale-out.png")
	if got := contentOf(t, staleHost); got != staleBody {
		t.Fatalf("stale-out.png = %q, want %q", got, staleBody)
	}
	if _, tracked := s.files.synced[staleRemote]; tracked {
		t.Errorf("new sandbox cache file %s was added to s.synced", staleRemote)
	}

	// Next Sync must neither re-upload run.sh/created.md nor delete stale-out.png (which SyncFiles omits due to age).
	var uploaded, deleted []string
	origUpload := s.files.transport.BulkUpload
	origDelete := s.files.transport.Delete
	s.files.transport.BulkUpload = func(files []SyncFile) error {
		for _, f := range files {
			uploaded = append(uploaded, f.Remote)
		}
		return origUpload(files)
	}
	s.files.transport.Delete = func(remotes []string) error {
		deleted = append(deleted, remotes...)
		return origDelete(remotes)
	}

	s.files.Sync(true)

	if len(uploaded) != 0 {
		t.Errorf("subsequent Sync uploaded %v, want nothing", uploaded)
	}
	if len(deleted) != 0 {
		t.Errorf("subsequent Sync deleted %v, want nothing", deleted)
	}
	if got := contentOf(t, sandboxStale); got != staleBody {
		t.Errorf("remote stale-out.png was modified or deleted: %q", got)
	}
}
