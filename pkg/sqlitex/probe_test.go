package sqlitex

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// builtHeader constructs a 100-byte SQLite header with the given field values.
func builtHeader(pageSize uint16, counter, pages, version, application, validFor uint32) []byte {
	header := make([]byte, 100)
	copy(header, "SQLite format 3\x00")
	binary.BigEndian.PutUint16(header[16:], pageSize)
	binary.BigEndian.PutUint32(header[24:], counter)
	binary.BigEndian.PutUint32(header[28:], pages)
	binary.BigEndian.PutUint32(header[60:], version)
	binary.BigEndian.PutUint32(header[68:], application)
	binary.BigEndian.PutUint32(header[92:], validFor)
	return header
}

// releaseProbes closes all descriptors retained by p during tests.
func releaseProbes(p *Prober) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, each := range p.probes() {
		each.file.Close()
	}
	p.open, p.retired = nil, nil
}

// keptCount returns the number of active and retired probe descriptors in p.
func keptCount(p *Prober) (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.open), len(p.retired)
}

// keptAt returns the active probe for path, or nil if none is cached.
func keptAt(p *Prober, path string) *probe {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.open[filepath.Clean(path)]
}

// readsAs verifies kept is open and its prefix matches want.
func readsAs(t *testing.T, kept *probe, want string) {
	t.Helper()
	got := make([]byte, len(want))
	if n, err := kept.file.ReadAt(got, 0); err != nil || string(got[:n]) != want {
		t.Fatalf("probe %s read %q (err=%v); expected %q", kept.path, got[:n], err, want)
	}
}

// closedAt verifies kept's file descriptor is closed.
func closedAt(t *testing.T, kept *probe) {
	t.Helper()
	if _, err := kept.file.ReadAt(make([]byte, 1), 0); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("probe %s is still readable (err=%v); expected closed", kept.path, err)
	}
}

func TestParseHeaderReadsTheFields(t *testing.T) {
	want := Header{Valid: true, PageSize: 4096, ChangeCounter: 7, PageCount: 12, UserVersion: 3, ApplicationID: 0x1CEBA7, VersionValidFor: 7}
	if got := ParseHeader(builtHeader(4096, 7, 12, 3, 0x1CEBA7, 7)); got != want {
		t.Errorf("ParseHeader = %+v; expected %+v", got, want)
	}
	if got := ParseHeader(builtHeader(1, 1, 1, 0, 0, 1)); !got.Valid || got.PageSize != 65536 {
		t.Errorf("ParseHeader(pageSize=1) = %+v; expected PageSize=65536", got)
	}
	wrong := builtHeader(4096, 7, 12, 3, 0x1CEBA7, 7)
	copy(wrong, "SQLite format 4\x00")
	for name, header := range map[string][]byte{
		"truncated buffer":   builtHeader(4096, 7, 12, 3, 0x1CEBA7, 7)[:99],
		"wrong magic string": wrong,
		"empty":              nil,
	} {
		if got := ParseHeader(header); got != (Header{}) {
			t.Errorf("ParseHeader(%s) = %+v; expected zero Header", name, got)
		}
	}
}

func TestParseHeaderMatchesSQLite(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{"PRAGMA application_id = 305419896", "PRAGMA user_version = 42", "CREATE TABLE t (x TEXT)"} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	var pageSize, pageCount uint32
	if err := db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := ParseHeader(raw[:HeaderSize])
	if !got.Valid || got.PageSize != pageSize || got.PageCount != pageCount || got.UserVersion != 42 || got.ApplicationID != 305419896 {
		t.Errorf("ParseHeader = %+v; expected pageSize=%d, pageCount=%d, userVersion=42, applicationID=305419896",
			got, pageSize, pageCount)
	}
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	if id, ok := p.ApplicationID(path); !ok || id != 305419896 {
		t.Errorf("Prober.ApplicationID = (%d, %v); expected (305419896, true)", id, ok)
	}
}

