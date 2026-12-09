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

// builtHeader returns a 100-byte SQLite header with the magic string and each field at the offset that the SQLite file format gives it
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

// releaseProbes closes every descriptor that the prober still keeps, so a test does not leave a descriptor open
func releaseProbes(p *Prober) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, each := range p.probes() {
		each.file.Close()
	}
	p.open, p.retired = nil, nil
}

// keptCount returns how many descriptors the prober keeps, current and retired
func keptCount(p *Prober) (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.open), len(p.retired)
}

// keptAt returns the current probe that the prober keeps for path, or nil when the prober has no probe for path
func keptAt(p *Prober, path string) *probe {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.open[filepath.Clean(path)]
}

// readsAs fails the test unless the probe descriptor is still open and reads want from the start of its file
func readsAs(t *testing.T, kept *probe, want string) {
	t.Helper()
	got := make([]byte, len(want))
	if n, err := kept.file.ReadAt(got, 0); err != nil || string(got[:n]) != want {
		t.Fatalf("the probe descriptor for %s read %q with the error %v, and %q was expected", kept.path, got[:n], err, want)
	}
}

// closedAt fails the test unless the probe descriptor is closed
func closedAt(t *testing.T, kept *probe) {
	t.Helper()
	if _, err := kept.file.ReadAt(make([]byte, 1), 0); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("the probe descriptor for %s still reads, with the error %v, and a closed descriptor was expected", kept.path, err)
	}
}

