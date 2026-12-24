package packages

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

var (
	failedInstall  = lazyRegexp(`(?i)failed to install: `)
	missingArchive = lazyRegexp(`(?i)archive-v0[\\/][^\s` + "`" + `'"]+.*\(os error [23]\)`)
	projectName    = lazyRegexp(`^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?$`)
	distInfo       = lazyRegexp(`^(.+?)-[^-]+\.dist-info$`)
	pep503         = lazyRegexp(`[-_.]+`)
	wheelVersion   = lazyRegexp(`(?m)^[wW][hH][eE][eE][lL]-[vV][eE][rR][sS][iI][oO][nN][ \t]*:`)
)

// cacheFile is a dist-info file checked for torn writes, along with any required header pattern.
type cacheFile struct {
	name   string
	header *regexp.Regexp
}

// cacheFiles lists the dist-info files checked for torn writes.
var cacheFiles = sync.OnceValue(func() []cacheFile {
	return []cacheFile{{"WHEEL", wheelVersion()}, {"METADATA", nil}, {"RECORD", nil}}
})

// normalName converts a Python package name to PEP 503 normalized form for uv's cache.
func normalName(name string) string {
	return strings.ToLower(pep503().ReplaceAllString(name, "-"))
}

// failedCached parses uv output for package names with corrupt cached wheel or RECORD files.
func failedCached(output string) map[string]bool {
	names := map[string]bool{}
	lowered := strings.ToLower(output)
	if !missingArchive().MatchString(output) && !strings.Contains(lowered, "the wheel is invalid") && !strings.Contains(lowered, "`record` file is invalid") {
		return names
	}
	failed := failedInstall()
	projectPattern := projectName()
	for pos := 0; pos < len(output); {
		loc := failed.FindStringIndex(output[pos:])
		if loc == nil {
			break
		}
		start := pos + loc[1]
		end := wheelEnd(output, start)
		if end < 0 {
			pos += loc[0] + 1
			continue
		}
		head, _, _ := strings.Cut(output[start:end], "-")
		if projectPattern.MatchString(head) {
			names[normalName(head)] = true
		}
		pos = end
	}
	return names
}

// wheelEnd returns the end offset of the shortest .whl filename starting at start, or -1 if none is found.
func wheelEnd(text string, start int) int {
	for i := start; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if unicode.IsSpace(r) || r == '(' || r == ')' {
			return -1
		}
		i += size
		if len(text)-i >= 4 && strings.EqualFold(text[i:i+4], ".whl") {
			after, _ := utf8.DecodeRuneInString(text[i+4:])
			if i+4 == len(text) || !(after == '_' || unicode.IsLetter(after) || unicode.IsNumber(after)) {
				return i + 4
			}
		}
	}
	return -1
}

// archiveRoot returns the uv archive-v0 cache directory if it exists as a real directory.
func archiveRoot(cache string) string {
	archive := filepath.Join(cache, "archive-v0")
	if st, err := os.Lstat(archive); err != nil || !st.IsDir() || junction(archive) {
		return ""
	}
	return archive
}

// corruptEntries scans uv's unpacked archive cache and returns corrupt bucket IDs keyed by package name.
func corruptEntries(cache string) map[string][]string {
	found := map[string][]string{}
	archive := archiveRoot(cache)
	if archive == "" {
		return found
	}
	buckets, _ := os.ReadDir(archive)
	projectPattern := projectName()
	distPattern := distInfo()
	files := cacheFiles()
	for _, bucket := range buckets {
		dir := filepath.Join(archive, bucket.Name())
		if !bucket.IsDir() || bucket.Type()&fs.ModeSymlink != 0 || junction(dir) {
			continue
		}
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			m := distPattern.FindStringSubmatch(entry.Name())
			if m == nil || !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 || !projectPattern.MatchString(m[1]) {
				continue
			}
			for _, file := range files {
				if torn(filepath.Join(dir, entry.Name(), file.name), file.header) {
					name := normalName(m[1])
					found[name] = append(found[name], bucket.Name())
					break
				}
			}
		}
	}
	return found
}

// corruptCached returns the set of package names with corrupt entries in the uv cache.
func corruptCached(cache string) map[string]bool {
	out := map[string]bool{}
	for name := range corruptEntries(cache) {
		out[name] = true
	}
	return out
}

// torn reports whether a cached file is missing, empty, contains NUL bytes, or is missing its expected header.
// Symlinks and unreadable files are treated as intact.
func torn(path string, header *regexp.Regexp) bool {
	if st, err := os.Lstat(path); err == nil && st.Mode()&fs.ModeSymlink != 0 {
		return false
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	defer f.Close()
	seen, empty := header == nil, true
	var carry []byte
	buf := make([]byte, 65536)
	for {
		n, err := io.ReadFull(f, buf)
		if n > 0 {
			empty = false
			data := buf[:n]
			if bytes.IndexByte(data, 0) >= 0 {
				return true
			}
			if !seen {
				window := append(carry, data...)
				seen = header.Match(window)
				carry = bytes.Clone(window[max(0, len(window)-64):])
			}
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return false
		}
	}
	return empty || !seen
}

// removeCorrupt deletes corrupt unpacked cache entries for names while holding the uv cache lock. It waits at most 10 seconds for that
// lock, and no longer than ctx lasts.
func removeCorrupt(ctx context.Context, cache string, names []string) error {
	archive := archiveRoot(cache)
	if len(names) == 0 || runtime.GOOS == "windows" || archive == "" {
		return nil
	}
	release, err := fsx.Lock(ctx, filepath.Join(cache, ".lock"), 10*time.Second)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return nil
	}
	if err != nil {
		return err
	}
	defer release()
	wanted := map[string]bool{}
	for _, name := range names {
		wanted[name] = true
	}
	for name, buckets := range corruptEntries(cache) {
		if wanted[name] {
			for _, bucket := range buckets {
				removeQuiet(filepath.Join(archive, bucket))
			}
		}
	}
	return nil
}
