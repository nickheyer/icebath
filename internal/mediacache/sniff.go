package mediacache

import (
	"bytes"
	"strings"
	"sync"
	"unicode/utf8"
)

// sniffed describes file format properties detected from leading bytes.
type sniffed struct {
	// Detected MIME type, media kind, and extension; empty if unknown.
	mime, kind, ext string
	// True for container formats that can contain either audio or video.
	either bool
	// True if leading bytes are valid readable text.
	text bool
}

// ISO BMFF ftyp brands mapped to media formats.
var brands = sync.OnceValue(func() map[string]sniffed {
	return map[string]sniffed{
		"heic": {mime: "image/heic", kind: Image, ext: ".heic"}, "heix": {mime: "image/heic", kind: Image, ext: ".heic"},
		"heim": {mime: "image/heic", kind: Image, ext: ".heic"}, "heis": {mime: "image/heic", kind: Image, ext: ".heic"},
		"mif1": {mime: "image/heif", kind: Image, ext: ".heif"}, "msf1": {mime: "image/heif", kind: Image, ext: ".heif"},
		"avif": {mime: "image/avif", kind: Image, ext: ".avif"}, "avis": {mime: "image/avif", kind: Image, ext: ".avif"},
		"m4a ": {mime: "audio/mp4", kind: Audio, ext: ".m4a"}, "m4b ": {mime: "audio/mp4", kind: Audio, ext: ".m4a"},
		"m4p ": {mime: "audio/mp4", kind: Audio, ext: ".m4a"}, "f4a ": {mime: "audio/mp4", kind: Audio, ext: ".m4a"},
		"qt  ": {mime: "video/quicktime", kind: Video, ext: ".mov", either: true},
		"3gp4": {mime: "video/3gpp", kind: Video, ext: ".3gp", either: true}, "3gp5": {mime: "video/3gpp", kind: Video, ext: ".3gp", either: true},
		"3gp6": {mime: "video/3gpp", kind: Video, ext: ".3gp", either: true}, "3g2a": {mime: "video/3gpp2", kind: Video, ext: ".3g2", either: true},
	}
})

// Leading byte signatures checked in order.
var magics = []struct {
	prefix []byte
	is     sniffed
}{
	{[]byte("\x89PNG\r\n\x1a\n"), sniffed{mime: "image/png", kind: Image, ext: ".png"}},
	{[]byte("\xff\xd8\xff"), sniffed{mime: "image/jpeg", kind: Image, ext: ".jpg"}},
	{[]byte("GIF87a"), sniffed{mime: "image/gif", kind: Image, ext: ".gif"}},
	{[]byte("GIF89a"), sniffed{mime: "image/gif", kind: Image, ext: ".gif"}},
	{[]byte("II*\x00"), sniffed{mime: "image/tiff", kind: Image, ext: ".tiff"}},
	{[]byte("MM\x00*"), sniffed{mime: "image/tiff", kind: Image, ext: ".tiff"}},
	{[]byte("\x00\x00\x00\x0cJXL \r\n\x87\n"), sniffed{mime: "image/jxl", kind: Image, ext: ".jxl"}},
	{[]byte("OggS"), sniffed{mime: "audio/ogg", kind: Audio, ext: ".ogg", either: true}},
	{[]byte("fLaC"), sniffed{mime: "audio/flac", kind: Audio, ext: ".flac"}},
	{[]byte("ID3"), sniffed{mime: "audio/mpeg", kind: Audio, ext: ".mp3"}},
	{[]byte("#!AMR-WB"), sniffed{mime: "audio/amr-wb", kind: Audio, ext: ".awb"}},
	{[]byte("#!AMR"), sniffed{mime: "audio/amr", kind: Audio, ext: ".amr"}},
	// SILK voice messages may include a leading 0x02 byte.
	{[]byte("#!SILK"), sniffed{mime: "audio/silk", kind: Audio, ext: ".silk"}},
	{[]byte("\x02#!SILK"), sniffed{mime: "audio/silk", kind: Audio, ext: ".silk"}},
	{[]byte("caff"), sniffed{mime: "audio/x-caf", kind: Audio, ext: ".caf"}},
	{[]byte("MThd"), sniffed{mime: "audio/midi", kind: Audio, ext: ".mid"}},
	{[]byte("FLV\x01"), sniffed{mime: "video/x-flv", kind: Video, ext: ".flv"}},
	{[]byte("\x00\x00\x01\xba"), sniffed{mime: "video/mpeg", kind: Video, ext: ".mpg"}},
	{[]byte("\x30\x26\xb2\x75\x8e\x66\xcf\x11"), sniffed{mime: "video/x-ms-asf", kind: Video, either: true}},
	{[]byte("%PDF-"), sniffed{mime: "application/pdf", kind: Document, ext: ".pdf"}},
	{[]byte("PK\x03\x04"), sniffed{mime: "application/zip", kind: Document}},
	{[]byte("\x1f\x8b"), sniffed{mime: "application/gzip", kind: Document}},
}

