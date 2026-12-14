package packages

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
	"golang.org/x/text/encoding/charmap"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Desktop metadata files ignored when flattening or hashing package directories.
var junk = map[string]bool{".DS_Store": true, "Thumbs.db": true, "desktop.ini": true, ".localized": true}

// Top-level directory names preserved during flattening because they represent the package layout.
var layoutDirs = map[string]bool{"bin": true, "cmd": true, "lib": true, "libexec": true, "share": true, "etc": true, "usr": true}

// Extract replaces dest and unpacks a tar, zip, wheel, or Debian archive into it, confining all extracted paths to dest.
func Extract(archive, dest string) error {
	removeQuiet(dest)
	if err := os.MkdirAll(dest, 0o777); err != nil {
		return err
	}
	name := strings.ToLower(filepath.Base(archive))
	switch {
	case strings.HasSuffix(name, ".zip"), strings.HasSuffix(name, ".whl"):
		return extractZip(archive, dest)
	case strings.HasSuffix(name, ".deb"):
		return extractDeb(archive, dest)
	}
	for _, suffix := range []string{".tar.gz", ".tgz", ".tar.xz", ".txz", ".tar.bz2", ".tbz2", ".tar.zst", ".tzst", ".tar"} {
		if strings.HasSuffix(name, suffix) {
			f, err := os.Open(archive)
			if err != nil {
				return err
			}
			defer f.Close()
			r, closeDecomp, err := decompressed(f, suffix)
			if err != nil {
				return fmt.Errorf("could not unpack archive %s: %w", filepath.Base(archive), err)
			}
			defer closeDecomp()
			return extractTar(r, dest)
		}
	}
	return fmt.Errorf("unsupported archive format for %s", filepath.Base(archive))
}

// decompressed wraps r in the decompressor matching suffix and returns a cleanup callback.
func decompressed(r io.Reader, suffix string) (io.Reader, func(), error) {
	noop := func() {}
	switch {
	case strings.HasSuffix(suffix, "gz"):
		gr, err := gzip.NewReader(r)
		if err != nil {
			return nil, nil, err
		}
		return gr, func() { _ = gr.Close() }, nil
	case strings.HasSuffix(suffix, "xz"):
		xr, err := xz.NewReader(r)
		return xr, noop, err
	case strings.HasSuffix(suffix, "bz2"):
		return bzip2.NewReader(r), noop, nil
	case strings.HasSuffix(suffix, "zst"):
		dec, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, nil, err
		}
		return dec, dec.Close, nil
	case strings.HasSuffix(suffix, ".lzma"):
		return nil, nil, errors.New("lzma compression is not supported")
	}
	return r, noop, nil
}

// UnsafeMember reports an archive entry rejected because it escapes dest or has an unsupported file type.
type UnsafeMember struct {
	Member string
	Reason string
}

func (e *UnsafeMember) Error() string {
	return fmt.Sprintf("unsafe archive member %s: %s", strconv.Quote(e.Member), e.Reason)
}

// extractTar unpacks a tar stream into dest while confining all paths and link targets to dest.
func extractTar(r io.Reader, dest string) error {
	root := fsx.Resolved(dest)
	tr := tar.NewReader(r)
	type dirTime struct {
		path string
		time time.Time
	}
	var dirs []dirTime
	var links []*tar.Header
	budget := newBudget(root)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeRegA || h.Typeflag == tar.TypeGNUSparse {
			if err := budget.take(h.Name, h.Size); err != nil {
				return err
			}
		}
		target, err := place(root, h.Name)
		if err != nil {
			return err
		}
		if target == "" {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o777); err != nil {
				return err
			}
			dirs = append(dirs, dirTime{target, h.ModTime})
		case tar.TypeReg, tar.TypeRegA, tar.TypeGNUSparse:
			if err := writeMember(target, tr, fileMode(fs.FileMode(h.Mode)), h.ModTime); err != nil {
				return err
			}
		case tar.TypeSymlink, tar.TypeLink:
			links = append(links, h)
		case tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
		default:
			return &UnsafeMember{Member: h.Name, Reason: "is a special file"}
		}
	}
	for _, h := range links {
		if err := placeLink(root, h); err != nil {
			return err
		}
	}
	slices.SortFunc(dirs, func(a, b dirTime) int { return strings.Compare(b.path, a.path) })
	for _, d := range dirs {
		_ = os.Chtimes(d.path, d.time, d.time)
	}
	return nil
}

