package install

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Repository is the upstream GitHub URL for icebath releases.
const Repository = "https://github.com/lotekrelay/icebath"

// Checksums is the release asset filename containing SHA-256 digests.
const Checksums = "checksums.txt"

// Maximum extracted binary size (1 GiB) to guard against corrupt archives.
const programLimit = 1 << 30

// Pattern matching a SHA-256 checksum line.
var checksumLine = lazyRegexp(`^([0-9a-fA-F]{64})\s+\*?(\S.*)$`)

// Archive returns the release archive filename for version, goos, and goarch.
func Archive(version, goos, goarch string) string {
	name := "icebath_" + strings.TrimPrefix(version, "v") + "_" + goos + "_" + goarch
	if goos == "windows" {
		return name + ".zip"
	}
	return name + ".tar.gz"
}

// ProgramName returns the executable filename for goos.
func ProgramName(goos string) string {
	if goos == "windows" {
		return "icebath.exe"
	}
	return "icebath"
}

// Pattern extracting the version from a release archive filename.
var archiveName = lazyRegexp(`^icebath_([0-9][^_]*)_[a-z0-9]+_[a-z0-9]+\.(?:tar\.gz|zip)$`)

// Versions extracts unique release versions listed in checksums file body in order of appearance.
func Versions(body []byte) []string {
	var out []string
	sums, named := checksumLine(), archiveName()
	scanner := bufio.NewScanner(strings.NewReader(string(body)))
	for scanner.Scan() {
		m := sums.FindStringSubmatch(strings.TrimSpace(scanner.Text()))
		if m == nil {
			continue
		}
		if v := named.FindStringSubmatch(strings.TrimSpace(m[2])); v != nil && !slices.Contains(out, v[1]) {
			out = append(out, v[1])
		}
	}
	return out
}

// ChecksumOf returns the lowercase SHA-256 digest for name from checksums file body, or empty if absent.
func ChecksumOf(body []byte, name string) string {
	sums := checksumLine()
	scanner := bufio.NewScanner(strings.NewReader(string(body)))
	for scanner.Scan() {
		if m := sums.FindStringSubmatch(strings.TrimSpace(scanner.Text())); m != nil && strings.TrimSpace(m[2]) == name {
			return strings.ToLower(m[1])
		}
	}
	return ""
}

// Unpack extracts the icebath binary from archive into dir for goos and returns the extracted path.
func Unpack(archive, dir, goos string) (string, error) {
	name := ProgramName(goos)
	dest := filepath.Join(dir, name)
	// Match the target binary at archive root or one directory deep.
	wanted := func(member string) bool {
		member = strings.TrimPrefix(path.Clean(strings.ReplaceAll(member, `\`, "/")), "./")
		parts := strings.Split(member, "/")
		return parts[len(parts)-1] == name && len(parts) <= 2 && !strings.HasPrefix(member, "../")
	}
	var found bool
	var err error
	if strings.HasSuffix(archive, ".zip") {
		found, err = unpackZip(archive, dest, wanted)
	} else {
		found, err = unpackTar(archive, dest, wanted)
	}
	if err != nil {
		os.Remove(dest)
		return "", fmt.Errorf("Failed to unpack release archive %s: %w", filepath.Base(archive), err)
	}
	if !found {
		return "", fmt.Errorf("Release archive %s does not contain %s.", filepath.Base(archive), name)
	}
	if err := os.Chmod(dest, 0o755); err != nil {
		return "", err
	}
	return dest, nil
}

// unpackTar extracts the first matching regular file from a .tar.gz archive to dest.
func unpackTar(archive, dest string, wanted func(string) bool) (bool, error) {
	in, err := os.Open(archive)
	if err != nil {
		return false, err
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return false, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !wanted(header.Name) {
			continue
		}
		if header.Typeflag != tar.TypeReg {
			return false, fmt.Errorf("%s is not a regular file", header.Name)
		}
		return true, writeLimited(dest, tr)
	}
}

// unpackZip extracts the first matching regular file from a .zip archive to dest.
func unpackZip(archive, dest string, wanted func(string) bool) (bool, error) {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return false, err
	}
	defer zr.Close()
	for _, member := range zr.File {
		if !wanted(member.Name) {
			continue
		}
		if !member.Mode().IsRegular() {
			return false, fmt.Errorf("%s is not a regular file", member.Name)
		}
		r, err := member.Open()
		if err != nil {
			return false, err
		}
		err = writeLimited(dest, r)
		r.Close()
		return true, err
	}
	return false, nil
}

// writeLimited copies up to programLimit bytes from r to dest and syncs to disk.
func writeLimited(dest string, r io.Reader) error {
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(r, programLimit+1))
	if err == nil && n > programLimit {
		err = errors.New("binary exceeds maximum allowed size")
	}
	if err == nil {
		err = out.Sync()
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return err
}