// sniff identifies the file format from head; audio indicates the caller expects audio when resolving ambiguous containers.
func sniff(head []byte, audio bool) sniffed {
	for _, magic := range magics {
		if bytes.HasPrefix(head, magic.prefix) {
			return magic.is
		}
	}
	switch {
	case len(head) >= 12 && string(head[:4]) == "RIFF":
		switch string(head[8:12]) {
		case "WEBP":
			return sniffed{mime: "image/webp", kind: Image, ext: ".webp"}
		case "WAVE":
			return sniffed{mime: "audio/wav", kind: Audio, ext: ".wav"}
		case "AVI ":
			return sniffed{mime: "video/x-msvideo", kind: Video, ext: ".avi"}
		}
	case len(head) >= 12 && string(head[:4]) == "FORM" && (string(head[8:12]) == "AIFF" || string(head[8:12]) == "AIFC"):
		return sniffed{mime: "audio/aiff", kind: Audio, ext: ".aiff"}
	case len(head) >= 12 && string(head[4:8]) == "ftyp":
		if known, ok := brands()[strings.ToLower(string(head[8:12]))]; ok {
			return known
		}
		return sniffed{mime: "video/mp4", kind: Video, ext: ".mp4", either: true}
	case bytes.HasPrefix(head, []byte{0x1a, 0x45, 0xdf, 0xa3}):
		// EBML header is shared by Matroska and WebM; distinguish by DocType.
		if bytes.Contains(head, []byte("matroska")) {
			return sniffed{mime: "video/x-matroska", kind: Video, ext: ".mkv", either: true}
		}
		return sniffed{mime: "video/webm", kind: Video, ext: ".webm", either: true}
	case len(head) >= 10 && head[0] == 'B' && head[1] == 'M' && head[6] == 0 && head[7] == 0 && head[8] == 0 && head[9] == 0:
		return sniffed{mime: "image/bmp", kind: Image, ext: ".bmp"}
	case len(head) >= 2 && head[0] == 0xff && head[1] == 0x0a:
		return sniffed{mime: "image/jxl", kind: Image, ext: ".jxl"}
	case audio && len(head) >= 2 && head[0] == 0xff && head[1]&0xe0 == 0xe0:
		// MPEG audio frame sync collides with some text encodings, so only match when audio is expected.
		if head[1]&0xf6 == 0xf0 {
			return sniffed{mime: "audio/aac", kind: Audio, ext: ".aac"}
		}
		return sniffed{mime: "audio/mpeg", kind: Audio, ext: ".mp3"}
	}
	if text, page := written(head); page {
		return sniffed{mime: "text/html", kind: Document, ext: ".html", text: true}
	} else if text {
		return sniffed{mime: "text/plain", kind: Document, text: true}
	}
	return sniffed{}
}

// written reports whether head contains valid readable text and whether it starts with HTML markup.
func written(head []byte) (text, page bool) {
	if len(head) == 0 || bytes.ContainsFunc(head, func(r rune) bool { return r < ' ' && !strings.ContainsRune("\t\n\r\f", r) || r == 0x7f }) {
		return false, false
	}
	// Trim an incomplete trailing UTF-8 rune at the 512-byte read boundary.
	trimmed := head
	for cut := 0; cut < utf8.UTFMax && len(trimmed) > 0 && !utf8.Valid(trimmed); cut++ {
		trimmed = trimmed[:len(trimmed)-1]
	}
	if len(trimmed) == 0 || !utf8.Valid(trimmed) {
		return false, false
	}
	start := strings.ToLower(strings.TrimLeft(strings.TrimPrefix(string(trimmed), "\xef\xbb\xbf"), " \t\r\n"))
	return true, strings.HasPrefix(start, "<!doctype html") || strings.HasPrefix(start, "<html")
}
