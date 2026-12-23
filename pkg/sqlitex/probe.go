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

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// HeaderSize is the byte length of the SQLite database file header.
const HeaderSize = 100

// SQLite header byte offsets for ParseHeader and ApplicationID.
const (
	headerMagic     = "SQLite format 3\x00"
	pageSizeAt      = 16
	changeCounterAt = 24
	pageCountAt     = 28
	userVersionAt   = 60
	applicationAt   = 68
	versionValidAt  = 92
)

// Header contains parsed fields from a SQLite file header. Valid is false if the input is shorter than HeaderSize or lacks the SQLite magic prefix.
type Header struct {
	Valid bool
	// PageSize is the database page size in bytes (stored value 1 decodes as 65536).
	PageSize        uint32
	ChangeCounter   uint32
	PageCount       uint32
	UserVersion     uint32
	ApplicationID   uint32
	VersionValidFor uint32
}

// ParseHeader decodes the first HeaderSize bytes of a SQLite database file.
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

// MarshalJSON encodes valid headers with snake_case keys and invalid headers as {"valid":false}.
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

// ApplicationID extracts the 4-byte application ID at offset 68, returning false if header is too short or lacks the SQLite magic prefix.
func ApplicationID(header []byte) (uint32, bool) {
	if len(header) < applicationAt+4 || string(header[:len(headerMagic)]) != headerMagic {
		return 0, false
	}
	return binary.BigEndian.Uint32(header[applicationAt:]), true
}

// Prober reads database files on Unix using cached descriptors and pread so closing a probe never drops POSIX advisory locks acquired by SQLite.
// Replaced files retire their old descriptor until CloseUnder confirms no other descriptor in this process references the same inode.
// On Windows, reads open and close directly because locks are per-handle. Zero value is ready to use and must not be copied.
type Prober struct {
	mu sync.Mutex
	// open maps cleaned paths to their active probe descriptor.
	open map[string]*probe
	// retired stores descriptors superseded by file replacement until CloseUnder can safely close them.
	retired []*probe
}

// probe stores a cached file descriptor and its stat metadata.
type probe struct {
	path string
	file *os.File
	fd   int
	info os.FileInfo
}

// Read returns up to n bytes from path starting at off, returning false on negative bounds, missing/non-regular files, or read errors.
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
		// Retire the superseded descriptor instead of closing it, preserving POSIX locks on the old inode.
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

// ApplicationID reads the SQLite application ID from path via the prober.
func (p *Prober) ApplicationID(path string) (uint32, bool) {
	header, ok := p.Read(path, 0, applicationAt+4)
	if !ok {
		return 0, false
	}
	return ApplicationID(header)
}

// opened opens path with O_NONBLOCK to avoid blocking on FIFOs and caches regular files; caller must hold p.mu.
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

// readOnce opens path, reads up to n bytes at off, and closes the file.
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

// CloseUnder closes cached and retired probe descriptors under root when no descriptor in this process but the prober's and those
// OpenRegular keeps refers to the same file.
// Callers must serialize concurrent opens under root (for example via a store gate) so new connections do not race with descriptor enumeration.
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
	// Re-collect current probe FDs under lock in case a concurrent CloseUnder closed one and its FD was reused.
	ours := map[int]bool{}
	for _, each := range p.probes() {
		ours[each.fd] = true
	}
	files := map[int][2]uint64{}
	held := map[[2]uint64]bool{}
	for _, d := range own {
		file := [2]uint64{d.Dev, d.Ino}
		files[d.FD] = file
		// Descriptors kept by OpenRegular do not acquire locks, so closing a probe cannot drop locks on them.
		if !ours[d.FD] && !isSafeOpenFD(d.FD) {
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

// probes returns all tracked probes (retired first); caller must hold p.mu.
func (p *Prober) probes() []*probe {
	return slices.AppendSeq(slices.Clone(p.retired), maps.Values(p.open))
}

// forget removes gone from p.open or p.retired if present; caller must hold p.mu.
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
