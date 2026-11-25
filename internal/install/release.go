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
	"regexp"
	"slices"
	"strings"
)

// Where the releases of icebath are published
const Repository = "https://github.com/nickheyer/icebath"

// Asset of every release listing the sha256 and the name of each other asset, two spaces between
const Checksums = "checksums.txt"

// Most bytes a program in a release archive may have, so a broken archive can't fill the disk
const programLimit = 1 << 30

// Line of a checksums file: the digest, then the name, a star before it for a file read as bytes
var checksumLine = regexp.MustCompile(`^([0-9a-fA-F]{64})\s+\*?(\S.*)$`)

// Name of the release archive of a version for a tier, OS and architecture: icebath_1.4.2_linux_amd64.tar.gz for the full tier,
// icebath-core_1.4.2_linux_amd64.tar.gz for the core one, a zip on Windows
func Archive(version string, tier Tier, goos, goarch string) string {
	name := "icebath"
	if tier != Full && tier != "" {
		name += "-" + string(tier)
	}
	name += "_" + strings.TrimPrefix(version, "v") + "_" + goos + "_" + goarch
	if goos == "windows" {
		return name + ".zip"
	}
	return name + ".tar.gz"
}

// File name of the program on the OS
func ProgramName(goos string) string {
	if goos == "windows" {
		return "icebath.exe"
	}
	return "icebath"
}

// Name of a release archive of any tier, OS and architecture, and the version it holds
var archiveName = regexp.MustCompile(`^icebath(?:-[a-z]+)?_([0-9][^_]*)_[a-z0-9]+_[a-z0-9]+\.(?:tar\.gz|zip)$`)

// Versions the release archives a checksums file lists hold, each once in the order first listed: one for the checksums of one release
func Versions(body []byte) []string {
	var out []string
	scanner := bufio.NewScanner(strings.NewReader(string(body)))
	for scanner.Scan() {
		m := checksumLine.FindStringSubmatch(strings.TrimSpace(scanner.Text()))
		if m == nil {
			continue
		}
		if v := archiveName.FindStringSubmatch(strings.TrimSpace(m[2])); v != nil && !slices.Contains(out, v[1]) {
			out = append(out, v[1])
		}
	}
	return out
}

// sha256 a checksums file gives the name, in lower case; empty when it lists no such name
func ChecksumOf(body []byte, name string) string {
	scanner := bufio.NewScanner(strings.NewReader(string(body)))
	for scanner.Scan() {
		if m := checksumLine.FindStringSubmatch(strings.TrimSpace(scanner.Text())); m != nil && strings.TrimSpace(m[2]) == name {
			return strings.ToLower(m[1])
		}
	}
	return ""
}

// Unpacks the program of a release archive for the OS into the folder, the archive's other files left in it: the program at the archive's
// root or inside its one top folder, a regular file and nothing else. The path of the program unpacked
func Unpack(archive, dir, goos string) (string, error) {
	name := ProgramName(goos)
	dest := filepath.Join(dir, name)
	// Whether a member of the archive is the program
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
		return "", fmt.Errorf("The release archive %s could not be unpacked: %w", filepath.Base(archive), err)
	}
	if !found {
		return "", fmt.Errorf("The release archive %s holds no %s.", filepath.Base(archive), name)
	}
	if err := os.Chmod(dest, 0o755); err != nil {
		return "", err
	}
	return dest, nil
}

// Writes the first member of a gzipped tarball the test wants to dest; whether one was found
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
			return false, fmt.Errorf("its %s is no regular file", header.Name)
		}
		return true, writeLimited(dest, tr)
	}
}

// Writes the first member of a zip the test wants to dest; whether one was found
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
			return false, fmt.Errorf("its %s is no regular file", member.Name)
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

// Writes what the reader gives to a new file at dest, flushed, refusing more than a program may have
func writeLimited(dest string, r io.Reader) error {
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(r, programLimit+1))
	if err == nil && n > programLimit {
		err = errors.New("its program is larger than any program of icebath")
	}
	if err == nil {
		err = out.Sync()
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return err
}
