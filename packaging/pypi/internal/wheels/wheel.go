package main

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	distribution = "icebath-cli"
	fileName     = "icebath_cli"
	summary      = "A tiling agentic harness and netrunner toolkit"
)

const description = "# icebath\n\n" +
	"A tiling agentic harness and netrunner toolkit for a deep dive beyond the blackwall.\n\n" +
	"icebath runs coding and research agents in tiled terminal windows, exposes them to chat apps and external clients, and stores " +
	"their sessions, schedules, and memory locally.\n\n" +
	"```sh\npipx install icebath-cli\nicebath\n```\n\n" +
	"`uv tool install icebath-cli` and `pip install icebath-cli` also install it. Each wheel bundles the native binary directly, with no " +
	"Python wrapper at runtime. When no prebuilt wheel matches your platform, pip compiles from source using Go.\n\n" +
	"See https://icebath.app for other installation methods.\n"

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

// Fixed ZIP timestamp (1980-01-01) for reproducible wheel archives.
var epoch = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

// metadata returns Core Metadata 2.4 text for METADATA and PKG-INFO.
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
		"License-File: THIRD_PARTY_NOTICES",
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

// wheelFile returns the WHEEL metadata contents for the given platform tags.
func wheelFile(tags []string) string {
	lines := []string{"Wheel-Version: 1.0", "Generator: icebath", "Root-Is-Purelib: false"}
	for _, tag := range tags {
		lines = append(lines, "Tag: py3-none-"+tag)
	}
	return strings.Join(lines, "\n") + "\n"
}

type member struct {
	name string
	data []byte
	mode os.FileMode
}

// digest formats the SHA-256 hash of data for a wheel RECORD entry.
func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256=" + base64.RawURLEncoding.EncodeToString(sum[:])
}

// writeWheel writes a binary wheel for tags to out and returns the output path. license is icebath's own LICENSE and notices the
// THIRD_PARTY_NOTICES of the code the program contains, which both ship in the wheel's licenses folder.
func writeWheel(out, version, script string, program []byte, tags []string, license, notices []byte) (string, error) {
	info := fileName + "-" + version + ".dist-info"
	members := []member{
		{fileName + "-" + version + ".data/scripts/" + script, program, 0o755},
		{info + "/METADATA", []byte(metadata(version)), 0o644},
		{info + "/WHEEL", []byte(wheelFile(tags)), 0o644},
		{info + "/licenses/LICENSE", license, 0o644},
		{info + "/licenses/THIRD_PARTY_NOTICES", notices, 0o644},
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
		if err := writeMember(zw, m); err != nil {
			f.Close()
			return "", fmt.Errorf("write wheel %s: %v", path, err)
		}
	}
	if err := zw.Close(); err != nil {
		f.Close()
		return "", err
	}
	return path, f.Close()
}

// ZIP format 2.0 (minimum required for deflate compression).
const zipVersion = 20

// writeMember pre-compresses data so CRC32 and sizes go into the local file header; PyPI rejects ZIP data descriptors (https://docs.pypi.org/archives).
func writeMember(zw *zip.Writer, m member) error {
	var packed bytes.Buffer
	deflater, err := flate.NewWriter(&packed, flate.DefaultCompression)
	if err != nil {
		return err
	}
	if _, err := deflater.Write(m.data); err != nil {
		return err
	}
	if err := deflater.Close(); err != nil {
		return err
	}
	header := &zip.FileHeader{Name: m.name, Method: zip.Deflate, ReaderVersion: zipVersion, CRC32: crc32.ChecksumIEEE(m.data),
		CompressedSize64: uint64(packed.Len()), UncompressedSize64: uint64(len(m.data))}
	header.SetModTime(epoch)
	header.SetMode(m.mode)
	header.CreatorVersion = header.CreatorVersion&0xff00 | zipVersion
	w, err := zw.CreateRaw(header)
	if err != nil {
		return err
	}
	_, err = w.Write(packed.Bytes())
	return err
}