// place resolves the destination path for a member under root, creating parent directories and rejecting paths that escape root.
func place(root, name string) (string, error) {
	clean, err := relative(name)
	if err != nil || clean == "." {
		return "", err
	}
	target := filepath.Join(root, filepath.FromSlash(clean))
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return "", err
	}
	if !fsx.Within(fsx.Resolved(parent), root) {
		return "", &UnsafeMember{Member: name, Reason: "would be extracted outside the destination through a link"}
	}
	if st, err := os.Lstat(target); err == nil && st.Mode()&fs.ModeSymlink != 0 {
		if err := os.Remove(target); err != nil {
			return "", err
		}
	}
	return target, nil
}

// relative normalizes a member path relative to the destination root, rejecting absolute or escaping paths.
func relative(name string) (string, error) {
	slashed := name
	if runtime.GOOS == "windows" {
		slashed = strings.ReplaceAll(name, `\`, "/")
	}
	slashed = strings.TrimLeft(slashed, "/")
	if filepath.VolumeName(slashed) != "" || filepath.IsAbs(slashed) {
		return "", &UnsafeMember{Member: name, Reason: "has an absolute path"}
	}
	clean := path.Clean(slashed)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", &UnsafeMember{Member: name, Reason: "would be extracted outside the destination"}
	}
	// A colon in a Windows file name addresses an alternate data stream of another file rather than a file of its own.
	if runtime.GOOS == "windows" && strings.Contains(clean, ":") {
		return "", &UnsafeMember{Member: name, Reason: "has a name Windows cannot store as a file"}
	}
	return clean, nil
}

// fileMode sanitizes archive file permissions to owner read/write and preserves executable bits only if owner-executable.
func fileMode(mode fs.FileMode) fs.FileMode {
	mode &= 0o755
	if mode&0o100 == 0 {
		mode &^= 0o111
	}
	return mode | 0o600
}

func writeMember(target string, r io.Reader, mode fs.FileMode, modified time.Time) error {
	out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Chmod(target, mode); err != nil {
		return err
	}
	if !modified.IsZero() {
		_ = os.Chtimes(target, modified, modified)
	}
	return nil
}

// placeLink creates a symlink or hard link confined to root, falling back to copying regular files when linking fails.
func placeLink(root string, h *tar.Header) error {
	target, err := place(root, h.Name)
	if err != nil || target == "" {
		return err
	}
	if filepath.IsAbs(h.Linkname) || strings.HasPrefix(h.Linkname, "/") || filepath.VolumeName(h.Linkname) != "" {
		return &UnsafeMember{Member: h.Name, Reason: "is a link to an absolute path"}
	}
	var source string
	if h.Typeflag == tar.TypeLink {
		clean, err := relative(h.Linkname)
		if err != nil {
			return &UnsafeMember{Member: h.Name, Reason: "would link outside the destination"}
		}
		source = filepath.Join(root, filepath.FromSlash(clean))
	} else {
		source = linkSource(target, h.Linkname)
	}
	if !fsx.Within(fsx.Resolved(source), root) {
		return &UnsafeMember{Member: h.Name, Reason: "would link outside the destination"}
	}
	os.Remove(target)
	if h.Typeflag == tar.TypeLink {
		if err := os.Link(source, target); err == nil {
			return nil
		}
		return fsx.Copy(source, target)
	}
	if err := os.Symlink(filepath.FromSlash(h.Linkname), target); err == nil {
		return nil
	}
	if fsx.IsFile(source) {
		return fsx.Copy(source, target)
	}
	return &UnsafeMember{Member: h.Name, Reason: "cannot create link and target is not a copyable file"}
}

// linkSource returns what a symlink at target naming linkname points to. The link's own folder is resolved first, because the link
// is followed from where its folder really is: joining lexically would collapse a .. that climbs out of a folder reached through an
// earlier link (s -> . then s/t -> ../x names a file beside the destination, not inside it).
func linkSource(target, linkname string) string {
	return filepath.Join(fsx.Resolved(filepath.Dir(target)), filepath.FromSlash(linkname))
}

// extractBudget tracks the bytes an archive writes against the free space of the disk it is extracted to, so an archive that would
// fill the disk stops before it does.
type extractBudget struct {
	dest string
	// Bytes the disk had free when extraction began, or -1 when the disk could not be read.
	free    int64
	written int64
}

// newBudget reads the free space of the disk holding dest.
func newBudget(dest string) *extractBudget {
	free, _, ok := fsx.Disk(dest)
	if !ok {
		free = -1
	}
	return &extractBudget{dest: dest, free: free}
}

// take accounts for a member of size bytes, refusing it when the archive would need more space than the disk had free.
func (b *extractBudget) take(member string, size int64) error {
	if size < 0 {
		return &UnsafeMember{Member: member, Reason: "declares a negative size"}
	}
	b.written += size
	if b.free >= 0 && b.written > b.free {
		return fmt.Errorf("unpacking needs more than the %s free on the disk holding %s; free disk space, then try again", strs.Size(float64(b.free)),
			b.dest)
	}
	return nil
}

// extractZip unpacks a zip archive into dest, preserving executable permissions and applying confined symlinks last.
func extractZip(archive, dest string) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer zr.Close()
	root := fsx.Resolved(dest)
	type link struct{ member, target string }
	var links []link
	budget := newBudget(root)
	for _, f := range zr.File {
		// The zip reader refuses a member whose data runs past its declared size, so the declared sizes bound what is written.
		if f.UncompressedSize64 > math.MaxInt64 {
			return &UnsafeMember{Member: f.Name, Reason: "declares an impossible size"}
		}
		if err := budget.take(f.Name, int64(f.UncompressedSize64)); err != nil {
			return err
		}
		name := f.Name
		if f.NonUTF8 {
			if decoded, err := charmap.CodePage437.NewDecoder().String(name); err == nil {
				name = decoded
			}
		}
		if i := strings.IndexByte(name, 0); i >= 0 {
			name = name[:i]
		}
		mode := fs.FileMode(f.ExternalAttrs >> 16)
		if mode&0o170000 == 0o120000 {
			if f.UncompressedSize64 > 4096 {
				return &UnsafeMember{Member: f.Name, Reason: "has an oversized symbolic link target"}
			}
			rc, err := f.Open()
			if err != nil {
				return err
			}
			data, err := io.ReadAll(io.LimitReader(rc, 4097))
			rc.Close()
			if err != nil {
				return err
			}
			if len(data) > 4096 {
				return &UnsafeMember{Member: f.Name, Reason: "has an oversized symbolic link target"}
			}
			links = append(links, link{name, string(data)})
			continue
		}
		name = zipName(name)
		if name == "" {
			continue
		}
		target, err := place(root, name)
		if err != nil {
			return err
		}
		if target == "" {
			continue
		}
		if strings.HasSuffix(f.Name, "/") {
			if err := os.MkdirAll(target, 0o777); err != nil {
				return err
			}
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		perm := fs.FileMode(0o644)
		if mode&0o111 != 0 {
			perm = fileMode(mode)
		}
		err = writeMember(target, rc, perm, f.Modified)
		rc.Close()
		if err != nil {
			return err
		}
	}
	for _, l := range links {
		name := zipName(l.member)
		if name == "" {
			continue
		}
		if filepath.IsAbs(l.target) || strings.HasPrefix(l.target, "/") || filepath.VolumeName(l.target) != "" {
			return &UnsafeMember{Member: l.member, Reason: "is a link to an absolute path"}
		}
		target, err := place(root, name)
		if err != nil {
			return err
		}
		if target == "" {
			continue
		}
		if !fsx.Within(fsx.Resolved(linkSource(target, l.target)), root) {
			return &UnsafeMember{Member: l.member, Reason: "would link outside the destination"}
		}
		os.Remove(target)
		if err := os.Symlink(filepath.FromSlash(l.target), target); err != nil {
			if err := os.WriteFile(target, []byte(l.target), 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

// zipName sanitizes a zip member path, stripping empty or dot segments and invalid Windows filename characters.
func zipName(name string) string {
	var parts []string
	for _, part := range strings.Split(strings.ReplaceAll(name, `\`, "/"), "/") {
		if part == "" || part == "." {
			continue
		}
		if runtime.GOOS == "windows" {
			part = strings.TrimRight(strings.Map(func(r rune) rune {
				if strings.ContainsRune(`:<>|"?*`, r) {
					return '_'
				}
				return r
			}, part), ". ")
			if part == "" {
				continue
			}
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "/")
}

