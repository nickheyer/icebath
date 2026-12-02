package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// Name of the distribution on PyPI, and the name its files carry
	distribution = "icebath-cli"
	fileName     = "icebath_cli"
	summary      = "A tiling agentic harness and netrunner toolkit"
)

// Description PyPI shows, Markdown
const description = "# icebath\n\n" +
	"A tiling agentic harness and netrunner toolkit for a deep dive beyond the blackwall.\n\n" +
	"icebath runs coding and research agents in a terminal app of tiled windows, serves them to chat apps and other programs, and keeps " +
	"their sessions, schedules and memory on this computer.\n\n" +
	"```sh\npipx install icebath-cli\nicebath\n```\n\n" +
	"`uv tool install icebath-cli` and `pip install icebath-cli` install it too. The package holds the program itself, built for this " +
	"computer: nothing of Python runs when icebath starts. Where no build fits, pip builds it from the source with Go.\n\n" +
	"Every other way to install icebath is at https://icebath.app.\n"

// Classifiers of the distribution, each one of PyPI's trove classifiers
var classifiers = []string{
	"Environment :: Console",
	"Intended Audience :: Developers",
	"Operating System :: Android",
	"Operating System :: MacOS",
	"Operating System :: Microsoft :: Windows",
	"Operating System :: POSIX :: Linux",
	"Programming Language :: Go",
	"Topic :: Scientific/Engineering :: Artificial Intelligence",
	"Topic :: Software Development",
	"Topic :: Terminals",
}

// Date of every member of a wheel, the oldest a zip names, so a wheel of the same program is the same file
var epoch = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

// METADATA of a wheel and PKG-INFO of the sdist, metadata 2.4
func metadata(version string) string {
	lines := []string{
		"Metadata-Version: 2.4",
		"Name: " + distribution,
		"Version: " + version,
		"Summary: " + summary,
		"Keywords: agent,ai,cli,llm,terminal,tui",
		"Author: Nicholas W. Heyer",
		"License-Expression: MIT",
		"License-File: LICENSE",
	}
	for _, classifier := range classifiers {
		lines = append(lines, "Classifier: "+classifier)
	}
	lines = append(lines,
		"Project-URL: Homepage, https://icebath.app",
		"Project-URL: Source, https://github.com/nickheyer/icebath",
		"Project-URL: Issues, https://github.com/nickheyer/icebath/issues",
		"Project-URL: Release notes, https://github.com/nickheyer/icebath/releases/tag/v"+version,
		"Description-Content-Type: text/markdown",
		"",
		description,
	)
	return strings.Join(lines, "\n")
}

// WHEEL of a wheel of the platform tags: not pure Python, one tag line for each
func wheelFile(tags []string) string {
	lines := []string{"Wheel-Version: 1.0", "Generator: icebath", "Root-Is-Purelib: false"}
	for _, tag := range tags {
		lines = append(lines, "Tag: py3-none-"+tag)
	}
	return strings.Join(lines, "\n") + "\n"
}

// One member of a wheel: its path in the archive, its bytes and its permission bits
type member struct {
	name string
	data []byte
	mode os.FileMode
}

// sha256 of the bytes as RECORD writes it, urlsafe base64 without padding
func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256=" + base64.RawURLEncoding.EncodeToString(sum[:])
}

// Writes the wheel of the program for the platform tags into the folder: the program as the script pip puts on PATH, run bits kept, the
// metadata, the license and RECORD last, listing every member and itself. Its path
func writeWheel(out, version, script string, program []byte, tags []string, license []byte) (string, error) {
	info := fileName + "-" + version + ".dist-info"
	members := []member{
		{fileName + "-" + version + ".data/scripts/" + script, program, 0o755},
		{info + "/METADATA", []byte(metadata(version)), 0o644},
		{info + "/WHEEL", []byte(wheelFile(tags)), 0o644},
		{info + "/licenses/LICENSE", license, 0o644},
	}
	var record strings.Builder
	for _, m := range members {
		fmt.Fprintf(&record, "%s,%s,%d\n", m.name, digest(m.data), len(m.data))
	}
	record.WriteString(info + "/RECORD,,\n")
	members = append(members, member{info + "/RECORD", []byte(record.String()), 0o644})
	path := filepath.Join(out, fmt.Sprintf("%s-%s-py3-none-%s.whl", fileName, version, strings.Join(tags, ".")))
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	zw := zip.NewWriter(f)
	for _, m := range members {
		header := &zip.FileHeader{Name: m.name, Method: zip.Deflate, Modified: epoch}
		header.SetMode(m.mode)
		w, err := zw.CreateHeader(header)
		if err == nil {
			_, err = w.Write(m.data)
		}
		if err != nil {
			f.Close()
			return "", fmt.Errorf("The wheel %s could not be written: %v.", path, err)
		}
	}
	if err := zw.Close(); err != nil {
		f.Close()
		return "", err
	}
	return path, f.Close()
}
