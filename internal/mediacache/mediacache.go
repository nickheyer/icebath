// Package mediacache keeps the files people send the agent in the caches of a profile, the folders its sandboxes are handed too: each
// file under the kind of thing its bytes are, named after what it holds, and let go once nothing touched it for longer than the profile
// keeps them
package mediacache

import (
	"fmt"
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kinds of thing a file is, by what its bytes hold
const (
	Image    = "image"
	Audio    = "audio"
	Video    = "video"
	Document = "document"
)

// Caches of a profile that hold media, relative to its folder: one for each kind of file kept here, and the screenshots tools take
const (
	Images      = "cache/images"
	Sounds      = "cache/audio"
	Videos      = "cache/videos"
	Documents   = "cache/documents"
	Screenshots = "cache/screenshots"
	// Copies of files of this computer while they are sent on (Copy), never handed to a sandbox
	Sending = "cache/sending"
)

// The caches Sweep lets old files go from
var swept = []string{Images, Sounds, Videos, Documents, Screenshots}

// Where files of each kind are kept, and what their names begin with
var folders = map[string]struct{ cache, prefix string }{
	Image: {Images, "img"}, Audio: {Sounds, "audio"}, Video: {Videos, "video"}, Document: {Documents, "doc"},
}

// The longest a kept name may be, and the largest text file whose words are read out
const (
	nameLimit = 120
	textLimit = 100 << 10
)

// Ends of the names of files that hold text a person wrote, whose words are worth reading out when they are few
var texts = strs.Set(strings.Fields(".txt .md .markdown .csv .tsv .log .json .jsonl .ndjson .xml .yaml .yml .toml .ini .cfg .conf .env " +
	".properties .html .htm .css .scss .sass .less .py .pyi .js .mjs .cjs .ts .tsx .jsx .sh .bash .zsh .fish .ps1 .bat .c .h .cpp .cc " +
	".hpp .cs .java .kt .go .rs .rb .php .pl .lua .r .jl .swift .m .scala .clj .ex .exs .erl .sql .graphql .proto .tf .hcl .dockerfile " +
	".makefile .cmake .gradle .rst .tex .srt .vtt .diff .patch")...)

// A file that holds more bytes than it may
type TooLargeError struct {
	Limit int64
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("it is more than the %s a file may be", strs.Size(float64(e.Limit)))
}

// A file the disk has no room for a copy of
type NoRoomError struct {
	Free int64
}

func (e *NoRoomError) Error() string {
	return fmt.Sprintf("the disk has %s free, too little for a copy of it", strs.Size(float64(e.Free)))
}

// What was sent as one kind of thing and holds another that can't stand in for it, such as the page an address answers with once the
// image behind it is gone
type WrongKindError struct {
	// Image, Audio or Video
	Promised string
}

func (e *WrongKindError) Error() string {
	return "what arrived for it is no " + map[string]string{Image: "image", Audio: "sound", Video: "video"}[e.Promised]
}

// What is known of a file before its bytes are read
type Source struct {
	// Name the sender gave it and its media type, either empty when nothing tells
	Name, MIME string
	// What the sender or the app says it is: Image, Audio, Video or Document, empty when nothing says
	Kind string
}

// A file kept in a cache of the profile
type Kept struct {
	Path string
	// What its bytes are: Image, Audio, Video or Document
	Kind string
	MIME string
	// Name of the file as the sender gave it, cleaned of what a file name should not hold; what it was kept as when the sender gave none
	Name string
	Size int64
	// The same bytes were kept before, and are kept once
	Known bool
}

// Folder of a cache of the profile, made when missing and open to its owner alone
func Folder(cfg *config.Config, cache string) (string, error) {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(cache))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// A name a file may be kept under: letters, digits, dots, dashes and underscores of the last part of what the sender called it, the rest
// underscores, never hidden and never long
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
	// A long name keeps its ending, which says what the file is
	if runes := []rune(name); len(runes) > nameLimit {
		ext := []rune(filepath.Ext(name))
		if len(ext) > 16 {
			ext = nil
		}
		name = string(runes[:nameLimit-len(ext)]) + string(ext)
	}
	return name
}

// What a kept document was called by its sender, which its name in the cache ends with; the name itself for any other file
func Called(name string) string {
	rest, ok := strings.CutPrefix(name, folders[Document].prefix+"_")
	if !ok || len(rest) < 18 || rest[16] != '_' || strings.Trim(rest[:16], "0123456789abcdef") != "" {
		return name
	}
	return rest[17:]
}

// The words of a kept file a person can read, where it holds text and little of it; false for anything else
func Text(kept Kept) (string, bool) {
	base, _, _ := mime.ParseMediaType(kept.MIME)
	if kept.Kind != Document || kept.Size > textLimit || !texts[strings.ToLower(filepath.Ext(kept.Path))] && !strings.HasPrefix(base, "text/") {
		return "", false
	}
	data, err := os.ReadFile(kept.Path)
	if err != nil || len(data) > textLimit || !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		return "", false
	}
	return string(data), true
}

// Lets go of the files of the profile's media caches nothing touched for longer than the age, and says how many went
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

// Lets go of the copies of files sent on that nothing touched since the cutoff, those a send that ended without letting them go left, and
// of the folders left empty; says how many copies went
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
	// The deepest first, so a folder whose folders went goes too; one that holds anything is left, which Remove refuses on its own
	for i := len(folders) - 1; i >= 0; i-- {
		os.Remove(folders[i])
	}
	return removed
}