func TestHeaderMarshalJSON(t *testing.T) {
	valid := ParseHeader(builtHeader(4096, 2, 3, 4, 5, 6))
	const want = `{"application_id":5,"change_counter":2,"page_count":3,"page_size":4096,"user_version":4,"valid":true,"version_valid_for":6}`
	for name, value := range map[string]any{"value": valid, "pointer": &valid} {
		got, err := json.Marshal(value)
		if err != nil || string(got) != want {
			t.Errorf("json.Marshal(%s) = (%s, %v); expected %s", name, got, err, want)
		}
	}
	nested, err := json.Marshal(map[string]any{"header": valid})
	if err != nil || string(nested) != `{"header":`+want+`}` {
		t.Errorf("json.Marshal(nested) = (%s, %v)", nested, err)
	}
	for name, invalid := range map[string]Header{
		"zero header":                    {},
		"invalid header with set fields": {PageSize: 4096, UserVersion: 9},
	} {
		got, err := json.Marshal(invalid)
		if err != nil || string(got) != `{"valid":false}` {
			t.Errorf("json.Marshal(%s) = (%s, %v); expected {\"valid\":false}", name, got, err)
		}
	}
}

func TestApplicationIDNeedsTheMagicAndSeventyTwoBytes(t *testing.T) {
	header := builtHeader(4096, 1, 1, 0, 0xFEEDBEEF, 1)
	if id, ok := ApplicationID(header[:72]); !ok || id != 0xFEEDBEEF {
		t.Errorf("ApplicationID(72 bytes) = (%#x, %v); expected (0xfeedbeef, true)", id, ok)
	}
	if id, ok := ApplicationID(header); !ok || id != 0xFEEDBEEF {
		t.Errorf("ApplicationID(full) = (%#x, %v); expected (0xfeedbeef, true)", id, ok)
	}
	wrong := bytes.Clone(header)
	copy(wrong, "SQLite format 2\x00")
	for name, bad := range map[string][]byte{"71 bytes": header[:71], "wrong magic string": wrong, "empty": nil} {
		if id, ok := ApplicationID(bad); ok || id != 0 {
			t.Errorf("ApplicationID(%s) = (%#x, %v); expected (0, false)", name, id, ok)
		}
	}
}

func TestProberReadsAtAnOffset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	makeFile(t, path, "0123456789", 0o600)
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	for _, tc := range []struct {
		off  int64
		n    int
		want string
	}{
		{3, 4, "3456"},
		{0, 10, "0123456789"},
		{8, 5, "89"},
		{10, 4, ""},
		{2, 0, ""},
	} {
		got, ok := p.Read(path, tc.off, tc.n)
		if !ok || string(got) != tc.want {
			t.Errorf("Read(%d, %d) = (%q, %v); expected (%q, true)", tc.off, tc.n, got, ok, tc.want)
		}
	}
	for _, tc := range []struct {
		off int64
		n   int
	}{{-1, 4}, {0, -1}} {
		if got, ok := p.Read(path, tc.off, tc.n); ok {
			t.Errorf("Read(%d, %d) = (%q, true); expected false", tc.off, tc.n, got)
		}
	}
	want := 1
	if runtime.GOOS == "windows" {
		want = 0
	}
	if current, retired := keptCount(&p); current != want || retired != 0 {
		t.Errorf("probe counts = (%d active, %d retired); expected (%d, 0)", current, retired, want)
	}
}

func TestProberRefusesWhatIsNotARegularFile(t *testing.T) {
	dir := t.TempDir()
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	for name, path := range map[string]string{"directory": dir, "missing path": filepath.Join(dir, "missing.db")} {
		if got, ok := p.Read(path, 0, 1); ok {
			t.Errorf("Read(%s) = (%q, true); expected false", name, got)
		}
	}
	if current, retired := keptCount(&p); current+retired != 0 {
		t.Errorf("probe counts = (%d active, %d retired); expected (0, 0)", current, retired)
	}
}

