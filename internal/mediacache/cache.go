package mediacache

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Number of leading bytes read for content sniffing.
const headSize = 512

// Default file extensions by MIME type.
var endings = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif", "image/webp": ".webp", "image/heic": ".heic", "image/heif": ".heif",
		"image/bmp": ".bmp", "image/tiff": ".tiff", "image/avif": ".avif", "image/svg+xml": ".svg",
		"audio/ogg": ".ogg", "audio/opus": ".opus", "audio/mpeg": ".mp3", "audio/mp4": ".m4a", "audio/m4a": ".m4a", "audio/x-m4a": ".m4a",
		"audio/wav": ".wav", "audio/x-wav": ".wav", "audio/aac": ".aac", "audio/amr": ".amr", "audio/flac": ".flac", "audio/webm": ".webm",
		"video/mp4": ".mp4", "video/quicktime": ".mov", "video/webm": ".webm", "video/x-matroska": ".mkv", "video/x-msvideo": ".avi",
		"video/3gpp": ".3gp", "application/pdf": ".pdf", "text/plain": ".txt", "text/markdown": ".md", "text/csv": ".csv", "text/html": ".html",
		"application/json": ".json", "application/zip": ".zip", "application/xml": ".xml",
	}
})

// Media kinds mapped by filename extension.
var named = sync.OnceValue(func() map[string]string {
	return map[string]string{
		".jpg": Image, ".jpeg": Image, ".png": Image, ".gif": Image, ".webp": Image, ".bmp": Image, ".heic": Image, ".heif": Image, ".avif": Image,
		".tif": Image, ".tiff": Image, ".jxl": Image,
		".ogg": Audio, ".oga": Audio, ".opus": Audio, ".mp3": Audio, ".m4a": Audio, ".m4b": Audio, ".wav": Audio, ".aac": Audio, ".flac": Audio,
		".amr": Audio, ".awb": Audio, ".mp2": Audio, ".mpga": Audio, ".weba": Audio, ".caf": Audio, ".aiff": Audio, ".aif": Audio, ".silk": Audio,
		".slk": Audio, ".mid": Audio, ".midi": Audio, ".wma": Audio, ".mka": Audio,
		".mp4": Video, ".m4v": Video, ".mov": Video, ".webm": Video, ".mkv": Video, ".avi": Video, ".3gp": Video, ".ogv": Video, ".wmv": Video,
		".asf": Video, ".flv": Video, ".mpg": Video, ".mpeg": Video,
	}
})

// claims infers the declared media kind from Source.Kind, MIME type, or filename extension.
func (s Source) claims() string {
	switch s.Kind {
	case Image, Audio, Video:
		return s.Kind
	}
	base, _, _ := mime.ParseMediaType(s.MIME)
	if family, _, ok := strings.Cut(strings.ToLower(base), "/"); ok {
		switch family {
		case Image, Audio, Video:
			return family
		}
	}
	return named()[strings.ToLower(filepath.Ext(s.Name))]
}

// Keep reads body up to limit bytes, sniffs its actual format, rejects mismatched or oversized payloads, and stores a deduplicated file in the profile cache.
func Keep(cfg *config.Config, source Source, body io.Reader, limit int64) (Kept, error) {
	head := make([]byte, headSize)
	n, err := io.ReadFull(body, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return Kept{}, err
	}
	head = head[:n]
	claimed := source.claims()
	found := sniff(head, claimed == Audio)
	declared, _, _ := mime.ParseMediaType(source.MIME)
	declared = strings.ToLower(declared)
	given := strings.ToLower(filepath.Ext(source.Name))
	kept := Kept{Kind: found.kind, MIME: found.mime}
	ext := found.ext
	switch {
	case found.either && claimed == Audio && found.kind == Video:
		// Treat dual-use containers declared as audio as audio-only.
		kept.Kind, kept.MIME = Audio, strings.Replace(found.mime, "video/", "audio/", 1)
		if ext == ".mp4" {
			ext = ".m4a"
		}
	case found.either && claimed == Video && found.kind == Audio:
		kept.Kind, kept.MIME, ext = Video, "video/ogg", ".ogv"
	case claimed == Image && found.kind == Document && declared != "image/svg+xml" && given != ".svg", claimed == Image && found.kind == "",
		found.text && (claimed == Audio || claimed == Video):
		// Reject HTML/plain text or unknown bytes when media was promised.
		return Kept{}, &WrongKindError{Promised: claimed}
	case found.kind == "":
		// Fall back to declared kind when content bytes are unrecognized.
		kept.Kind = strs.Filled(claimed, Document)
	}
	if kept.MIME == "" || kept.MIME == "text/plain" || kept.MIME == "application/zip" || kept.MIME == "application/gzip" {
		// Prefer declared MIME type for generic text or archive formats.
		if declared != "" && declared != "application/octet-stream" {
			kept.MIME = declared
		} else if byName := mime.TypeByExtension(given); byName != "" {
			kept.MIME, _, _ = mime.ParseMediaType(byName)
		} else if kept.MIME == "" {
			kept.MIME = "application/octet-stream"
		}
	}
	if ext == "" {
		// Pick extension from filename, MIME type, or kind default so media players detect the format.
		switch {
		case named()[given] == kept.Kind || kept.Kind == Document && given != "":
			ext = given
		case endings()[kept.MIME] != "":
			ext = endings()[kept.MIME]
		case kept.Kind == Audio:
			ext = ".ogg"
		case kept.Kind == Video:
			ext = ".mp4"
		}
	}
	kept.Name = Clean(source.Name)
	place := folderOf(kept.Kind)
	dir, err := Folder(cfg, place.cache)
	if err != nil {
		return Kept{}, err
	}
	part, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return Kept{}, err
	}
	defer os.Remove(part.Name())
	sum := sha256.New()
	var rest io.Reader = body
	if limit > 0 {
		rest = io.LimitReader(body, max(limit+1-int64(len(head)), 0))
	}
	size, err := io.Copy(io.MultiWriter(part, sum), io.MultiReader(strings.NewReader(string(head)), rest))
	if closing := part.Close(); err == nil {
		err = closing
	}
	if err != nil {
		return Kept{}, err
	}
	if limit > 0 && size > limit {
		return Kept{}, &TooLargeError{Limit: limit}
	}
	kept.Size = size
	// Content-addressed filename deduplicates identical payloads.
	name := place.prefix + "_" + hex.EncodeToString(sum.Sum(nil))[:16]
	if kept.Kind == Document {
		// Preserve original sanitized filename on cached documents.
		called := kept.Name
		if called == "" {
			called = "file" + ext
		}
		name += "_" + called
	} else {
		name += ext
	}
	if kept.Name == "" {
		kept.Name = name
	}
	kept.Path = filepath.Join(dir, name)
	if info, err := os.Stat(kept.Path); err == nil && info.Mode().IsRegular() && info.Size() == size {
		// Refresh mtime on cache hit so retention treats it as recently used.
		now := time.Now()
		os.Chtimes(kept.Path, now, now)
		kept.Known = true
		return kept, nil
	}
	if err := os.Chmod(part.Name(), 0o600); err != nil {
		return Kept{}, err
	}
	if err := os.Rename(part.Name(), kept.Path); err != nil {
		return Kept{}, err
	}
	return kept, nil
}

