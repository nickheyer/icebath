package mediacache

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Settings of a profile in a folder of the test's own
func profile(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// Bytes that begin as given and go on with filler
func bytesOf(start string, size int) []byte {
	out := bytes.Repeat([]byte{7}, size)
	copy(out, start)
	return out
}

func TestFilesAreKeptByWhatTheyHold(t *testing.T) {
	cfg := profile(t)
	root := cfg.ProfileDir("default")
	for _, c := range []struct {
		what     string
		source   Source
		data     []byte
		kind     string
		mime     string
		cache    string
		prefix   string
		suffix   string
		wantName string
	}{
		{"a photo", Source{Kind: Image}, bytesOf("\x89PNG\r\n\x1a\n", 900), Image, "image/png", Images, "img_", ".png", ""},
		{"an image sent as a file", Source{Name: "scan.dat", MIME: "application/octet-stream"}, bytesOf("\xff\xd8\xff\xe0", 40), Image,
			"image/jpeg", Images, "img_", ".jpg", "scan.dat"},
		{"a photo of a phone", Source{Name: "IMG_1.HEIC", Kind: Image}, bytesOf("\x00\x00\x00\x18ftypheic", 64), Image, "image/heic", Images,
			"img_", ".heic", "IMG_1.HEIC"},
		{"a voice note of a phone", Source{Name: "note.mp4", MIME: "audio/mp4"}, bytesOf("\x00\x00\x00\x18ftypisom", 64), Audio, "audio/mp4",
			Sounds, "audio_", ".m4a", "note.mp4"},
		{"a voice note misnamed", Source{Name: "voice.oga", Kind: Audio}, bytesOf("OggS", 64), Audio, "audio/ogg", Sounds, "audio_", ".ogg",
			"voice.oga"},
		{"sound nothing is known of", Source{Kind: Audio}, bytesOf("\x01\x02\x03", 64), Audio, "application/octet-stream", Sounds, "audio_",
			".ogg", ""},
		{"sound by its first frame", Source{MIME: "audio/mpeg"}, bytesOf("\xff\xfb\x90", 64), Audio, "audio/mpeg", Sounds, "audio_", ".mp3", ""},
		{"a voice message of WeChat", Source{Name: "msg.slk", Kind: Audio}, bytesOf("\x02#!SILK_V3", 64), Audio, "audio/silk", Sounds, "audio_", ".silk",
			"msg.slk"},
		{"a voice memo of a phone", Source{Name: "memo.caf"}, bytesOf("caff\x00\x01", 64), Audio, "audio/x-caf", Sounds, "audio_", ".caf", "memo.caf"},
		{"an old recording", Source{Name: "tape.aif"}, bytesOf("FORM\x00\x00\x00\x10AIFF", 64), Audio, "audio/aiff", Sounds, "audio_", ".aiff", "tape.aif"},
		{"sound of Windows", Source{Name: "song.wma", MIME: "audio/x-ms-wma"}, bytesOf("\x30\x26\xb2\x75\x8e\x66\xcf\x11", 64), Audio,
			"audio/x-ms-asf", Sounds, "audio_", ".wma", "song.wma"},
		{"a clip of Windows", Source{Name: "clip.wmv"}, bytesOf("\x30\x26\xb2\x75\x8e\x66\xcf\x11", 64), Video, "video/x-ms-asf", Videos, "video_",
			".wmv", "clip.wmv"},
		{"a clip", Source{Name: "clip.mov"}, bytesOf("\x00\x00\x00\x14ftypqt  ", 64), Video, "video/quicktime", Videos, "video_", ".mov",
			"clip.mov"},
		{"a moving sticker", Source{Kind: Image}, bytesOf("\x1a\x45\xdf\xa3....webm", 64), Video, "video/webm", Videos, "video_", ".webm", ""},
		{"a paper", Source{Name: "../../Tax return 2024.pdf"}, bytesOf("%PDF-1.7", 64), Document, "application/pdf", Documents, "doc_",
			"_Tax_return_2024.pdf", "Tax_return_2024.pdf"},
		{"a sheet", Source{Name: "plan.xlsx", MIME: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
			bytesOf("PK\x03\x04", 64), Document, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", Documents, "doc_",
			"_plan.xlsx", "plan.xlsx"},
		{"notes", Source{Name: "notes"}, []byte("remember the milk\n"), Document, "text/plain", Documents, "doc_", "_notes", "notes"},
		{"text that begins like sound", Source{Name: "words.txt"}, append([]byte{0xff, 0xfe}, "h\x00i\x00"...), Document, "text/plain",
			Documents, "doc_", "_words.txt", "words.txt"},
		{"a drawing", Source{Name: "logo.svg", MIME: "image/svg+xml"}, []byte("<svg xmlns='http://www.w3.org/2000/svg'/>"), Document,
			"image/svg+xml", Documents, "doc_", "_logo.svg", "logo.svg"},
		{"a file of nothing", Source{Name: "empty.bin"}, nil, Document, "application/octet-stream", Documents, "doc_", "_empty.bin", "empty.bin"},
	} {
		kept, err := Keep(cfg, c.source, bytes.NewReader(c.data), 0)
		if err != nil {
			t.Fatalf("%s: %v", c.what, err)
		}
		name := filepath.Base(kept.Path)
		if kept.Kind != c.kind || kept.MIME != c.mime || filepath.Dir(kept.Path) != filepath.Join(root, filepath.FromSlash(c.cache)) ||
			!strings.HasPrefix(name, c.prefix) || !strings.HasSuffix(name, c.suffix) || kept.Size != int64(len(c.data)) || kept.Known {
			t.Errorf("%s was kept as %+v", c.what, kept)
		}
		if c.wantName != "" && kept.Name != c.wantName || c.wantName == "" && kept.Name != name {
			t.Errorf("%s is called %q", c.what, kept.Name)
		}
		if data, err := os.ReadFile(kept.Path); err != nil || !bytes.Equal(data, c.data) {
			t.Errorf("%s holds %d bytes, %v", c.what, len(data), err)
		}
		if info, err := os.Stat(kept.Path); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s is kept open to others: %v, %v", c.what, info, err)
		}
	}
	if info, err := os.Stat(filepath.Join(root, "cache", "images")); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the cache is open to others: %v, %v", info, err)
	}
	// What was promised as an image and holds a page, text or nothing known is refused, and nothing of it is left behind
	before, _ := os.ReadDir(filepath.Join(root, "cache", "images"))
	for what, data := range map[string][]byte{"a page": []byte("  <!DOCTYPE html><html><body>Sign in</body></html>"),
		"text": []byte("not found"), "noise": {1, 2, 3, 4}, "nothing": nil, "a paper": bytesOf("%PDF-1.7", 64)} {
		wrong := &WrongKindError{}
		if _, err := Keep(cfg, Source{Name: "photo.jpg", MIME: "image/jpeg"}, bytes.NewReader(data), 0); !errors.As(err, &wrong) ||
			wrong.Promised != Image || err.Error() != "what arrived for it is no image" {
			t.Errorf("%s sent as an image gave %v", what, err)
		}
	}
	// A page where sound or a video was promised is refused too, while bytes nothing is known of are taken for what they are called
	for _, kind := range []string{Audio, Video} {
		wrong := &WrongKindError{}
		if _, err := Keep(cfg, Source{Kind: kind}, strings.NewReader("<html><body>Gone</body></html>"), 0); !errors.As(err, &wrong) || wrong.Promised != kind {
			t.Errorf("a page sent as %s gave %v", kind, err)
		}
	}
	if kept, err := Keep(cfg, Source{Kind: Video}, bytes.NewReader([]byte{1, 2, 3, 4}), 0); err != nil || kept.Kind != Video ||
		!strings.HasSuffix(kept.Path, ".mp4") {
		t.Errorf("a video nothing is known of was kept as %+v, %v", kept, err)
	}
	for _, cache := range []string{Images, Documents} {
		entries, _ := os.ReadDir(filepath.Join(root, filepath.FromSlash(cache)))
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".part-") {
				t.Errorf("%s was left behind in %s", entry.Name(), cache)
			}
		}
	}
	if after, _ := os.ReadDir(filepath.Join(root, "cache", "images")); len(after) != len(before) {
		t.Errorf("refused images left %d files where there were %d", len(after), len(before))
	}
	// More bytes than a file may be are refused, however they are split over what is read first and what comes after
	for _, size := range []int{600, 2000} {
		large := &TooLargeError{}
		if _, err := Keep(cfg, Source{Name: "big.bin"}, bytes.NewReader(bytesOf("\x01", size)), int64(size-1)); !errors.As(err, &large) ||
			large.Limit != int64(size-1) {
			t.Errorf("a file of %d bytes past its limit gave %v", size, err)
		}
		if kept, err := Keep(cfg, Source{Name: "fits.bin"}, bytes.NewReader(bytesOf("\x01", size)), int64(size)); err != nil || kept.Size != int64(size) {
			t.Errorf("a file of %d bytes at its limit gave %+v, %v", size, kept, err)
		}
	}
	// The same bytes are kept once, and count as new again when they are sent again
	photo := bytesOf("\x89PNG\r\n\x1a\n", 300)
	first, err := Keep(cfg, Source{Kind: Image}, bytes.NewReader(photo), 0)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	os.Chtimes(first.Path, old, old)
	again, err := Keep(cfg, Source{Name: "same.png"}, bytes.NewReader(photo), 0)
	if err != nil || again.Path != first.Path || !again.Known {
		t.Fatalf("the same bytes were kept as %+v, %v", again, err)
	}
	if info, _ := os.Stat(first.Path); time.Since(info.ModTime()) > time.Minute {
		t.Error("a file sent again still counts as old")
	}
}

