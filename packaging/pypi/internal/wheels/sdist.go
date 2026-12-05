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

// Build backend the sdist carries, which builds the program from the source with Go
//
//go:embed icebath_build.py
var backend []byte

// pyproject.toml of the sdist: the backend beside it, which needs nothing installed, and the project as its PKG-INFO names it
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
		`license-files = ["LICENSE"]`,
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

// Writes the sdist of the release into the folder: the release's source archive under the folder of the distribution, with its PKG-INFO,
// its pyproject.toml, the backend and what the backend stamps the program with, the version, the commit and its time the release's programs
// were built from. Its path
func writeSdist(out, version, source string, built install.Build) (string, error) {
	if built.Commit == "" || built.Time.IsZero() {
		return "", errors.New("The release's programs are missing a commit or commit time, and the sdist needs both to stamp its build.")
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
		return "", fmt.Errorf("The source archive %s is not a gzip file: %v.", filepath.Base(source), err)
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
		return "", fmt.Errorf("The sdist %s could not be written: %v.", filepath.Base(target), err)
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
			return fail(fmt.Errorf("the source archive is unreadable: %v", err))
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		// rest is the member path below the source archive's top folder, if the archive has a top folder. The sdist folder replaces that top
		// folder
		rest := strings.TrimPrefix(path.Clean(header.Name), "./")
		if top != "" {
			rest = strings.TrimPrefix(rest, top+"/")
		}
		if rest == "" || rest == "." || rest == top {
			continue
		}
		if strings.HasPrefix(rest, "../") || path.IsAbs(rest) {
			return fail(fmt.Errorf("the source archive contains %s, outside its folder", header.Name))
		}
		if seen[rest] {
			return fail(fmt.Errorf("the source archive contains %s, which the sdist writes itself", rest))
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

// topFolder returns the folder that contains every source archive member, which git archive writes with a prefix. It is empty for an
// archive with the tree's files at its root
func topFolder(source string) (string, error) {
	in, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return "", fmt.Errorf("The source archive %s is not a gzip file: %v.", filepath.Base(source), err)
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
			return "", fmt.Errorf("The source archive %s is unreadable: %v.", filepath.Base(source), err)
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := strings.TrimPrefix(path.Clean(header.Name), "./")
		first, rest, nested := strings.Cut(name, "/")
		switch {
		case !nested && header.Typeflag != tar.TypeDir:
			// A file at the root: the archive has no top folder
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
		return "", fmt.Errorf("The source archive %s has no files.", filepath.Base(source))
	}
	return top, nil
}
