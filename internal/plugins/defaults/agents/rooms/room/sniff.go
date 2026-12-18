package room

import (
	"bytes"
	"errors"
	"mime"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// sniff detects a file's media type from magic bytes or UTF-8 text heuristics.
func sniff(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && string(data[8:12]) == "WEBP":
		return "image/webp"
	case len(data) >= 26 && bytes.HasPrefix(data, []byte("BM")) && bytes.Equal(data[6:10], []byte{0, 0, 0, 0}):
		// BMP headers place four zero bytes after the file size, distinguishing them from plain text starting with "BM".
		return "image/bmp"
	case bytes.HasPrefix(data, []byte("%PDF-")):
		return "application/pdf"
	case bytes.HasPrefix(data, []byte("PK\x03\x04")), bytes.HasPrefix(data, []byte("PK\x05\x06")):
		return "application/zip"
	case bytes.HasPrefix(data, []byte("\x1f\x8b")):
		return "application/gzip"
	case utf8.Valid(data) && bytes.IndexByte(data, 0) < 0:
		return "text/plain"
	}
	return "application/octet-stream"
}

// classify determines the attachment kind and validated MIME type from content bytes, claimed type, and filename extension.
// Sniffed image and PDF signatures override claimed metadata so kind and MIME always match file content.
func classify(name, claimed string, data []byte) (string, string) {
	found := sniff(data)
	switch {
	case strings.HasPrefix(found, "image/"):
		return FileImage, found
	case found == "application/pdf":
		return FilePDF, found
	}
	for _, said := range []string{claimed, mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))} {
		kind := mediaType(said)
		if kind == "" || kind == "application/octet-stream" || strings.HasPrefix(kind, "image/") || kind == "application/pdf" ||
			strings.HasPrefix(kind, "text/") && found != "text/plain" {
			continue
		}
		return FileOther, kind
	}
	return FileOther, found
}

// mediaType parses and lowercases text as a bare media type without parameters, returning "" if invalid.
func mediaType(text string) string {
	parsed, _, err := mime.ParseMediaType(strings.TrimSpace(text))
	if err != nil && !errors.Is(err, mime.ErrInvalidMediaParameter) {
		return ""
	}
	parsed = strings.ToLower(parsed)
	if utf8.RuneCountInString(parsed) > maxFileType || !fileType().MatchString(parsed) {
		return ""
	}
	return parsed
}