// extractDeb unpacks the data.tar member from a .deb ar archive without invoking dpkg or package scripts.
func extractDeb(archive, dest string) error {
	data, member, err := debData(archive)
	if err != nil {
		return err
	}
	suffix := strings.TrimPrefix(member, "data")
	r, closeDecomp, err := decompressed(bytes.NewReader(data), suffix)
	if err != nil {
		return fmt.Errorf("cannot unpack %s in %s: unsupported compression", member, filepath.Base(archive))
	}
	err = extractTar(r, dest)
	closeDecomp()
	if err != nil {
		return err
	}
	root := fsx.Resolved(dest)
	return filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		st, err := d.Info()
		if err != nil || !fsx.Within(fsx.Resolved(path), root) {
			return nil
		}
		mode := fs.FileMode(0o644)
		if st.Mode().Perm()&0o111 != 0 {
			mode |= 0o111
		}
		return os.Chmod(path, mode)
	})
}

// debData locates and returns the data.tar payload and member name from a .deb ar archive.
func debData(archive string) ([]byte, string, error) {
	raw, err := os.ReadFile(archive)
	if err != nil {
		return nil, "", err
	}
	base := filepath.Base(archive)
	if len(raw) < 8 || string(raw[:8]) != "!<arch>\n" {
		return nil, "", fmt.Errorf("%s is not a valid ar archive", base)
	}
	for offset := int64(8); offset+60 <= int64(len(raw)); {
		header := raw[offset : offset+60]
		member := strings.TrimRight(string(header[0:16]), " /")
		size, err := strconv.ParseInt(strings.TrimSpace(string(header[48:58])), 10, 64)
		start := offset + 60
		if err != nil || size < 0 || size > int64(len(raw))-start {
			return nil, "", fmt.Errorf("%s contains an archive member with an invalid or truncated size", base)
		}
		end := start + size
		if strings.HasPrefix(member, "data.tar") {
			if strings.HasSuffix(member, ".lzma") {
				return nil, "", fmt.Errorf("cannot unpack %s in %s: unsupported compression", member, base)
			}
			return raw[start:end], member, nil
		}
		offset = end + size%2
	}
	return nil, "", fmt.Errorf("%s is missing a data.tar member", base)
}

