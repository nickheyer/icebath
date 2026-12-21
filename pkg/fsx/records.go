package fsx

import (
	"errors"
	"io"
	"os"
)

// OpenRecords opens path for appending records that each end with end, such as JSON lines that end with a newline, creating it with
// perm. A writer that ended partway through a record, killed or cut off by a full disk, leaves that record cut at the end of the file,
// and a record appended right after it would join it as one record no reader can take apart, losing the new record with the cut one.
// So a file that does not end with end gets end first, and every record appended to it is read on its own.
func OpenRecords(path string, perm os.FileMode, end byte) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, perm)
	if err != nil {
		return nil, err
	}
	if err := closeCut(f, end); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// closeCut appends end to f unless f is empty or already ends with end.
func closeCut(f *os.File, end byte) error {
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return err
	}
	last := []byte{0}
	if _, err := f.ReadAt(last, info.Size()-1); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if last[0] == end {
		return nil
	}
	_, err = f.Write([]byte{end})
	return err
}
