package backup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// A restored file takes its place with its time already set: the file under its own name never holds the time of the restore, not even
// for the moment between the rename and setting the time, so git never reads a restored index with a time later than the one it wrote
// and takes a file rewritten in that second for unchanged. The folder is watched: no change of a file's metadata may follow the file
// landing under its name.
func TestRestoredFileLandsWithItsTime(t *testing.T) {
	b := planHost(t)
	dir := filepath.Join(b.root(), "landing")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Skipf("inotify is unavailable: %v", err)
	}
	defer unix.Close(fd)
	if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_ATTRIB|unix.IN_MOVED_TO|unix.IN_CREATE|unix.IN_CLOSE_WRITE); err != nil {
		t.Fatal(err)
	}
	payload := []byte("index")
	written := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	entry := fileMember("shared/landing/index", payload)
	entry.Modified = written
	archive := filepath.Join(t.TempDir(), "landing.zip")
	writeUnsignedArchive(t, archive, handMade("landing", entry), map[string][]byte{entry.Name: payload})
	out, err := b.Restore(t.Context(), archive, Restoring{Trust: true, Others: true}, nil)
	if err != nil || out.Written != 1 {
		t.Fatalf("Restore = (%+v, %v), want the file written", out, err)
	}
	info, err := os.Stat(filepath.Join(dir, "index"))
	if err != nil || !info.ModTime().Equal(written) {
		t.Fatalf("the restored file's time = %v (%v), want %v", info.ModTime(), err, written)
	}
	landed := false
	var events []string
	buf := make([]byte, 64<<10)
	for {
		n, err := unix.Read(fd, buf)
		if errors.Is(err, unix.EAGAIN) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		for at := 0; at+unix.SizeofInotifyEvent <= n; {
			event := (*unix.InotifyEvent)(unsafe.Pointer(&buf[at]))
			name := string(bytes.TrimRight(buf[at+unix.SizeofInotifyEvent:at+unix.SizeofInotifyEvent+int(event.Len)], "\x00"))
			at += unix.SizeofInotifyEvent + int(event.Len)
			events = append(events, eventName(event.Mask)+" "+name)
			switch {
			case name == "index" && event.Mask&(unix.IN_MOVED_TO|unix.IN_CREATE) != 0:
				landed = true
			case name == "index" && landed && event.Mask&unix.IN_ATTRIB != 0:
				t.Fatalf("the restored file's metadata changed after it landed under its name: %s", strings.Join(events, ", "))
			}
		}
	}
	if !landed {
		t.Fatalf("the restored file never landed under its name: %s", strings.Join(events, ", "))
	}
}

// eventName names the inotify events in mask.
func eventName(mask uint32) string {
	var names []string
	for _, known := range []struct {
		bit  uint32
		name string
	}{{unix.IN_ATTRIB, "attrib"}, {unix.IN_MOVED_TO, "moved to"}, {unix.IN_CREATE, "create"}, {unix.IN_CLOSE_WRITE, "close write"}} {
		if mask&known.bit != 0 {
			names = append(names, known.name)
		}
	}
	return strings.Join(names, "+")
}