func TestParseHeaderReadsTheFields(t *testing.T) {
	want := Header{Valid: true, PageSize: 4096, ChangeCounter: 7, PageCount: 12, UserVersion: 3, ApplicationID: 0x1CEBA7, VersionValidFor: 7}
	if got := ParseHeader(builtHeader(4096, 7, 12, 3, 0x1CEBA7, 7)); got != want {
		t.Errorf("ParseHeader returned %+v, and %+v was expected", got, want)
	}
	if got := ParseHeader(builtHeader(1, 1, 1, 0, 0, 1)); !got.Valid || got.PageSize != 65536 {
		t.Errorf("ParseHeader read the stored page size 1 as %+v, and a valid header with the page size 65536 was expected", got)
	}
	wrong := builtHeader(4096, 7, 12, 3, 0x1CEBA7, 7)
	copy(wrong, "SQLite format 4\x00")
	for name, header := range map[string][]byte{
		"a buffer shorter than the header": builtHeader(4096, 7, 12, 3, 0x1CEBA7, 7)[:99],
		"a wrong magic string":             wrong,
		"no bytes":                         nil,
	} {
		if got := ParseHeader(header); got != (Header{}) {
			t.Errorf("ParseHeader returned %+v for %s, and the zero Header was expected", got, name)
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
		t.Errorf("ParseHeader read %+v from a database that SQLite wrote with the page size %d, %d pages, user version 42 and "+
			"application id 305419896", got, pageSize, pageCount)
	}
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	if id, ok := p.ApplicationID(path); !ok || id != 305419896 {
		t.Errorf("Prober.ApplicationID returned %d, %v for the database, and 305419896, true was expected", id, ok)
	}
}

func TestHeaderMarshalJSON(t *testing.T) {
	valid := ParseHeader(builtHeader(4096, 2, 3, 4, 5, 6))
	const want = `{"application_id":5,"change_counter":2,"page_count":3,"page_size":4096,"user_version":4,"valid":true,"version_valid_for":6}`
	for name, value := range map[string]any{"a value": valid, "a pointer": &valid} {
		got, err := json.Marshal(value)
		if err != nil || string(got) != want {
			t.Errorf("json.Marshal wrote %s with the error %v for %s, and %s was expected", got, err, name, want)
		}
	}
	nested, err := json.Marshal(map[string]any{"header": valid})
	if err != nil || string(nested) != `{"header":`+want+`}` {
		t.Errorf("json.Marshal wrote %s with the error %v for a header inside a manifest map", nested, err)
	}
	for name, invalid := range map[string]Header{
		"the zero header":                   {},
		"an invalid header with fields set": {PageSize: 4096, UserVersion: 9},
	} {
		got, err := json.Marshal(invalid)
		if err != nil || string(got) != `{"valid":false}` {
			t.Errorf("json.Marshal wrote %s with the error %v for %s, and {\"valid\":false} was expected", got, err, name)
		}
	}
}

func TestApplicationIDNeedsTheMagicAndSeventyTwoBytes(t *testing.T) {
	header := builtHeader(4096, 1, 1, 0, 0xFEEDBEEF, 1)
	if id, ok := ApplicationID(header[:72]); !ok || id != 0xFEEDBEEF {
		t.Errorf("ApplicationID returned %#x, %v for the first 72 bytes, and 0xfeedbeef, true was expected", id, ok)
	}
	if id, ok := ApplicationID(header); !ok || id != 0xFEEDBEEF {
		t.Errorf("ApplicationID returned %#x, %v for the full header, and 0xfeedbeef, true was expected", id, ok)
	}
	wrong := bytes.Clone(header)
	copy(wrong, "SQLite format 2\x00")
	for name, bad := range map[string][]byte{"71 bytes": header[:71], "a wrong magic string": wrong, "no bytes": nil} {
		if id, ok := ApplicationID(bad); ok || id != 0 {
			t.Errorf("ApplicationID returned %#x, %v for %s, and 0, false was expected", id, ok, name)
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
			t.Errorf("Read(%d, %d) returned %q, %v, and %q, true was expected", tc.off, tc.n, got, ok, tc.want)
		}
	}
	for _, tc := range []struct {
		off int64
		n   int
	}{{-1, 4}, {0, -1}} {
		if got, ok := p.Read(path, tc.off, tc.n); ok {
			t.Errorf("Read(%d, %d) returned %q, true, and a refusal was expected", tc.off, tc.n, got)
		}
	}
	want := 1
	if runtime.GOOS == "windows" {
		want = 0
	}
	if current, retired := keptCount(&p); current != want || retired != 0 {
		t.Errorf("the prober keeps %d current and %d retired descriptors after reading one file, and %d current and 0 retired "+
			"were expected", current, retired, want)
	}
}

func TestProberRefusesWhatIsNotARegularFile(t *testing.T) {
	dir := t.TempDir()
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	for name, path := range map[string]string{"a folder": dir, "a missing path": filepath.Join(dir, "missing.db")} {
		if got, ok := p.Read(path, 0, 1); ok {
			t.Errorf("Read returned %q, true for %s, and a refusal was expected", got, name)
		}
	}
	if current, retired := keptCount(&p); current+retired != 0 {
		t.Errorf("the prober keeps %d current and %d retired descriptors after refusals, and none were expected", current, retired)
	}
}

func TestProberNeverWaitsOnAFIFO(t *testing.T) {
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	if runtime.GOOS == "windows" {
		// Windows has no FIFO in its file system. Its named pipes live under \\.\pipe\, and a pipe path that nobody serves is refused at
		// once
		pipe := `\\.\pipe\icebath-probe-` + filepath.Base(t.TempDir())
		if got, ok := p.Read(pipe, 0, 1); ok {
			t.Errorf("Read returned %q, true for the pipe path %s, and a refusal was expected", got, pipe)
		}
		return
	}
	fifo := filepath.Join(t.TempDir(), "state.db")
	if out, err := exec.Command("mkfifo", fifo).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo %s failed: %v: %s", fifo, err, out)
	}
	if got, ok := p.Read(fifo, 0, 1); ok {
		t.Errorf("Read returned %q, true for the FIFO %s, and a refusal was expected", got, fifo)
	}
	// opened is the open that a FIFO swapped in after the check in Read meets. A FIFO without a writer blocks an ordinary open forever,
	// so this call returning at all shows that O_NONBLOCK guards it
	p.mu.Lock()
	kept := p.opened(fifo)
	p.mu.Unlock()
	if kept != nil {
		t.Errorf("opened kept a descriptor on the FIFO %s, and nil was expected", fifo)
	}
	if current, retired := keptCount(&p); current+retired != 0 {
		t.Errorf("the prober keeps %d current and %d retired descriptors after the FIFO, and none were expected", current, retired)
	}
}

func TestProberRetiresAReplacedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	makeFile(t, path, "first file", 0o600)
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	if got, ok := p.Read(path, 0, 5); !ok || string(got) != "first" {
		t.Fatalf("Read returned %q, %v before the replacement, and \"first\", true was expected", got, ok)
	}
	caches := runtime.GOOS != "windows"
	var old *probe
	if caches {
		old = keptAt(&p, path)
		if old == nil {
			t.Fatalf("the prober has no descriptor for %s after a read", path)
		}
		// Another descriptor in this process stays open on the first file, the way a SQLite connection does when the file is replaced
		// under it. Windows refuses to replace a file that a handle without delete sharing has open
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
		t.Fatalf("Read returned %q, %v after the replacement, and \"second\", true was expected", got, ok)
	}
	current, retired := keptCount(&p)
	if !caches {
		if current+retired != 0 {
			t.Errorf("the prober keeps %d current and %d retired descriptors on Windows, and none were expected", current, retired)
		}
		return
	}
	if current != 1 || retired != 1 {
		t.Fatalf("the prober keeps %d current and %d retired descriptors after the replacement, and 1 and 1 were expected", current, retired)
	}
	p.mu.Lock()
	retiredProbe := p.retired[0]
	p.mu.Unlock()
	if retiredProbe != old {
		t.Fatal("the retired descriptor is not the descriptor that read the first file")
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
			t.Fatalf("Read refused %s", each)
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
		t.Fatalf("CloseUnder closed %d descriptors while another descriptor in this process is open on their file, and 0 was expected", n)
	}
	if caches {
		for each, text := range map[string]string{path: "alpha", alias: "alpha", outside: "beta"} {
			kept := keptAt(&p, each)
			if kept == nil {
				t.Fatalf("the prober has no descriptor for %s after a CloseUnder that closed nothing", each)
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
	// The two probes share one file under two names. Both are the prober's own descriptors, so neither keeps the other open
	want := 0
	if closes {
		want = 2
	}
	if n := p.CloseUnder(root); n != want {
		t.Fatalf("CloseUnder closed %d descriptors under %s once no other descriptor was open on their file, and %d was expected", n, root, want)
	}
	if closes {
		for _, each := range probes {
			closedAt(t, each)
		}
		if keptAt(&p, path) != nil || keptAt(&p, alias) != nil {
			t.Errorf("the prober still lists a closed descriptor under %s", root)
		}
	}
	if caches {
		kept := keptAt(&p, outside)
		if kept == nil {
			t.Fatalf("CloseUnder dropped the descriptor for %s, which lies outside %s", outside, root)
		}
		readsAs(t, kept, "beta")
	}
	if n := p.CloseUnder(root); n != 0 {
		t.Errorf("a second CloseUnder closed %d descriptors under %s, and 0 was expected", n, root)
	}
}

func TestProberCloseUnderClosesRetiredProbes(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "state.db")
	makeFile(t, path, "first file", 0o600)
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	if _, ok := p.Read(path, 0, 1); !ok {
		t.Fatalf("Read refused %s", path)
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
		t.Fatalf("Read refused %s after the replacement", path)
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
			t.Fatalf("the prober keeps %d retired descriptors after the replacement, and 1 was expected", retired)
		}
		fresh = keptAt(&p, path)
	}
	want := 0
	if closes {
		want = 1
	}
	// The fresh probe is the only descriptor on the second file, and the test keeps another descriptor open on the first file
	if n := p.CloseUnder(root); n != want {
		t.Fatalf("CloseUnder closed %d descriptors while the first file was held, and %d was expected", n, want)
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
		t.Fatalf("CloseUnder closed %d descriptors once the first file was free, and %d was expected", n, want)
	}
	if closes {
		closedAt(t, old)
		if current, retired := keptCount(&p); current+retired != 0 {
			t.Errorf("the prober keeps %d current and %d retired descriptors after both closed, and none were expected", current, retired)
		}
	}
}
