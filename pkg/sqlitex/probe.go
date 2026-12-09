package sqlitex

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"syscall"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// HeaderSize is the length in bytes of the header that starts every SQLite database file
const HeaderSize = 100

// The header fields that ParseHeader and ApplicationID read sit at these byte offsets, each a big-endian number after the magic string
const (
	headerMagic     = "SQLite format 3\x00"
	pageSizeAt      = 16
	changeCounterAt = 24
	pageCountAt     = 28
	userVersionAt   = 60
	applicationAt   = 68
	versionValidAt  = 92
)

// Header is a parsed SQLite file header. Valid is false when the bytes are shorter than HeaderSize or do not start with the SQLite magic
// string, and every other field is then zero
type Header struct {
	Valid bool
	// PageSize is the page size in bytes. The file stores 65536 as 1, and ParseHeader returns 65536
	PageSize        uint32
	ChangeCounter   uint32
	PageCount       uint32
	UserVersion     uint32
	ApplicationID   uint32
	VersionValidFor uint32
}

// ParseHeader parses the first HeaderSize bytes of a SQLite database file
func ParseHeader(header []byte) Header {
	if len(header) < HeaderSize || string(header[:len(headerMagic)]) != headerMagic {
		return Header{}
	}
	size := uint32(binary.BigEndian.Uint16(header[pageSizeAt:]))
	if size == 1 {
		size = 65536
	}
	return Header{
		Valid:           true,
		PageSize:        size,
		ChangeCounter:   binary.BigEndian.Uint32(header[changeCounterAt:]),
		PageCount:       binary.BigEndian.Uint32(header[pageCountAt:]),
		UserVersion:     binary.BigEndian.Uint32(header[userVersionAt:]),
		ApplicationID:   binary.BigEndian.Uint32(header[applicationAt:]),
		VersionValidFor: binary.BigEndian.Uint32(header[versionValidAt:]),
	}
}

// MarshalJSON writes a valid header with every field under its snake_case key, keys sorted, and an invalid header as {"valid":false}
// only, so a manifest records the header the same way on every system
func (h Header) MarshalJSON() ([]byte, error) {
	if !h.Valid {
		return json.Marshal(map[string]bool{"valid": false})
	}
	return json.Marshal(map[string]any{
		"valid":             true,
		"page_size":         h.PageSize,
		"change_counter":    h.ChangeCounter,
		"page_count":        h.PageCount,
		"user_version":      h.UserVersion,
		"application_id":    h.ApplicationID,
		"version_valid_for": h.VersionValidFor,
	})
}

// ApplicationID returns the application id that a SQLite header stores at byte 68. It returns false when the bytes end before the id or do
// not start with the SQLite magic string
func ApplicationID(header []byte) (uint32, bool) {
	if len(header) < applicationAt+4 || string(header[:len(headerMagic)]) != headerMagic {
		return 0, false
	}
	return binary.BigEndian.Uint32(header[applicationAt:]), true
}

// Prober reads bytes from database files that a SQLite connection in this process may have open, and keeps that connection's locks in
// place. On Linux, macOS and the BSDs SQLite guards a live database with POSIX advisory locks, and the system releases every such lock that
// this process has on a file as soon as any descriptor on that file closes. An ordinary open, read and close would drop the writer's locks
// and let another process recover the write-ahead log underneath the writer. The prober therefore keeps one descriptor open per path and
// reads through it with pread. When a new file appears at the path, the prober retires the old descriptor and keeps it open. Only
// CloseUnder closes descriptors, and only after it confirms that no other descriptor in this process is open on the same file. Windows
// has no such hazard, so a read on Windows opens and closes the file. The zero Prober is ready to use and must not be copied. A Prober
// must stay reachable while the files it reads stay in use, because the garbage collector closes the descriptor that an unreachable
// *os.File keeps
type Prober struct {
	mu sync.Mutex
	// open keeps the current descriptor for each path, keyed by the cleaned path
	open map[string]*probe
	// retired keeps each descriptor that a newer file at its path replaced, open until CloseUnder finds it safe to close
	retired []*probe
}

// probe is one descriptor that a Prober keeps open, with its path, its number and its file info
type probe struct {
	path string
	file *os.File
	fd   int
	info os.FileInfo
}

