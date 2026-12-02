package board

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// File the log of the task is written to
func (s *Store) LogPath(task string) string {
	// The last part of the id alone, so no id reaches outside the folder of the logs
	return filepath.Join(s.logs(), filepath.Base(task)+".log")
}

// Log of the task whole, or its last bytes from the next line on; empty for none
func (s *Store) Log(task string, tail int) (string, error) {
	f, err := os.Open(s.LogPath(task))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	offset := int64(0)
	if tail > 0 && info.Size() > int64(tail) {
		offset = info.Size() - int64(tail)
	}
	data := make([]byte, info.Size()-offset)
	read, err := f.ReadAt(data, offset)
	// A log cut short since it was measured is read up to where it ends now
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	data = data[:read]
	if offset > 0 {
		// A cut line is left out, unless the bytes kept hold no line break at all
		if at := bytes.IndexByte(data, '\n'); at >= 0 {
			data = data[at+1:]
		}
	} else {
		data = []byte(unmarked(data))
	}
	text := strings.ToValidUTF8(string(data), string(rune(0xfffd)))
	return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text), nil
}

// Adds lines to the log of the task, each masked as every log line is, written as every log of icebath is: turned over at the size the
// settings give with the copies they keep, or started again empty with none kept, several processes writing it safely
func (s *Store) Append(task string, lines ...string) error {
	if len(lines) == 0 {
		return nil
	}
	var text strings.Builder
	for _, line := range lines {
		text.WriteString(redact.Logged(strings.TrimRight(line, "\r\n")))
		text.WriteByte('\n')
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	file := logx.NewFile(s.LogPath(task), int64(s.boards.config.GetInt(kanbanconfig.LogSize)), s.boards.config.GetInt(kanbanconfig.LogCopies))
	defer file.Close()
	_, err := file.Write([]byte(text.String()))
	return err
}
