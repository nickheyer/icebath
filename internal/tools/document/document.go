// Package document extracts text and Markdown from notebooks, Office files, OpenDocument, RTF, EPUB, PDF, and SQLite databases.
package document

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tetratelabs/wazero"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// MaxBytes is the maximum supported document size in bytes.
const MaxBytes = 50 << 20

// Error describes a user-facing document extraction failure.
type Error struct{ Message string }

func (e *Error) Error() string { return e.Message }

func fail(format string, args ...any) error {
	return &Error{Message: fmt.Sprintf(format, args...)}
}

// ErrNotDocument indicates a file is not a supported document format.
var ErrNotDocument = errors.New("not a supported document")

// Magic byte prefixes used to detect binary document formats.
const (
	oleMagic    = "\xD0\xCF\x11\xE0\xA1\xB1\x1A\xE1"
	zipMagic    = "PK\x03\x04"
	rtfMagic    = `{\rtf`
	sqliteMagic = "SQLite format 3\x00"
)

// Is reports whether data (which may be a leading prefix) or name indicates a supported document format.
func Is(data []byte, name string) bool {
	switch extension(name) {
	case ".ipynb", ".docx", ".xlsx", ".db", ".sqlite", ".sqlite3",
		".doc", ".docm", ".ppt", ".pps", ".pot", ".pptx", ".pptm", ".ppsx", ".ppsm",
		".xls", ".xlsm", ".xlsb", ".odt", ".ods", ".odp", ".rtf", ".epub", ".pdf":
		return true
	}
	return bytes.HasPrefix(data, []byte(oleMagic)) || bytes.HasPrefix(data, []byte(zipMagic)) || bytes.HasPrefix(data, []byte(rtfMagic)) ||
		bytes.HasPrefix(data, []byte(sqliteMagic)) || isPDF(data)
}

// isPDF reports whether data contains a %PDF- header within the first 1024 bytes.
func isPDF(data []byte) bool {
	return bytes.Contains(data[:min(len(data), 1024)], []byte("%PDF-"))
}

// extension returns the lowercase extension with leading dot, or empty for dotfiles or trailing dots.
func extension(name string) string {
	base := path.Base(strings.TrimRight(filepath.ToSlash(name), "/"))
	if i := strings.LastIndexByte(base, '.'); i > 0 && i < len(base)-1 {
		return strings.ToLower(base[i:])
	}
	return ""
}

// Reader extracts text from documents while caching the compiled Wasm converter.
type Reader struct {
	mu       sync.Mutex
	runtime  wazero.Runtime
	compiled wazero.CompiledModule
}

func New() *Reader {
	return &Reader{}
}

// Using configures optional PDF parsing, environment variables, and scratch storage for extraction.
type Using struct {
	// Parse optionally extracts text from scanned PDFs via a hosted service before falling back to local OCR.
	Parse func(ctx context.Context, data []byte, filename string) (string, error)
	// Env provides environment variables for local OCR subprocesses (defaults to host environment if nil).
	Env map[string]string
	// Scratch sets the directory for temporary files (defaults to the OS temp directory when empty).
	Scratch string
}

// Extract extracts document text as Markdown, returning *Error on failure or ErrNotDocument for unsupported files.
func (r *Reader) Extract(ctx context.Context, data []byte, name string, using Using) (string, error) {
	if len(data) > MaxBytes {
		return "", fail("Document too large to convert (%s bytes, limit is %s)", strs.Thousands(len(data)), strs.Thousands(MaxBytes))
	}
	switch ext := extension(name); {
	case ext == ".ipynb":
		return notebook(data, name)
	case ext == ".docx":
		return docx(data)
	case ext == ".xlsx":
		return xlsx(data)
	case ext == ".db", ext == ".sqlite", ext == ".sqlite3", bytes.HasPrefix(data, []byte(sqliteMagic)):
		return sqlite(ctx, data, using)
	}
	return r.convert(ctx, data, name, using)
}

// convert runs anydoc conversion, routing scanned PDFs to OCR and prepending coverage warnings when needed.
func (r *Reader) convert(ctx context.Context, data []byte, name string, using Using) (string, error) {
	text, err := r.markdown(ctx, data, strings.TrimPrefix(extension(name), "."))
	var failure *convertError
	switch {
	case errors.As(err, &failure) && failure.kind == "NeedsOcr":
		return scanned(ctx, data, name, failure.pages, using)
	case errors.As(err, &failure) && failure.kind == "Unsupported":
		// Once recognized, anydoc only returns Unsupported for PDFs with no text on any page.
		return scanned(ctx, data, name, nil, using)
	case errors.As(err, &failure) && failure.kind == "Encrypted":
		return "", fail("the document is password protected, decrypt it with its password (a PDF through qpdf --password=PASSWORD " +
			"--decrypt in.pdf out.pdf, an Office file by saving it without a password) and read the decrypted copy")
	case errors.Is(err, ErrNotDocument):
		return "", fmt.Errorf("%s is %w", name, ErrNotDocument)
	case err != nil && ctx.Err() != nil:
		return "", ctx.Err()
	case err != nil:
		return "", &Error{Message: err.Error()}
	}
	if strings.TrimSpace(text) == "" {
		return "", &Error{Message: noText}
	}
	note := ""
	if isPDF(data) {
		note = coverage(ctx, data, name, using)
	}
	return note + strings.TrimRight(text, "\n") + "\n", nil
}

// joined joins lines with a single trailing newline, or returns *Error(empty) if all lines are blank.
func joined(lines []string, empty string) (string, error) {
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			return strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n", nil
		}
	}
	return "", &Error{Message: empty}
}
