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
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How much of a file is read to tell what it is
const headSize = 512

// What a file ends with by its media type, for one whose bytes and name say nothing of it
var endings = map[string]string{
	"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif", "image/webp": ".webp", "image/heic": ".heic", "image/heif": ".heif",
	"image/bmp": ".bmp", "image/tiff": ".tiff", "image/avif": ".avif", "image/svg+xml": ".svg",
	"audio/ogg": ".ogg", "audio/opus": ".opus", "audio/mpeg": ".mp3", "audio/mp4": ".m4a", "audio/m4a": ".m4a", "audio/x-m4a": ".m4a",
	"audio/wav": ".wav", "audio/x-wav": ".wav", "audio/aac": ".aac", "audio/amr": ".amr", "audio/flac": ".flac", "audio/webm": ".webm",
	"video/mp4": ".mp4", "video/quicktime": ".mov", "video/webm": ".webm", "video/x-matroska": ".mkv", "video/x-msvideo": ".avi",
	"video/3gpp": ".3gp", "application/pdf": ".pdf", "text/plain": ".txt", "text/markdown": ".md", "text/csv": ".csv", "text/html": ".html",
	"application/json": ".json", "application/zip": ".zip", "application/xml": ".xml",
}

// Kinds of file by how their names end, for telling what a sender calls a file
var named = map[string]string{
	".jpg": Image, ".jpeg": Image, ".png": Image, ".gif": Image, ".webp": Image, ".bmp": Image, ".heic": Image, ".heif": Image, ".avif": Image,
	".tif": Image, ".tiff": Image, ".jxl": Image,
	".ogg": Audio, ".oga": Audio, ".opus": Audio, ".mp3": Audio, ".m4a": Audio, ".m4b": Audio, ".wav": Audio, ".aac": Audio, ".flac": Audio,
	".amr": Audio, ".awb": Audio, ".mp2": Audio, ".mpga": Audio, ".weba": Audio, ".caf": Audio, ".aiff": Audio, ".aif": Audio, ".silk": Audio,
	".slk": Audio, ".mid": Audio, ".midi": Audio, ".wma": Audio, ".mka": Audio,
	".mp4": Video, ".m4v": Video, ".mov": Video, ".webm": Video, ".mkv": Video, ".avi": Video, ".3gp": Video, ".ogv": Video, ".wmv": Video,
	".asf": Video, ".flv": Video, ".mpg": Video, ".mpeg": Video,
}

// What the sender calls the file: the kind named, otherwise what its media type or the end of its name says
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
	return named[strings.ToLower(filepath.Ext(s.Name))]
}

// Keeps the bytes of a file in the cache of the kind of thing they are, and tells what they turned out to be. What the bytes begin with
// says what they are before the sender does: an image sent as a file is an image, and what was sent as an image and holds none is
// refused. More bytes than the limit are refused, no limit when it is zero. The same bytes are kept once, however often they are sent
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
		// A container of sound and pictures that the sender calls sound holds sound alone
		kept.Kind, kept.MIME = Audio, strings.Replace(found.mime, "video/", "audio/", 1)
		if ext == ".mp4" {
			ext = ".m4a"
		}
	case found.either && claimed == Video && found.kind == Audio:
		kept.Kind, kept.MIME, ext = Video, "video/ogg", ".ogv"
	case claimed == Image && found.kind == Document && declared != "image/svg+xml" && given != ".svg", claimed == Image && found.kind == "",
		found.text && (claimed == Audio || claimed == Video):
		// A page or some text where an image, sound or a video was promised, or bytes nothing is known of where an image was
		return Kept{}, &WrongKindError{Promised: claimed}
	case found.kind == "":
		// Nothing tells what the bytes are, so the sender is taken at their word
		kept.Kind = strs.Filled(claimed, Document)
	}
	if kept.MIME == "" || kept.MIME == "text/plain" || kept.MIME == "application/zip" || kept.MIME == "application/gzip" {
		// The sender knows better what kind of text or archive it is than its first bytes tell
		if declared != "" && declared != "application/octet-stream" {
			kept.MIME = declared
		} else if byName := mime.TypeByExtension(given); byName != "" {
			kept.MIME, _, _ = mime.ParseMediaType(byName)
		} else if kept.MIME == "" {
			kept.MIME = "application/octet-stream"
		}
	}
	if ext == "" {
		// The end of the name the sender gave where it fits the kind, otherwise what the media type ends with, otherwise what most files of
		// the kind end with, as what reads sound or video goes by the end of a name
		switch {
		case named[given] == kept.Kind || kept.Kind == Document && given != "":
			ext = given
		case endings[kept.MIME] != "":
			ext = endings[kept.MIME]
		case kept.Kind == Audio:
			ext = ".ogg"
		case kept.Kind == Video:
			ext = ".mp4"
		}
	}
	kept.Name = Clean(source.Name)
	place := folders[kept.Kind]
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
	// A file is named after what it holds, so the same bytes land on the same file
	name := place.prefix + "_" + hex.EncodeToString(sum.Sum(nil))[:16]
	if kept.Kind == Document {
		// A document keeps the name the sender gave it, which says more of it than its bytes do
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
		// Kept before: it counts as new again, so it is not let go while it is still talked of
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

// Bytes a copy of a file sent on leaves free on its disk at least
const copyRoom = 256 << 20

// Copies the file at the path into the cache of the files being sent on, in a folder of this process named after what the file holds as
// the caches name files, under the name given, open to the owner alone: the copy a sender reads in place of the file, so what it sends is
// what was read here. The same bytes under the same name land on the same copy. A file of more bytes than the limit is refused with a
// TooLargeError, and one the disk has no room to copy with a NoRoomError, nothing copied. The path is one whose links were resolved: a
// link found there now, or another file put in its place as it is opened, is refused, so the bytes copied are those of the file judged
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
		return Kept{}, errors.New("it is not a regular file")
	case !os.SameFile(there, info):
		return Kept{}, errors.New("another file took its place as it was read")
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
	name = filepath.Base(name)
	if name == "." || name == string(filepath.Separator) || strings.TrimSpace(name) == "" {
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

// Lets go of a copy Copy made, and of the folder it was in once that holds nothing. A path outside the cache of files being sent is left
// alone
func Uncopy(cfg *config.Config, path string) {
	root := filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(Sending))
	if !strings.HasPrefix(filepath.Clean(path), root+string(filepath.Separator)) {
		return
	}
	os.Remove(path)
	// A folder that still holds a copy is left, which Remove refuses on its own
	os.Remove(filepath.Dir(path))
}

// Whether the path is a copy Copy made in the cache of files being sent of the profile, and is still there
func Copied(cfg *config.Config, path string) bool {
	root := filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(Sending))
	return strings.HasPrefix(filepath.Clean(path), root+string(filepath.Separator)) && fsx.IsFile(path)
}
