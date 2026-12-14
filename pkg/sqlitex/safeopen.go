package sqlitex

import (
	"errors"
	"io"
	"os"
	"sync"
)

// ErrNotRegular indicates a target path is a directory, FIFO, socket, or device node rather than a regular file.
var ErrNotRegular = errors.New("not a regular file")

// Signatures of SQLite main database files, write-ahead logs (little-endian and big-endian checksums), and rollback journals.
var (
	sqliteMagic  = []byte("SQLite format 3\x00")
	walMagicLE   = []byte{0x37, 0x7f, 0x06, 0x82}
	walMagicBE   = []byte{0x37, 0x7f, 0x06, 0x83}
	journalMagic = []byte{0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7}
)

// RegularFile provides concurrent-safe read access to a regular file opened via OpenRegular without ever dropping process-wide POSIX
// fcntl record locks held by SQLite connections in the current process.
type RegularFile struct {
	mu     sync.Mutex
	file   *os.File
	info   os.FileInfo
	name   string
	offset int64
	closed bool
	once   sync.Once
	done   func() error
}

// Read reads up to len(p) bytes from the current per-handle offset without mutating any shared kernel file offset.
func (f *RegularFile) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	if f.file == nil {
		return 0, io.EOF
	}
	n, err := f.file.ReadAt(p, f.offset)
	f.offset += int64(n)
	if n > 0 && errors.Is(err, io.EOF) {
		return n, nil
	}
	return n, err
}

// ReadAt reads len(p) bytes starting at byte offset off without affecting the sequential Read offset.
func (f *RegularFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, &os.PathError{Op: "readat", Path: f.name, Err: os.ErrInvalid}
	}
	f.mu.Lock()
	closed := f.closed
	f.mu.Unlock()
	if closed {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	if f.file == nil {
		return 0, io.EOF
	}
	return f.file.ReadAt(p, off)
}

// Seek sets the offset for the next sequential Read call on f.
func (f *RegularFile) Seek(offset int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, os.ErrClosed
	}
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = f.offset + offset
	case io.SeekEnd:
		size := f.info.Size()
		if f.file != nil {
			if st, err := f.file.Stat(); err == nil {
				size = st.Size()
			}
		}
		next = size + offset
	default:
		return 0, &os.PathError{Op: "seek", Path: f.name, Err: os.ErrInvalid}
	}
	if next < 0 {
		return 0, &os.PathError{Op: "seek", Path: f.name, Err: os.ErrInvalid}
	}
	f.offset = next
	return next, nil
}

// Stat returns the FileInfo describing the opened regular file.
func (f *RegularFile) Stat() (os.FileInfo, error) {
	f.mu.Lock()
	closed := f.closed
	f.mu.Unlock()
	if closed {
		return nil, os.ErrClosed
	}
	if f.file == nil {
		return f.info, nil
	}
	return f.file.Stat()
}

// Name returns the path passed to OpenRegular.
func (f *RegularFile) Name() string {
	return f.name
}

// Close releases the RegularFile handle, parking the underlying descriptor on Unix if closing it could release POSIX fcntl locks.
func (f *RegularFile) Close() error {
	if f == nil {
		return nil
	}
	var err error
	f.once.Do(func() {
		f.mu.Lock()
		f.closed = true
		f.mu.Unlock()
		if f.done != nil {
			err = f.done()
		}
	})
	return err
}