// Read returns n bytes from the file at path, starting at offset off, and fewer bytes when the file ends sooner. It returns false when the
// path is missing, is not a regular file, or the read fails
func (p *Prober) Read(path string, off int64, n int) ([]byte, bool) {
	if off < 0 || n < 0 {
		return nil, false
	}
	path = filepath.Clean(path)
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	if runtime.GOOS == "windows" {
		return readOnce(path, off, n)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	kept := p.open[path]
	if kept != nil && !os.SameFile(kept.info, info) {
		// A new file sits at the path, the replacement that this probe exists to catch. Closing the old descriptor would release the locks
		// held by any connection still open on the old file, so the prober retires the descriptor instead
		p.retired = append(p.retired, kept)
		delete(p.open, path)
		kept = nil
	}
	if kept == nil {
		if kept = p.opened(path); kept == nil {
			return nil, false
		}
	}
	buf := make([]byte, n)
	got, err := kept.file.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false
	}
	return buf[:got], true
}

// ApplicationID reads the file header at path through the prober and returns its application id. It returns false when the file cannot be
// read or does not start like a SQLite database
func (p *Prober) ApplicationID(path string) (uint32, bool) {
	header, ok := p.Read(path, 0, applicationAt+4)
	if !ok {
		return 0, false
	}
	return ApplicationID(header)
}

// opened opens a descriptor at path and keeps it for later reads. The caller has the mutex locked. The open never blocks, because
// O_NONBLOCK covers a FIFO that replaced the file after the caller checked the path. A descriptor on anything other than a regular file
// cannot carry a SQLite lock, so opened closes it. A descriptor that fails to stat stays open in the retired list, because the prober
// cannot tell which file is behind it. In both cases opened returns nil
func (p *Prober) opened(path string) *probe {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	kept := &probe{path: path, file: file, fd: int(file.Fd())}
	if kept.info, err = file.Stat(); err != nil {
		p.retired = append(p.retired, kept)
		return nil
	}
	if !kept.info.Mode().IsRegular() {
		file.Close()
		return nil
	}
	if p.open == nil {
		p.open = map[string]*probe{}
	}
	p.open[path] = kept
	return kept
}

// readOnce reads n bytes from offset off through a descriptor that it opens for this read and closes afterwards
func readOnce(path string, off int64, n int) ([]byte, bool) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	buf := make([]byte, n)
	got, err := file.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false
	}
	return buf[:got], true
}

// CloseUnder closes the descriptors that the prober keeps, current and retired, for files at or under root, and returns how many it
// closed. It closes a descriptor only when no other descriptor in this process is open on the same file, because that close would release
// every POSIX lock that this process has on the file. It reads the process descriptor table with OwnDescriptors and closes nothing when
// the table cannot be read. The prober's own descriptors have no locks and do not count, so two spellings for one path never keep each
// other open. The caller must make sure that nothing in this process opens a file under root during the call, for example by closing the
// store and keeping its gate, because a connection that opens a file after the table is read loses its locks when the probe on that file
// closes
func (p *Prober) CloseUnder(root string) int {
	p.mu.Lock()
	kept := p.probes()
	p.mu.Unlock()
	var candidates []*probe
	for _, each := range kept {
		if fsx.Inside(each.path, root) {
			candidates = append(candidates, each)
		}
	}
	if len(candidates) == 0 {
		return 0
	}
	own, ok := OwnDescriptors()
	if !ok {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// The prober's descriptor numbers are read again under the lock, because another CloseUnder may have closed a probe in the meantime and
	// left its number to a SQLite connection that the table lists
	ours := map[int]bool{}
	for _, each := range p.probes() {
		ours[each.fd] = true
	}
	files := map[int][2]uint64{}
	held := map[[2]uint64]bool{}
	for _, d := range own {
		file := [2]uint64{d.Dev, d.Ino}
		files[d.FD] = file
		if !ours[d.FD] {
			held[file] = true
		}
	}
	closed := 0
	for _, each := range candidates {
		file, listed := files[each.fd]
		if !listed || held[file] || !p.forget(each) {
			continue
		}
		each.file.Close()
		closed++
	}
	return closed
}

// probes lists every probe that the prober keeps, with the retired probes first. The caller has the mutex locked
func (p *Prober) probes() []*probe {
	return slices.AppendSeq(slices.Clone(p.retired), maps.Values(p.open))
}

// forget removes the probe from the prober and reports whether the prober still kept it. The caller has the mutex locked. A probe that a
// Read retired after CloseUnder listed it still counts as kept, and a probe that another CloseUnder closed in the meantime does not
func (p *Prober) forget(gone *probe) bool {
	if p.open[gone.path] == gone {
		delete(p.open, gone.path)
		return true
	}
	if i := slices.Index(p.retired, gone); i >= 0 {
		p.retired = slices.Delete(p.retired, i, i+1)
		return true
	}
	return false
}
