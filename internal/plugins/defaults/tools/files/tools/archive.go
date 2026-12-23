package tools

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// readArchive reads a pruned tool result archive from the host using tools.ArchiveText pagination.
func (o *ops) readArchive(path string, offset, limit int) *readResult {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &readResult{Error: "Cannot read '" + path + "': the archived original no longer exists.", NotFound: true}
	}
	if err != nil {
		return &readResult{Error: "Cannot read '" + path + "': could not open the archived original on the host."}
	}
	text, wrapped := tools.ArchiveText(string(data), path, o.lineLimit())
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	end := offset + limit - 1
	var page strings.Builder
	for i := offset - 1; i < min(end, len(lines)); i++ {
		page.WriteString(strings.TrimSuffix(lines[i], "\n") + "\n")
	}
	ends := strings.HasSuffix(text, "\n")
	r := o.assemble(page.String(), offset, end, strings.Count(text, "\n"), int64(len(data)), &ends)
	r.TruncatedLines = r.TruncatedLines || wrapped
	return r
}
