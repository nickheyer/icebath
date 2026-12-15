package main

import (
	"archive/tar"
	"compress/gzip"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
)

// backend is the PEP 517 build backend embedded in the sdist.
//
//go:embed icebath_build.py
var backend []byte

// pyproject returns the pyproject.toml contents for the sdist.
func pyproject(version string) string {
	quoted := make([]string, len(classifiers))
	for i, classifier := range classifiers {
		quoted[i] = strconv.Quote(classifier)
	}
	return strings.Join([]string{
		"[build-system]",
		"requires = []",
		`build-backend = "icebath_build"`,
		`backend-path = ["."]`,
		"",
		"[project]",
		`name = "` + distribution + `"`,
		`version = "` + version + `"`,
		`description = "` + summary + `"`,
		`license = "MIT"`,
		`license-files = ["LICENSE", "THIRD_PARTY_NOTICES"]`,
		`authors = [{name = "Nicholas W. Heyer"}]`,
		`keywords = ["agent", "ai", "cli", "llm", "terminal", "tui"]`,
		"classifiers = [" + strings.Join(quoted, ", ") + "]",
		"",
		"[project.urls]",
		`Homepage = "https://icebath.app"`,
		`Source = "https://github.com/nickheyer/icebath"`,
		`Issues = "https://github.com/nickheyer/icebath/issues"`,
		`"Release notes" = "https://github.com/nickheyer/icebath/releases/tag/v` + version + `"`,
		"",
	}, "\n")
}

// writeSdist packages the source tarball with PEP 517 metadata and build facts into out, returning the archive path.
func writeSdist(out, version, source string, built install.Build) (string, error) {
	if built.Commit == "" || built.Time.IsZero() {
		return "", errors.New("release binaries are missing build commit or timestamp required for sdist metadata")
	}
	facts, err := json.MarshalIndent(map[string]string{"version": version, "commit": built.Commit,
		"committed": built.Time.UTC().Format(time.RFC3339)}, "", "  ")
	if err != nil {
		return "", err
	}
	root := fileName + "-" + version
	added := []struct {
		name string
		data []byte
	}{
		{"PKG-INFO", []byte(metadata(version))},
		{"pyproject.toml", []byte(pyproject(version))},
		{"icebath_build.py", backend},
		{"icebath_build.json", append(facts, '\n')},
	}
	top, err := topFolder(source)
	if err != nil {
		return "", err
	}
	in, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return "", fmt.Errorf("open gzip stream in %s: %v", filepath.Base(source), err)
	}
	defer gz.Close()
	target := filepath.Join(out, root+".tar.gz")
	f, err := os.Create(target)
	if err != nil {
		return "", err
	}
	zw := gzip.NewWriter(f)
	tw := tar.NewWriter(zw)
	fail := func(err error) (string, error) {
		tw.Close()
		zw.Close()
		f.Close()
		os.Remove(target)
		return "", fmt.Errorf("write sdist %s: %v", filepath.Base(target), err)
	}
	mtime := built.Time.UTC()
	seen := map[string]bool{}
	for _, file := range added {
		seen[file.name] = true
		header := &tar.Header{Typeflag: tar.TypeReg, Name: root + "/" + file.name, Mode: 0o644, Size: int64(len(file.data)), ModTime: mtime,
			Format: tar.FormatPAX}
		if err := tw.WriteHeader(header); err != nil {
			return fail(err)
		}
		if _, err := tw.Write(file.data); err != nil {
			return fail(err)
		}
	}
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fail(fmt.Errorf("read source archive: %v", err))
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		// Strip any existing top-level directory so members live under root.
		rest := strings.TrimPrefix(path.Clean(header.Name), "./")
		if top != "" {
			rest = strings.TrimPrefix(rest, top+"/")
		}
		if rest == "" || rest == "." || rest == top {
			continue
		}
		if strings.HasPrefix(rest, "../") || path.IsAbs(rest) {
			return fail(fmt.Errorf("source archive entry %s escapes archive root", header.Name))
		}
		if seen[rest] {
			return fail(fmt.Errorf("source archive contains generated file %s", rest))
		}
		switch header.Typeflag {
		case tar.TypeReg, tar.TypeDir, tar.TypeSymlink:
		default:
			continue
		}
		copied := &tar.Header{Typeflag: header.Typeflag, Name: root + "/" + rest, Linkname: header.Linkname, Mode: header.Mode & 0o777,
			Size: header.Size, ModTime: header.ModTime, Format: tar.FormatPAX}
		if header.Typeflag == tar.TypeDir {
			copied.Name += "/"
		}
		if err := tw.WriteHeader(copied); err != nil {
			return fail(err)
		}
		if header.Typeflag == tar.TypeReg {
			if _, err := io.Copy(tw, tr); err != nil {
				return fail(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		return fail(err)
	}
	if err := zw.Close(); err != nil {
		return fail(err)
	}
	return target, f.Close()
}

// topFolder returns the shared top-level directory in source, or "" if files sit at the archive root.
func topFolder(source string) (string, error) {
	in, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return "", fmt.Errorf("open gzip stream in %s: %v", filepath.Base(source), err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	top, files := "", 0
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("read source archive %s: %v", filepath.Base(source), err)
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := strings.TrimPrefix(path.Clean(header.Name), "./")
		first, rest, nested := strings.Cut(name, "/")
		switch {
		case !nested && header.Typeflag != tar.TypeDir:
			// File at root means no shared top-level directory exists.
			return "", nil
		case top == "":
			top = first
		case top != first:
			return "", nil
		}
		if rest != "" {
			files++
		}
	}
	if files == 0 {
		return "", fmt.Errorf("source archive %s is empty", filepath.Base(source))
	}
	return top, nil
}
