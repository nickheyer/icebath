package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Verify a command kept after a process died partway through writing the record before it is listed on its own: the cut record is
// closed off, so the next record does not join it as one line List cannot read, which would lose the command.
func TestKeepAfterACutRecordIsListed(t *testing.T) {
	s, _, _, cfg := shelved(t)
	path, ok := file(cfg.In("default"), "s1")
	if !ok {
		t.Fatal("shell output path for s1 was rejected")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"command":"first","output":"first output"}`+"\n"+`{"command":"cut","out`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.keep(context.Background(), cfg.In("default"), "s1", ran("second")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Read the file the way List reads it: a line that is not a record is passed over.
	var listed []string
	for _, raw := range strings.Split(string(data), "\n") {
		var kept entry
		if strings.TrimSpace(raw) != "" && json.Unmarshal([]byte(raw), &kept) == nil {
			listed = append(listed, kept.Command)
		}
	}
	if !slices.Equal(listed, []string{"first", "second"}) {
		t.Errorf("the commands kept around a cut record are listed as %v, want [first second]", listed)
	}
}
