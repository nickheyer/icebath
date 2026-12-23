package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// maxStored caps the character length of a single cached page file on disk.
const maxStored = 2_000_000

// Markers inserted when truncating extracted page content.
const (
	Omitted   = "[... middle omitted, see footer ...]"
	Truncated = "[TRUNCATED]"
	SavedTo   = "Full text saved to: "
)

// Binary file signature prefixes that should never be returned as page text.
var binaryKinds = []string{"SQLite", "ZIP", "gzip", "bzip2", "xz", "7-Zip", "ELF", "Mach-O", "PNG", "JPEG", "GIF", "TIFF", "FLAC", "Ogg"}

// head extracts up to n leading ISO-8859-1-compatible bytes from content.
func head(content string, n int) string {
	var b strings.Builder
	for _, r := range content {
		if n--; n < 0 {
			break
		}
		if r <= 0xFF {
			b.WriteByte(byte(r))
		}
	}
	return b.String()
}

// binaryKind returns the binary file type if content begins with a known binary signature, or "".
func binaryKind(content string) string {
	leading := strings.ReplaceAll(head(content, 32), "\x00", "")
	for _, signature := range tools.Signatures {
		prefix := strings.ReplaceAll(signature.Prefix, "\x00", "")
		if prefix == "" || !strings.HasPrefix(leading, prefix) {
			continue
		}
		for _, kind := range binaryKinds {
			if strings.HasPrefix(signature.Name, kind) {
				return signature.Name
			}
		}
	}
	return ""
}

// documentKind identifies document formats supported by document.Reader from leading bytes.
func documentKind(content string) string {
	leading := head(content, 1024)
	switch {
	case strings.Contains(leading, "%PDF-"):
		return "PDF document"
	case strings.HasPrefix(leading, "PK\x03\x04"):
		return "ZIP archive (also docx/xlsx/jar/apk)"
	case strings.HasPrefix(leading, "\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"):
		return "Office document (doc/xls/ppt)"
	case strings.HasPrefix(leading, `{\rtf`):
		return "RTF document"
	case strings.HasPrefix(leading, "SQLite format 3\x00"):
		return "SQLite database"
	}
	return ""
}

// kindExtension returns the default file extension for a document kind when the URL omits an extension, or "" for other kinds.
func kindExtension(kind string) string {
	switch kind {
	case "PDF document":
		return ".pdf"
	case "RTF document":
		return ".rtf"
	case "SQLite database":
		return ".sqlite"
	}
	return ""
}

// Inline base64 data-URL images as a markdown image, in parentheses, and bare, each compiled on first use.
var (
	markdownImage = lazyRegexp(`!\[([^\]]*)\]\(\s*data:image/[^;]+;base64,[A-Za-z0-9+/=\s]+\)`)
	bracedImage   = lazyRegexp(`\(\s*data:image/[^;]+;base64,[A-Za-z0-9+/=\s]+\)`)
	bareImage     = lazyRegexp(`data:image/[^;]+;base64,[A-Za-z0-9+/=]+`)
)

// images replaces inline base64 data-URL images with [IMAGE] placeholders.
func images(text string) string {
	markdown := markdownImage()
	text = markdown.ReplaceAllStringFunc(text, func(match string) string {
		if alt := strings.TrimSpace(markdown.FindStringSubmatch(match)[1]); alt != "" {
			return "[IMAGE: " + alt + "]"
		}
		return "[IMAGE]"
	})
	return bareImage().ReplaceAllString(bracedImage().ReplaceAllString(text, "[IMAGE]"), "[IMAGE]")
}

// truncate enforces character limits on extracted pages and updates truncation metrics.
func (r *registrant) truncate(cfg *config.Config, pages []*web.Page, limit int, record map[string]any) {
	for _, page := range pages {
		switch {
		case page == nil:
		case page.Error != "":
			if page.Content != "" {
				page.Content, page.Stored, _ = r.window(cfg, images(page.Content), page.URL, limit)
			}
		case page.Content == "":
		case binaryKind(page.Content) != "":
			page.Error = fmt.Sprintf("URL returned binary content (%s), not a page. Download it with the terminal (curl -L -o) and use read_file (SQLite/Office/PDF auto-extract) or terminal utilities on the file.", binaryKind(page.Content))
			page.Content = ""
		default:
			clean := images(page.Content)
			text, stored, cut := r.window(cfg, clean, page.URL, limit)
			page.Content, page.Stored = text, stored
			if cut {
				record["pages_truncated"] = record["pages_truncated"].(int) + 1
				record["truncation_metrics"] = append(record["truncation_metrics"].([]any),
					map[string]any{"url": page.URL, "original_size": len([]rune(clean)), "sent_size": len([]rune(text))})
			}
		}
	}
}

// window returns content unchanged if within limit, or head+tail excerpts with a saved-file footer and the path of the saved file.
func (r *registrant) window(cfg *config.Config, content, url string, limit int) (text, stored string, cut bool) {
	runes := []rune(content)
	if len(runes) <= limit {
		return content, "", false
	}
	headBudget := int(float64(limit) * 0.75)
	tailBudget := limit - headBudget
	front := runes[:headBudget]
	back := runes[len(runes)-tailBudget:]
	if at := lastIndex(front, '\n'); float64(at) > float64(headBudget)*0.5 {
		front = front[:at]
	}
	if at := slices.Index(back, '\n'); at >= 0 && float64(at) < float64(tailBudget)*0.5 {
		back = back[at+1:]
	}
	footer := []string{"", Truncated,
		fmt.Sprintf("Showing %s chars (head) + %s chars (tail) of %s total clean characters.", strs.Thousands(len(front)), strs.Thousands(len(back)), strs.Thousands(len(runes)))}
	if stored = save(cfg, url, content); stored != "" {
		stored = r.terminal.Visible(cfg, stored)
		middle := strings.Count(string(front), "\n") + 2
		footer = append(footer, SavedTo+stored,
			fmt.Sprintf(`To read the omitted middle: read_file path="%s" offset=%d limit=200. The file is the complete page, so raise or lower offset to page through it.`, stored, middle))
	} else {
		footer = append(footer, "Full text could not be stored. Run web_extract again on a more specific URL, or open it in the browser for the complete page.")
	}
	return string(front) + "\n\n" + Omitted + "\n\n" + string(back) + "\n" + strings.Join(footer, "\n"), stored, true
}

func lastIndex(runes []rune, r rune) int {
	for i := len(runes) - 1; i >= 0; i-- {
		if runes[i] == r {
			return i
		}
	}
	return -1
}

// save writes full page content to the cache directory, truncating at maxStored if needed.
func save(cfg *config.Config, url, content string) string {
	dir, err := cacheDir(cfg)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(url))
	path := filepath.Join(dir, fmt.Sprintf("%s-%s.md", hostSlug(url), hex.EncodeToString(sum[:])[:10]))
	if n := utf8.RuneCountInString(content); n > maxStored {
		content = strs.Head(content, maxStored) + fmt.Sprintf("\n\n[... stored copy truncated at %s of %s chars. Extract a more specific URL for the rest ...]", strs.Thousands(maxStored), strs.Thousands(n))
	}
	if fsx.Write(path, []byte(content), 0o600) != nil {
		return ""
	}
	return path
}