// Minimum free disk space required when staging outgoing copies.
const copyRoom = 256 << 20

// Copy validates and copies a regular file into the outgoing staging cache with 0600 permissions, rejecting symlinks, concurrent replacements, size limits, and low disk space.
func Copy(cfg *config.Config, path, name string, limit int64) (Kept, error) {
	there, err := os.Lstat(path)
	if err != nil {
		return Kept{}, err
	}
	source, err := os.Open(path)
	if err != nil {
		return Kept{}, err
	}
	defer source.Close()
	info, err := source.Stat()
	switch {
	case err != nil:
		return Kept{}, err
	case !there.Mode().IsRegular() || !info.Mode().IsRegular():
		return Kept{}, errors.New("not a regular file")
	case !os.SameFile(there, info):
		return Kept{}, errors.New("file changed while reading")
	case limit > 0 && info.Size() > limit:
		return Kept{}, &TooLargeError{Limit: limit}
	}
	dir, err := Folder(cfg, Sending+"/"+strconv.Itoa(os.Getpid()))
	if err != nil {
		return Kept{}, err
	}
	if free, _, ok := fsx.Disk(dir); ok && info.Size() > free-copyRoom {
		return Kept{}, &NoRoomError{Free: free}
	}
	part, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return Kept{}, err
	}
	defer os.Remove(part.Name())
	sum := sha256.New()
	var body io.Reader = source
	if limit > 0 {
		body = io.LimitReader(source, limit+1)
	}
	size, err := io.Copy(io.MultiWriter(part, sum), body)
	if closing := part.Close(); err == nil {
		err = closing
	}
	switch {
	case err != nil:
		return Kept{}, err
	case limit > 0 && size > limit:
		return Kept{}, &TooLargeError{Limit: limit}
	}
	name = filepath.Base(strings.TrimSpace(name))
	if name == "." || name == ".." || name == "/" || name == string(filepath.Separator) || strings.TrimSpace(name) == "" ||
		strings.ContainsRune(name, '/') || strings.ContainsRune(name, filepath.Separator) || strings.ContainsRune(name, 0) {
		name = "file"
	}
	folder := filepath.Join(dir, hex.EncodeToString(sum.Sum(nil))[:16])
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return Kept{}, err
	}
	if err := os.Chmod(part.Name(), 0o600); err != nil {
		return Kept{}, err
	}
	kept := Kept{Path: filepath.Join(folder, name), Kind: Document, Name: name, Size: size}
	if err := os.Rename(part.Name(), kept.Path); err != nil {
		return Kept{}, err
	}
	return kept, nil
}

// Uncopy removes a staged file created by Copy and deletes its parent directory if empty.
func Uncopy(cfg *config.Config, path string) {
	root := filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(Sending))
	if !strings.HasPrefix(filepath.Clean(path), root+string(filepath.Separator)) {
		return
	}
	os.Remove(path)
	// Remove leaves non-empty parent directories intact.
	os.Remove(filepath.Dir(path))
}

// Copied reports whether path is an existing staged file created by Copy in the active profile.
func Copied(cfg *config.Config, path string) bool {
	root := filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(Sending))
	return strings.HasPrefix(filepath.Clean(path), root+string(filepath.Separator)) && fsx.IsFile(path)
}
