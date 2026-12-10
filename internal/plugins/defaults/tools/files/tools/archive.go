package tools

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools"
)

// readArchive reads an archived original of a pruned tool result from this computer, whatever backend runs the session's commands, laid
// out as tools.ArchiveText pages it, so offset and limit reach every character of an original that is one long line
func (o *ops) readArchive(path string, offset, limit int) *readResult {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &readResult{Error: "Cannot read '" + path + "': the archived original is gone.", NotFound: true}
	}
	if err != nil {
		return &readResult{Error: "Cannot read '" + path + "': the archived original could not be opened on this computer."}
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
