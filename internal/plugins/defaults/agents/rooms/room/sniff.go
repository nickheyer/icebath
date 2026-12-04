package room

import (
	"bytes"
	"errors"
	"mime"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// What the bytes of a file are by how they begin: an image or a pdf the room knows, an archive, or text, application/octet-stream for
// anything else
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
		// A bitmap holds four bytes of nothing after its size, which text that starts with BM never does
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

// Kind and type the room keeps a file as. An image or a pdf is one as its bytes say, whatever it was said to be. Any other file is a file
// of the type it was said to be, otherwise of the one the end of its name gives, otherwise of what its bytes are. A type is passed over
// that says nothing, names an image or a pdf the bytes are not, or names text the bytes are not. So the kind and the type of a file always
// agree, and with its bytes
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

// The media type a text names, in lower case and without its parameters, as a file of a room is listed with it. Empty for a text that
// names none
func mediaType(text string) string {
	parsed, _, err := mime.ParseMediaType(strings.TrimSpace(text))
	if err != nil && !errors.Is(err, mime.ErrInvalidMediaParameter) {
		return ""
	}
	parsed = strings.ToLower(parsed)
	if utf8.RuneCountInString(parsed) > maxFileType || !fileType.MatchString(parsed) {
		return ""
	}
	return parsed
}
