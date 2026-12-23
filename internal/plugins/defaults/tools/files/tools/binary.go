package tools

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Known binary file extensions across media, archives, executables, documents, fonts, databases, and design formats, built on first use.
var binaryExtensions = sync.OnceValue(func() map[string]bool {
	return strs.Set(
		".png", ".jpg", ".jpeg", ".gif", ".bmp", ".ico", ".webp", ".tiff", ".tif",
		".mp4", ".mov", ".avi", ".mkv", ".webm", ".wmv", ".flv", ".m4v", ".mpeg", ".mpg",
		".mp3", ".wav", ".ogg", ".flac", ".aac", ".m4a", ".wma", ".aiff", ".opus",
		".zip", ".tar", ".gz", ".bz2", ".7z", ".rar", ".xz", ".z", ".tgz", ".iso",
		".exe", ".dll", ".so", ".dylib", ".bin", ".o", ".a", ".obj", ".lib", ".app", ".msi", ".deb", ".rpm",
		".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx", ".odt", ".ods", ".odp",
		".ttf", ".otf", ".woff", ".woff2", ".eot",
		".pyc", ".pyo", ".class", ".jar", ".war", ".ear", ".node", ".wasm", ".rlib",
		".sqlite", ".sqlite3", ".db", ".mdb", ".idx",
		".psd", ".ai", ".eps", ".sketch", ".fig", ".xd", ".blend", ".3ds", ".max",
		".swf", ".fla", ".lockb", ".dat", ".data",
	)
})

// Container document formats that cannot be produced by plain-text writes, built on first use.
var opaqueDocuments = sync.OnceValue(func() map[string]bool {
	return strs.Set(".doc", ".docx", ".docm", ".xls", ".xlsx", ".xlsm", ".xlsb", ".ppt", ".pps", ".pot", ".pptx", ".pptm", ".ppsx", ".ppsm",
		".odt", ".ods", ".odp", ".rtf", ".epub")
})

