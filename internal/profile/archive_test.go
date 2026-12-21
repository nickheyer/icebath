package profile

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Verify Export masks secret values published for the exported profile while leaving other profiles' secrets untouched.
func TestExportMasksTheProfilesHeldValues(t *testing.T) {
	p, cfg, _ := profilesIn(t)
	const work, other = "opaque-work-vault-token-7777", "opaque-default-vault-token-8888"
	notes := "work=" + work + "\nother=" + other + "\n"
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("work"), "notes.md"), []byte(notes), 0o600); err != nil {
		t.Fatal(err)
	}
	redact.Publish("work", redact.SourcesOrigin, map[string]string{"WORK_VAULT_TOKEN": work}, redact.Least)
	redact.Publish(Default, redact.SourcesOrigin, map[string]string{"DEFAULT_VAULT_TOKEN": other}, redact.Least)
	t.Cleanup(func() {
		redact.Forget("work")
		redact.Forget(Default)
	})
	archive, _, err := p.Export("work")
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			t.Fatal("archive missing work/notes.md")
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Name != "work/notes.md" {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if text := string(data); strings.Contains(text, work) || !strings.Contains(text, other) {
			t.Fatalf("exported notes content = %q", text)
		}
		return
	}
}

// Verify Export leaves out the folder where icebath keeps an extension's OAuth sign-in and its other records, a credential store, and
// keeps the extension's own data and a file elsewhere in the profile.
func TestExportLeavesOutWhatIcebathKeepsAboutExtensions(t *testing.T) {
	p, cfg, _ := profilesIn(t)
	for _, file := range []string{"extension-state/sample-a/oauth.json", "extension-state/sample-a/registered.json",
		"extension-data/sample-a/notes.txt", "notes.md"} {
		path := filepath.Join(cfg.ProfileDir("work"), filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("kept\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	archive, _, err := p.Export("work")
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	seen := map[string]bool{}
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		seen[header.Name] = true
		if strings.Contains(header.Name, "extension-state") {
			t.Errorf("the export holds %s", header.Name)
		}
	}
	if !seen["work/extension-data/sample-a/notes.txt"] || !seen["work/notes.md"] {
		t.Errorf("the export holds %v, want the extension's data and the notes", seen)
	}
}

func TestExportRefusesSettingsItCannotStrip(t *testing.T) {
	p, cfg, _ := profilesIn(t)
	broken := []byte("providers:\n\tx: {api_key: plain}\n")
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("work"), "config.yaml"), broken, 0o600); err != nil {
		t.Fatal(err)
	}
	data, _, err := p.Export("work")
	if data != nil {
		t.Fatalf("Export returned %d bytes on broken config.yaml, want nil", len(data))
	}
	val, ok := errors.AsType[*ValueError](err)
	if !ok {
		t.Fatalf("Export error = %v, want *ValueError", err)
	}
	want := "config.yaml in profile work is not valid YAML at line 2, so it cannot be exported without its keys. " +
		"Fix it under Settings files in /settings and export again."
	if val.Error() != want {
		t.Fatalf("Export error = %q, want %q", val.Error(), want)
	}
}

func TestCreateRefusesACredentialFreeCopyOfSettingsItCannotStrip(t *testing.T) {
	p, cfg, _ := profilesIn(t)
	broken := []byte("providers:\n\tx: {api_key: plain}\n")
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("work"), "config.yaml"), broken, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, req := range []Request{
		{Name: "copied", Clone: true, From: "work", NoCredentials: true},
		{Name: "copied-all", All: true, From: "work", NoCredentials: true},
	} {
		_, err := p.Create(req)
		val, ok := errors.AsType[*ValueError](err)
		if !ok || !strings.Contains(val.Error(), "cannot be copied without its keys") {
			t.Fatalf("Create(%+v) error = %v, want *ValueError mentioning cannot be copied without its keys", req, err)
		}
		if fsx.Lexists(cfg.ProfileDir(req.Name)) {
			t.Fatalf("profile folder %s exists after refused Create", req.Name)
		}
		entries, err := os.ReadDir(p.root())
		if err != nil {
			t.Fatal(err)
		}
		prefix := "." + req.Name + ".staging-"
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), prefix) {
				t.Fatalf("leftover staging directory %s under %s", entry.Name(), p.root())
			}
		}
	}
}

