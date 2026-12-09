package profile

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// An export masks the values held for the exported profile, such as those its secret sources applied, and keeps another profile's
func TestExportMasksTheProfilesHeldValues(t *testing.T) {
	p, cfg, _ := profilesIn(t)
	const work, other = "opaque-work-vault-token-7777", "opaque-default-vault-token-8888"
	notes := "work=" + work + "\nother=" + other + "\n"
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("work"), "notes.md"), []byte(notes), 0o600); err != nil {
		t.Fatal(err)
	}
	redact.Publish("work", redact.SourcesOrigin, map[string]string{"WORK_VAULT_TOKEN": work}, redact.Least)
	redact.Publish(Default, redact.SourcesOrigin, map[string]string{"DEFAULT_VAULT_TOKEN": other}, redact.Least)
	t.Cleanup(func() {
		redact.Forget("work")
		redact.Forget(Default)
	})
	archive, _, err := p.Export("work")
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			t.Fatal("the archive holds no work/notes.md")
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Name != "work/notes.md" {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if text := string(data); strings.Contains(text, work) || !strings.Contains(text, other) {
			t.Fatalf("the exported notes read %q", text)
		}
		return
	}
}
