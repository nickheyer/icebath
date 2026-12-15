package speech

import (
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestFormEscapesQuotesAndControlCharsInFilenames verifies Form escapes quotes, backslashes, and CRLF
// in multipart Content-Disposition parameters so FormName and FileName round-trip cleanly.
func TestFormEscapesQuotesAndControlCharsInFilenames(t *testing.T) {
	dir := t.TempDir()
	baseName := `clip"name\test.wav`
	if runtime.GOOS == "windows" {
		baseName = "clip-sample.wav"
	}
	filePath := filepath.Join(dir, baseName)
	if err := os.WriteFile(filePath, []byte("RIFF"), 0o600); err != nil {
		t.Fatal(err)
	}

	body, contentType, err := Form([]Part{{Name: "file\"\r\ninjected", File: filePath}})
	if err != nil {
		t.Fatal(err)
	}
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		t.Fatalf("ParseMediaType(%q): %v", contentType, err)
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	part, err := mr.NextPart()
	if err != nil {
		t.Fatalf("NextPart failed on escaped Content-Disposition: %v", err)
	}
	if got, want := part.FormName(), `file"%0D%0Ainjected`; got != want {
		t.Errorf("part.FormName() = %q, want %q", got, want)
	}
	if got := part.FileName(); got != baseName {
		t.Errorf("part.FileName() = %q, want %q", got, baseName)
	}
	data, err := io.ReadAll(part)
	if err != nil || string(data) != "RIFF" {
		t.Fatalf("multipart payload = %q, err = %v", data, err)
	}
}