func TestProberNeverWaitsOnAFIFO(t *testing.T) {
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	if runtime.GOOS == "windows" {
		// Windows does not have FIFOs; an unserved named pipe fails immediately.
		pipe := `\\.\pipe\icebath-probe-` + filepath.Base(t.TempDir())
		if got, ok := p.Read(pipe, 0, 1); ok {
			t.Errorf("Read(%s) = (%q, true); expected false", pipe, got)
		}
		return
	}
	fifo := filepath.Join(t.TempDir(), "state.db")
	if out, err := exec.Command("mkfifo", fifo).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo %s failed: %v: %s", fifo, err, out)
	}
	if got, ok := p.Read(fifo, 0, 1); ok {
		t.Errorf("Read(%s) = (%q, true); expected false", fifo, got)
	}
	// Verify opened returns immediately without blocking on a FIFO that has no writer (via O_NONBLOCK).
	p.mu.Lock()
	kept := p.opened(fifo)
	p.mu.Unlock()
	if kept != nil {
		t.Errorf("opened(%s) returned %+v; expected nil", fifo, kept)
	}
	if current, retired := keptCount(&p); current+retired != 0 {
		t.Errorf("probe counts = (%d active, %d retired); expected (0, 0)", current, retired)
	}
}

func TestProberRetiresAReplacedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	makeFile(t, path, "first file", 0o600)
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	if got, ok := p.Read(path, 0, 5); !ok || string(got) != "first" {
		t.Fatalf("Read before replacement = (%q, %v); expected (\"first\", true)", got, ok)
	}
	caches := runtime.GOOS != "windows"
	var old *probe
	if caches {
		old = keptAt(&p, path)
		if old == nil {
			t.Fatalf("missing cached probe for %s", path)
		}
		// Keep an open descriptor on the old file like a live SQLite connection; Windows blocks renaming over open files without delete sharing.
		held, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Close()
	}
	next := filepath.Join(dir, "next.db")
	makeFile(t, next, "second file", 0o600)
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
	if got, ok := p.Read(path, 0, 6); !ok || string(got) != "second" {
		t.Fatalf("Read after replacement = (%q, %v); expected (\"second\", true)", got, ok)
	}
	current, retired := keptCount(&p)
	if !caches {
		if current+retired != 0 {
			t.Errorf("probe counts on Windows = (%d active, %d retired); expected (0, 0)", current, retired)
		}
		return
	}
	if current != 1 || retired != 1 {
		t.Fatalf("probe counts = (%d active, %d retired); expected (1, 1)", current, retired)
	}
	p.mu.Lock()
	retiredProbe := p.retired[0]
	p.mu.Unlock()
	if retiredProbe != old {
		t.Fatal("retired probe does not match original probe")
	}
	readsAs(t, old, "first file")
	readsAs(t, keptAt(&p, path), "second file")
}

func TestProberCloseUnderClosesOnlyUnheldProbes(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "state.db")
	makeFile(t, path, "alpha", 0o600)
	alias := filepath.Join(root, "alias.db")
	if err := os.Link(path, alias); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "state.db")
	makeFile(t, outside, "beta", 0o600)
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	for _, each := range []string{path, alias, outside} {
		if _, ok := p.Read(each, 0, 1); !ok {
			t.Fatalf("Read(%s) failed", each)
		}
	}
	_, lists := OwnDescriptors()
	caches := runtime.GOOS != "windows"
	closes := caches && lists
	held, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := p.CloseUnder(root); n != 0 {
		t.Fatalf("CloseUnder closed %d descriptors while file is open; expected 0", n)
	}
	if caches {
		for each, text := range map[string]string{path: "alpha", alias: "alpha", outside: "beta"} {
			kept := keptAt(&p, each)
			if kept == nil {
				t.Fatalf("missing probe for %s after CloseUnder returned 0", each)
			}
			readsAs(t, kept, text)
		}
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	var probes []*probe
	if caches {
		probes = []*probe{keptAt(&p, path), keptAt(&p, alias)}
	}
	// Both path and alias point to the same inode via prober descriptors, so neither blocks the other from closing.
	want := 0
	if closes {
		want = 2
	}
	if n := p.CloseUnder(root); n != want {
		t.Fatalf("CloseUnder(%s) closed %d; expected %d", root, n, want)
	}
	if closes {
		for _, each := range probes {
			closedAt(t, each)
		}
		if keptAt(&p, path) != nil || keptAt(&p, alias) != nil {
			t.Errorf("closed probe still cached under %s", root)
		}
	}
	if caches {
		kept := keptAt(&p, outside)
		if kept == nil {
			t.Fatalf("CloseUnder closed probe outside %s: %s", root, outside)
		}
		readsAs(t, kept, "beta")
	}
	if n := p.CloseUnder(root); n != 0 {
		t.Errorf("second CloseUnder(%s) closed %d; expected 0", root, n)
	}
}

