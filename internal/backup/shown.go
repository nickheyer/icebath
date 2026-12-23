package backup

import (
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Shown returns text that names something a backup holds (a member name, the path a member maps to, the ID, version or key of a
// manifest, or a sentence built around one of them) as one line a client, a chat app or a log can show. An archive from anywhere chooses
// those names, so escape sequences, control characters, bidirectional controls and hidden tags are removed and every run of white space
// becomes one space.
func Shown(text string) string {
	return strs.Line(safetext.CleanText(text))
}

// ShownAll returns texts with Shown applied to each, or nil for none.
func ShownAll(texts []string) []string {
	if len(texts) == 0 {
		return nil
	}
	out := make([]string, len(texts))
	for i, text := range texts {
		out[i] = Shown(text)
	}
	return out
}
