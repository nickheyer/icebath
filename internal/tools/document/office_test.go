package document

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"
)

// TestDOCXTruncatesAtDecompressionCap verifies that a valid DOCX exceeding officeMaxBytes returns parsed text and the truncation notice.
func TestDOCXTruncatesAtDecompressionCap(t *testing.T) {
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	entry, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	const head = `<?xml version="1.0" encoding="UTF-8"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>First paragraph survives.</w:t></w:r></w:p>`
	if _, err := entry.Write([]byte(head)); err != nil {
		t.Fatal(err)
	}
	chunk := []byte(`<w:p><w:r><w:t>` + strings.Repeat("a", 1<<20) + `</w:t></w:r></w:p>`)
	for written := len(head); written <= officeMaxBytes; written += len(chunk) {
		if _, err := entry.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := entry.Write([]byte(`<w:p><w:r><w:t>Tail past cap.</w:t></w:r></w:p></w:body></w:document>`)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	got, err := docx(archive.Bytes())
	if err != nil {
		t.Fatalf("docx returned unexpected error: %v", err)
	}
	if !strings.Contains(got, "First paragraph survives.") {
		t.Fatalf("output missing first paragraph: %q", got[:min(len(got), 200)])
	}
	if !strings.Contains(got, officeTruncated) {
		t.Fatalf("output missing truncation notice: tail=%q", got[max(0, len(got)-200):])
	}
	if strings.Contains(got, "Tail past cap.") {
		t.Fatal("output should not contain text past the decompression cap")
	}
}
