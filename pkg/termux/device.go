package termux

import (
	"bufio"
	"io"
	"slices"
	"strconv"
	"strings"
)

// Device describes the Termux packages and libraries installed on a device alongside Android system libraries.
type Device struct {
	// Installed maps installed package names to their versions.
	Installed map[string]string
	// Libraries maps filenames in the prefix's lib directory to their owning package (or "" if unowned).
	Libraries map[string]string
	// System contains Android public library filenames available to apps.
	System map[string]bool
}

// unpacked lists dpkg status states where package files exist on disk.
var unpacked = []string{"unpacked", "half-configured", "triggers-awaiting", "triggers-pending", "installed"}

// ReadStatus parses a dpkg status file into a map of installed package names to versions.
func ReadStatus(r io.Reader) (map[string]string, error) {
	stanzas, err := Stanzas(r)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, s := range stanzas {
		words := strings.Fields(s.Field("Status"))
		if len(words) == 3 && slices.Contains(unpacked, words[2]) && s.Field("Package") != "" {
			out[s.Field("Package")] = s.Field("Version")
		}
	}
	return out, nil
}

// ReadList parses a dpkg info/<package>.list file into paths with trailing slashes removed.
func ReadList(r io.Reader) []string {
	var out []string
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), longestLine)
	for scanner.Scan() {
		if line := strings.TrimRight(strings.TrimRight(scanner.Text(), "\r"), "/"); line != "" && line != "/." {
			out = append(out, line)
		}
	}
	return out
}

// pacmanSections parses a pacman local database file into sections keyed by "%NAME%" headers.
func pacmanSections(r io.Reader) map[string][]string {
	out := map[string][]string{}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), longestLine)
	section := ""
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		switch {
		case line == "":
			section = ""
		case len(line) > 2 && line[0] == '%' && line[len(line)-1] == '%':
			section = line[1 : len(line)-1]
			out[section] = []string{}
		case section != "":
			out[section] = append(out[section], line)
		}
	}
	return out
}

// ReadPacmanDesc returns the package name and version from a pacman local database desc file.
func ReadPacmanDesc(r io.Reader) (string, string) {
	sections := pacmanSections(r)
	first := func(name string) string {
		if values := sections[name]; len(values) > 0 {
			return values[0]
		}
		return ""
	}
	return first("NAME"), first("VERSION")
}

// ReadPacmanFiles returns absolute non-directory file paths from a pacman local database files entry.
func ReadPacmanFiles(r io.Reader) []string {
	var out []string
	for _, path := range pacmanSections(r)["FILES"] {
		if !strings.HasSuffix(path, "/") {
			out = append(out, "/"+strings.TrimPrefix(path, "/"))
		}
	}
	return out
}

// LibraryFiles returns filenames located directly under Prefix/lib.
func LibraryFiles(paths []string) []string {
	var out []string
	for _, path := range paths {
		if name, ok := strings.CutPrefix(path, Prefix+"/lib/"); ok && name != "" && !strings.Contains(name, "/") {
			out = append(out, name)
		}
	}
	return out
}

// Public is AOSP's fallback list of public Android native libraries when device lists cannot be read.
var Public = []string{"libandroid.so", "libaaudio.so", "libamidi.so", "libbinder_ndk.so", "libc.so", "libcamera2ndk.so", "libdl.so", "libEGL.so",
	"libGLESv1_CM.so", "libGLESv2.so", "libGLESv3.so", "libicu.so", "libicui18n.so", "libicuuc.so", "libjnigraphics.so", "liblog.so",
	"libmediandk.so", "libm.so", "libnativehelper.so", "libnativewindow.so", "libneuralnetworks.so", "libOpenMAXAL.so", "libOpenSLES.so",
	"libRS.so", "libstdc++.so", "libsync.so", "libvulkan.so", "libwebviewchromium_plat_support.so", "libz.so"}

// ReadPublic parses an Android public.libraries.txt file for the given bitness (32 or 64).
func ReadPublic(r io.Reader, bits int) []string {
	var out []string
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line, _, _ := strings.Cut(scanner.Text(), "#")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		only := 0
		for _, word := range fields[1:] {
			if word == "32" || word == "64" {
				only, _ = strconv.Atoi(word)
			}
		}
		if only == 0 || only == bits {
			out = append(out, fields[0])
		}
	}
	return out
}

// ReadMirror extracts the MAIN mirror URL and WEIGHT from a termux-tools mirror file.
func ReadMirror(r io.Reader) (string, int) {
	main, weight := "", 0
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		key, value, ok := strings.Cut(strings.TrimSpace(scanner.Text()), "=")
		if !ok {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		switch strings.TrimSpace(key) {
		case "MAIN":
			main = value
		case "WEIGHT":
			weight, _ = strconv.Atoi(value)
		}
	}
	return main, weight
}

// ReadSources returns repository base URLs from apt sources.list or deb822 .sources files.
func ReadSources(r io.Reader) []string {
	var out []string
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line, _, _ := strings.Cut(scanner.Text(), "#")
		fields := strings.Fields(line)
		switch {
		case len(fields) == 0:
		case fields[0] == "deb":
			rest := fields[1:]
			if len(rest) > 0 && strings.HasPrefix(rest[0], "[") {
				for len(rest) > 0 && !strings.HasSuffix(rest[0], "]") {
					rest = rest[1:]
				}
				if len(rest) > 0 {
					rest = rest[1:]
				}
			}
			if len(rest) > 0 {
				out = append(out, rest[0])
			}
		case strings.EqualFold(fields[0], "URIs:"):
			out = append(out, fields[1:]...)
		}
	}
	return out
}