func TestProberCloseUnderClosesRetiredProbes(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "state.db")
	makeFile(t, path, "first file", 0o600)
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	if _, ok := p.Read(path, 0, 1); !ok {
		t.Fatalf("Read(%s) failed", path)
	}
	_, lists := OwnDescriptors()
	caches := runtime.GOOS != "windows"
	closes := caches && lists
	var held *os.File
	if caches {
		var err error
		if held, err = os.Open(path); err != nil {
			t.Fatal(err)
		}
		defer held.Close()
	}
	next := filepath.Join(root, "next.db")
	makeFile(t, next, "second file", 0o600)
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Read(path, 0, 1); !ok {
		t.Fatalf("Read(%s) after replacement failed", path)
	}
	var old, fresh *probe
	if caches {
		p.mu.Lock()
		retired := len(p.retired)
		if retired == 1 {
			old = p.retired[0]
		}
		p.mu.Unlock()
		if retired != 1 {
			t.Fatalf("retired probe count = %d; expected 1", retired)
		}
		fresh = keptAt(&p, path)
	}
	want := 0
	if closes {
		want = 1
	}
	// The fresh probe covers the new inode, while held keeps the retired inode open.
	if n := p.CloseUnder(root); n != want {
		t.Fatalf("CloseUnder(%s) while first inode is open = %d; expected %d", root, n, want)
	}
	if closes {
		closedAt(t, fresh)
		readsAs(t, old, "first file")
	}
	if held != nil {
		if err := held.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if n := p.CloseUnder(root); n != want {
		t.Fatalf("CloseUnder(%s) after first inode released = %d; expected %d", root, n, want)
	}
	if closes {
		closedAt(t, old)
		if current, retired := keptCount(&p); current+retired != 0 {
			t.Errorf("probe counts after closing all = (%d active, %d retired); expected (0, 0)", current, retired)
		}
	}
}

func TestProberCloseUnderIgnoresParkedSafeOpenDescriptor(t *testing.T) {
	root := t.TempDir()
	t.Cleanup(func() { ReleaseRegular(root) })
	path := filepath.Join(root, "parked.db")
	makeFile(t, path, string(sqliteMagic), 0o600)

	rf, _, err := OpenRegular(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := rf.Close(); err != nil {
		t.Fatal(err)
	}

	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	if _, ok := p.Read(path, 0, len(sqliteMagic)); !ok {
		t.Fatalf("Read(%s) failed", path)
	}
	_, lists := OwnDescriptors()
	caches := runtime.GOOS != "windows"
	closes := caches && lists
	var kept *probe
	if caches {
		kept = keptAt(&p, path)
		if kept == nil {
			t.Fatalf("missing cached probe for %s", path)
		}
	}
	want := 0
	if closes {
		want = 1
	}
	if n := p.CloseUnder(root); n != want {
		t.Fatalf("CloseUnder(%s) with parked safe-open descriptor = %d; expected %d", root, n, want)
	}
	if closes {
		closedAt(t, kept)
		if keptAt(&p, path) != nil {
			t.Fatalf("probe for %s remained cached after CloseUnder", path)
		}
	}
}