// metadata reports whether path is a non-executable desktop metadata or AppleDouble file.
func metadata(path string) bool {
	name := filepath.Base(path)
	if !junk[name] && !strings.HasPrefix(name, "._") {
		return false
	}
	st, err := os.Lstat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 == 0
}

// Flatten hoists the contents of a single top-level directory unless it is a standard layout directory or would cause a name collision.
func Flatten(dest string) error {
	all, err := os.ReadDir(dest)
	if err != nil {
		return err
	}
	var entries []string
	for _, e := range all {
		if path := filepath.Join(dest, e.Name()); !metadata(path) {
			entries = append(entries, path)
		}
	}
	if len(entries) != 1 || layoutDirs[filepath.Base(entries[0])] || !fsx.IsDir(entries[0]) {
		return nil
	}
	inner := entries[0]
	items, err := os.ReadDir(inner)
	if err != nil {
		return err
	}
	for _, item := range items {
		target := filepath.Join(dest, item.Name())
		if fsx.Lexists(target) && !(metadata(filepath.Join(inner, item.Name())) && metadata(target)) {
			return nil
		}
	}
	for _, item := range items {
		target := filepath.Join(dest, item.Name())
		if fsx.Lexists(target) {
			if err := fsx.Retry(func() error { return os.Remove(target) }); err != nil {
				return err
			}
		}
		if err := fsx.Retry(func() error { return os.Rename(filepath.Join(inner, item.Name()), target) }); err != nil {
			return err
		}
	}
	return fsx.Retry(func() error { return os.Remove(inner) })
}

// Merge moves files from src into dst, preserving relative paths and failing on file conflicts.
func Merge(src, dst string) error {
	var files []string
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, file := range files {
		rel, err := filepath.Rel(src, file)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if fsx.Lexists(target) {
			return fmt.Errorf("conflicting archive file %s", rel)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o777); err != nil {
			return err
		}
		if err := fsx.Retry(func() error { return os.Rename(file, target) }); err != nil {
			return err
		}
	}
	return nil
}
