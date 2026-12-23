// Package mediacache stores received and outgoing media files in per-profile caches, organized by content type and pruned by retention age.
package mediacache

import (
	"fmt"
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Media file categories detected from file content.
const (
	Image    = "image"
	Audio    = "audio"
	Video    = "video"
	Document = "document"
)

// Profile-relative cache subdirectories.
const (
	Images      = "cache/images"
	Sounds      = "cache/audio"
	Videos      = "cache/videos"
	Documents   = "cache/documents"
	Screenshots = "cache/screenshots"
	// Staging directory for outgoing files (Copy), not mounted in sandboxes.
	Sending = "cache/sending"
)

// Cache directories pruned by Sweep.
var swept = []string{Images, Sounds, Videos, Documents, Screenshots}

// folder is a media kind's cache directory and filename prefix.
type folder struct{ cache, prefix string }

// folderOf returns the cache directory and filename prefix for media kind, or the zero folder for an unknown kind.
func folderOf(kind string) folder {
	switch kind {
	case Image:
		return folder{Images, "img"}
	case Audio:
		return folder{Sounds, "audio"}
	case Video:
		return folder{Videos, "video"}
	case Document:
		return folder{Documents, "doc"}
	}
	return folder{}
}

// Maximum sanitized filename length and maximum readable text file size.
const (
	nameLimit = 120
	textLimit = 100 << 10
)

// File extensions eligible for inline text extraction.
var texts = sync.OnceValue(func() map[string]bool {
	return strs.Set(strings.Fields(".txt .md .markdown .csv .tsv .log .json .jsonl .ndjson .xml .yaml .yml .toml .ini .cfg .conf .env " +
		".properties .html .htm .css .scss .sass .less .py .pyi .js .mjs .cjs .ts .tsx .jsx .sh .bash .zsh .fish .ps1 .bat .c .h .cpp .cc " +
		".hpp .cs .java .kt .go .rs .rb .php .pl .lua .r .jl .swift .m .scala .clj .ex .exs .erl .sql .graphql .proto .tf .hcl .dockerfile " +
		".makefile .cmake .gradle .rst .tex .srt .vtt .diff .patch")...)
})

// TooLargeError indicates a file exceeded the configured byte limit.
type TooLargeError struct {
	Limit int64
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("exceeds the %s file size limit", strs.Size(float64(e.Limit)))
}

// NoRoomError indicates insufficient free disk space to stage a file copy.
type NoRoomError struct {
	Free int64
}

func (e *NoRoomError) Error() string {
	return fmt.Sprintf("only %s free on disk, insufficient to copy file", strs.Size(float64(e.Free)))
}

// WrongKindError indicates file contents did not match the declared media kind.
type WrongKindError struct {
	// Image, Audio, or Video.
	Promised string
}

func (e *WrongKindError) Error() string {
	return "received content is not a valid " + map[string]string{Image: "image", Audio: "audio file", Video: "video"}[e.Promised]
}

// Source describes caller-supplied metadata before content is read.
type Source struct {
	// Caller-supplied filename and MIME type, if known.
	Name, MIME string
	// Declared kind (Image, Audio, Video, or Document), if known.
	Kind string
}

// Kept describes a media file stored in a profile cache.
type Kept struct {
	Path string
	// Detected content kind (Image, Audio, Video, or Document).
	Kind string
	MIME string
	// Sanitized filename from Source, or the generated cache filename if empty.
	Name string
	Size int64
	// True if identical content already existed in the cache.
	Known bool
}

// Folder returns the profile cache subdirectory path, creating it with 0700 permissions.
func Folder(cfg *config.Config, cache string) (string, error) {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(cache))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// Clean sanitizes a filename to safe characters, strips leading dots, and truncates long names while preserving extensions.
func Clean(name string) string {
	name = filepath.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	if name == "." || name == "/" {
		return ""
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, name)
	name = strings.TrimLeft(name, ".")
	if strings.Trim(name, "_.") == "" {
		return ""
	}
	// Preserve the extension when truncating long names.
	if runes := []rune(name); len(runes) > nameLimit {
		ext := []rune(filepath.Ext(name))
		if len(ext) > 16 {
			ext = nil
		}
		name = string(runes[:nameLimit-len(ext)]) + string(ext)
	}
	return name
}

// Called extracts the original sanitized filename from a cached document name, or returns name as-is.
func Called(name string) string {
	rest, ok := strings.CutPrefix(name, folderOf(Document).prefix+"_")
	if !ok || len(rest) < 18 || rest[16] != '_' || strings.Trim(rest[:16], "0123456789abcdef") != "" {
		return name
	}
	return rest[17:]
}

// Text reads and returns UTF-8 text content for small text documents.
func Text(kept Kept) (string, bool) {
	base, _, _ := mime.ParseMediaType(kept.MIME)
	if kept.Kind != Document || kept.Size > textLimit || !texts()[strings.ToLower(filepath.Ext(kept.Path))] && !strings.HasPrefix(base, "text/") {
		return "", false
	}
	data, err := os.ReadFile(kept.Path)
	if err != nil || len(data) > textLimit || !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		return "", false
	}
	return string(data), true
}

// Sweep deletes cached files and stale outgoing copies older than age, returning the number removed.
func Sweep(cfg *config.Config, age time.Duration) int {
	if age <= 0 {
		return 0
	}
	cutoff := time.Now().Add(-age)
	removed := 0
	for _, cache := range swept {
		dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(cache))
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
				continue
			}
			if os.Remove(filepath.Join(dir, entry.Name())) == nil {
				removed++
			}
		}
	}
	return removed + sweepCopies(cfg, cutoff)
}

// sweepCopies deletes stale staged outgoing files and empty parent directories, returning the number of files removed.
func sweepCopies(cfg *config.Config, cutoff time.Time) int {
	root := filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(Sending))
	removed := 0
	var folders []string
	filepath.WalkDir(root, func(at string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case entry.IsDir():
			if at != root {
				folders = append(folders, at)
			}
			return nil
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && info.ModTime().Before(cutoff) && os.Remove(at) == nil {
			removed++
		}
		return nil
	})
	// Remove deepest directories first so nested empty parents are cleaned up; non-empty directories fail os.Remove.
	for i := len(folders) - 1; i >= 0; i-- {
		os.Remove(folders[i])
	}
	return removed
}