// Image extensions handled by vision_analyze.
var imageExtensions = []string{".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".ico"}

// SQLite database extensions, which may also carry a -wal, -shm, or -journal sidecar suffix.
var sqliteExtensions = []string{".db", ".sqlite", ".sqlite3"}

// lastSuffix returns the lowercase suffix starting at the last dot, or "" if there is no dot.
func lastSuffix(path string) string {
	if dot := strings.LastIndex(path, "."); dot >= 0 {
		return strings.ToLower(path[dot:])
	}
	return ""
}

// sidecarBase strips a SQLite -wal, -shm, or -journal suffix and returns the base database extension.
func sidecarBase(suffix string) string {
	for _, marker := range []string{"-wal", "-shm", "-journal"} {
		if base, ok := strings.CutSuffix(suffix, marker); ok && slices.Contains(sqliteExtensions, base) {
			return base
		}
	}
	return ""
}

// suffixIn reports whether path's extension (or SQLite sidecar base extension) is in extensions.
func suffixIn(path string, extensions map[string]bool) bool {
	suffix := lastSuffix(path)
	if base := sidecarBase(suffix); base != "" {
		suffix = base
	}
	return extensions[suffix]
}

func binaryExtension(path string) bool { return suffixIn(path, binaryExtensions()) }

func opaqueDocument(path string) bool { return suffixIn(path, opaqueDocuments()) }

func sqliteSidecar(path string) bool { return sidecarBase(lastSuffix(path)) != "" }

func pdf(path string) bool { return strings.HasSuffix(strings.ToLower(path), ".pdf") }

func image(path string) bool { return slices.Contains(imageExtensions, ext(path)) }

// binaryBytes reports whether sample contains a NUL byte or invalid UTF-8 (ignoring a truncated sequence at the very end).
func binaryBytes(sample []byte) bool {
	if len(sample) == 0 {
		return false
	}
	for _, c := range sample {
		if c == 0 {
			return true
		}
	}
	for i := 0; i < len(sample); {
		r, size := utf8.DecodeRune(sample[i:])
		if r == utf8.RuneError && size == 1 {
			return i < len(sample)-3
		}
		i += size
	}
	return false
}

// binaryText reports whether sampled command output appears binary based on extension, replacement runes, or >30% control characters.
func binaryText(path, sample string) bool {
	if binaryExtension(path) {
		return true
	}
	if sample == "" {
		return false
	}
	head := []rune(sample)
	total := len(head)
	head = head[:min(len(head), 1000)]
	controls := 0
	for _, c := range head {
		if c == utf8.RuneError {
			return true
		}
		if c < 32 && c != '\n' && c != '\r' && c != '\t' {
			controls++
		}
	}
	return float64(controls)/float64(min(total, 1000)) > 0.30
}

// describeBinary formats a one-line error describing a binary file's detected type and size.
func describeBinary(sample []byte, size int64) string {
	kind := tools.Identify(sample)
	if kind == "" {
		kind = "unknown binary"
	}
	var shown string
	switch {
	case size >= 1024*1024:
		shown = fmt.Sprintf("%.1f MB", float64(size)/(1024*1024))
	case size >= 1024:
		shown = fmt.Sprintf("%.1f KB", float64(size)/1024)
	default:
		shown = fmt.Sprintf("%d bytes", size)
	}
	return "Binary file (" + kind + ", " + shown + "), which cannot display as text."
}

// utf16Of detects UTF-16 endianness from a BOM or alternating zero bytes, returning "" if not UTF-16.
func utf16Of(sample []byte) string {
	switch {
	case len(sample) >= 2 && sample[0] == 0xfe && sample[1] == 0xff:
		return "utf-16-be"
	case len(sample) >= 2 && sample[0] == 0xff && sample[1] == 0xfe:
		return "utf-16-le"
	}
	odd, even := 0, 0
	for i, c := range sample {
		if c != 0 {
			continue
		}
		if i%2 == 1 {
			odd++
		} else {
			even++
		}
	}
	switch {
	case even == 0 && odd >= 2:
		return "utf-16-le"
	case odd == 0 && even >= 2:
		return "utf-16-be"
	}
	return ""
}

// decodeUTF16 decodes UTF-16 bytes to UTF-8, substituting U+FFFD for invalid code units or trailing odd bytes.
func decodeUTF16(data []byte, big bool) string {
	unit := func(i int) int {
		if big {
			return int(data[i])<<8 | int(data[i+1])
		}
		return int(data[i+1])<<8 | int(data[i])
	}
	var b strings.Builder
	i := 0
	for i+1 < len(data) {
		u := unit(i)
		switch {
		case u >= 0xd800 && u < 0xdc00:
			if i+3 >= len(data) {
				b.WriteRune(utf8.RuneError)
				return b.String()
			}
			if low := unit(i + 2); low >= 0xdc00 && low < 0xe000 {
				b.WriteRune(rune(0x10000 + (u-0xd800)<<10 + (low - 0xdc00)))
				i += 4
				continue
			}
			b.WriteRune(utf8.RuneError)
		case u >= 0xdc00 && u < 0xe000:
			b.WriteRune(utf8.RuneError)
		default:
			b.WriteRune(rune(u))
		}
		i += 2
	}
	if i < len(data) {
		b.WriteRune(utf8.RuneError)
	}
	return b.String()
}

// utf16Page decodes a UTF-16 file and returns the requested line window, total line count, and encoding.
func utf16Page(data []byte, offset, limit int) (string, int, string, bool) {
	encoding := utf16Of(data[:min(len(data), 512)])
	if encoding == "" {
		return "", 0, "", false
	}
	text := strings.TrimPrefix(decodeUTF16(data, encoding == "utf-16-be"), "\ufeff")
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	lo, hi := min(offset-1, len(lines)), min(offset-1+limit, len(lines))
	return strings.Join(lines[lo:hi], "\n"), len(lines), encoding, true
}
