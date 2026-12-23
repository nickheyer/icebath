package board

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
)

// LogPath returns the log file path for task.
func (s *Store) LogPath(task string) string {
	// Use filepath.Base so task IDs cannot escape the logs directory.
	return filepath.Join(s.logs(), filepath.Base(task)+".log")
}

// Log returns the full task log or the last tail bytes aligned to a line boundary, or empty if missing.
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
	// Handle logs truncated after Stat.
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	data = data[:read]
	if offset > 0 {
		// Drop a partial leading line when tailing, if a newline exists.
		if at := bytes.IndexByte(data, '\n'); at >= 0 {
			data = data[at+1:]
		}
	} else {
		data = []byte(unmarked(data))
	}
	text := strings.ToValidUTF8(string(data), string(rune(0xfffd)))
	return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text), nil
}

// Append redacts and appends lines to the task's rotating log file safely across processes.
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