type fakeLeaver struct{}

func (fakeLeaver) Delete(string) error { return nil }
func (fakeLeaver) Leaves(Making) []Left {
	return []Left{{Title: "Telegram", Keys: []string{"gateway.telegram"}}}
}

func TestCreateRefusesToLeaveSettingsOutOfSettingsItCannotRead(t *testing.T) {
	p, cfg, _ := profilesIn(t)
	p.Register(fakeLeaver{})
	broken := []byte("providers:\n\tx: {api_key: plain}\n")
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("work"), "config.yaml"), broken, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := p.Create(Request{Name: "left-copy", Clone: true, From: "work"})
	val, ok := errors.AsType[*ValueError](err)
	if !ok || !strings.Contains(val.Error(), "leaves out") {
		t.Fatalf("Create with Leaver on broken config.yaml = %v, want *ValueError mentioning leaves out", err)
	}
}

func encodeUTF16LE(text string) []byte {
	units := utf16.Encode([]rune(text))
	out := make([]byte, 2+len(units)*2)
	out[0], out[1] = 0xff, 0xfe
	for i, u := range units {
		binary.LittleEndian.PutUint16(out[2+i*2:], u)
	}
	return out
}

func TestExportStripsSettingsInAnotherEncoding(t *testing.T) {
	p, cfg, _ := profilesIn(t)
	raw := encodeUTF16LE("providers: {x: {api_key: plain}}\n")
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("work"), "config.yaml"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	archive, _, err := p.Export("work")
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	utf16Plain := encodeUTF16LE("plain")[2:]
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			t.Fatal("archive missing work/config.yaml")
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Name != "work/config.yaml" {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if !utf8.Valid(data) {
			t.Fatalf("exported config.yaml is not valid UTF-8: %x", data)
		}
		if bytes.Contains(data, []byte("plain")) || bytes.Contains(data, utf16Plain) {
			t.Fatalf("credential remained in exported config.yaml: %q", data)
		}
		return
	}
}

func TestLeadsInsideRefusesRootedTargets(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "nested")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if leadsInside(dir, `\x`, root) {
		t.Error(`leadsInside accepted backslash-rooted target \x`)
	}
	if leadsInside(dir, "/x", root) {
		t.Error("leadsInside accepted slash-rooted target /x")
	}
	if !leadsInside(dir, "sub/file", root) {
		t.Error("leadsInside rejected relative target inside root")
	}
}

func TestCopyTreePreservesLinks(t *testing.T) {
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "copy")
	sub := filepath.Join(src, "folder")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "in.txt"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "file.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	symErr := os.Symlink("folder", filepath.Join(src, "dir-link"))
	if symErr != nil {
		if runtime.GOOS == "windows" && fsx.LinkRefused(symErr) {
			t.Skip("symlinks unavailable; Windows fallback tested in place_windows_test.go")
		}
		t.Fatal(symErr)
	}
	if err := os.Symlink("file.txt", filepath.Join(src, "file-link")); err != nil {
		t.Fatal(err)
	}
	if err := copyTree(src, dst, func(string, fs.DirEntry) bool { return false }); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"dir-link": "folder", "file-link": "file.txt"} {
		got, err := os.Readlink(filepath.Join(dst, name))
		if err != nil || got != want {
			t.Fatalf("copied %s Readlink = (%q, %v), want %q", name, got, err, want)
		}
	}
}

func TestJointsMoveNonWindowsIsNoOp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows junction move tested in place_windows_test.go")
	}
	_, cfg, _ := profilesIn(t)
	lines, err := (joints{cfg}).Move("work", "spare")
	if err != nil || len(lines) != 0 {
		t.Fatalf("joints.Move on non-Windows = (%v, %v), want (nil, nil)", lines, err)
	}
}