func TestNamesFilesAreKeptUnder(t *testing.T) {
	for name, want := range map[string]string{"report.pdf": "report.pdf", "/etc/passwd": "passwd", `C:\Users\ada\résumé final.docx`: "résumé_final.docx",
		"..": "", ".": "", "": "", "   ": "", ".hidden": "hidden", "a/b/../c.txt": "c.txt", "new\nline\x00.txt": "new_line_.txt", "___": "",
		strings.Repeat("x", 300) + ".tar.gz": strings.Repeat("x", 117) + ".gz"} {
		if got := Clean(name); got != want {
			t.Errorf("Clean(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestWordsOfSmallTextFiles(t *testing.T) {
	cfg := profile(t)
	keep := func(name, mime string, data []byte) Kept {
		t.Helper()
		kept, err := Keep(cfg, Source{Name: name, MIME: mime}, bytes.NewReader(data), 0)
		if err != nil {
			t.Fatal(err)
		}
		return kept
	}
	if words, ok := Text(keep("todo.md", "", []byte("- milk\n- eggs\n"))); !ok || words != "- milk\n- eggs\n" {
		t.Errorf("a small text file reads %q, %v", words, ok)
	}
	if words, ok := Text(keep("readme", "text/plain", []byte("hello"))); !ok || words != "hello" {
		t.Errorf("a file called text reads %q, %v", words, ok)
	}
	for what, kept := range map[string]Kept{"a long text": keep("long.txt", "", bytes.Repeat([]byte("a"), textLimit+1)),
		"a paper": keep("paper.pdf", "", bytesOf("%PDF-1.7", 64)), "a photo": keep("p.png", "", bytesOf("\x89PNG\r\n\x1a\n", 64)),
		"bytes called text": keep("odd.txt", "", []byte{0xc3, 0x28, 0xa0, 0xa1}), "a file of no kind": keep("data.bin", "", []byte("plain words"))} {
		if words, ok := Text(kept); ok {
			t.Errorf("%s was read out as %q", what, words)
		}
	}
}

func TestOldFilesAreLetGo(t *testing.T) {
	cfg := profile(t)
	root := cfg.ProfileDir("default")
	old := time.Now().Add(-25 * time.Hour)
	var stale, fresh []string
	for _, cache := range []string{Images, Sounds, Videos, Documents, Screenshots} {
		dir, err := Folder(cfg, cache)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"old.bin", ".part-old", "new.bin"} {
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if name == "new.bin" {
				fresh = append(fresh, path)
				continue
			}
			os.Chtimes(path, old, old)
			stale = append(stale, path)
		}
		// A folder inside a cache is somebody else's to look after
		if err := os.MkdirAll(filepath.Join(dir, "kept"), 0o700); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(filepath.Join(dir, "kept"), old, old)
	}
	elsewhere := filepath.Join(root, "cache", "web", "old.bin")
	os.MkdirAll(filepath.Dir(elsewhere), 0o700)
	os.WriteFile(elsewhere, []byte("x"), 0o600)
	os.Chtimes(elsewhere, old, old)
	if removed := Sweep(cfg, 0); removed != 0 {
		t.Fatalf("a profile that keeps its files for good lost %d", removed)
	}
	if removed := Sweep(cfg, 24*time.Hour); removed != len(stale) {
		t.Fatalf("%d files went, not %d", removed, len(stale))
	}
	for _, path := range stale {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s was kept", path)
		}
	}
	for _, path := range append(fresh, elsewhere, filepath.Join(root, "cache", "images", "kept")) {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s went: %v", path, err)
		}
	}
}
