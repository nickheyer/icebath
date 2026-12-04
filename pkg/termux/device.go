package termux

import (
	"bufio"
	"io"
	"slices"
	"strconv"
	"strings"
)

// What the Termux of a phone holds toward a program's closure, and what Android gives every app
type Device struct {
	// Packages installed in the prefix, by name, at their versions
	Installed map[string]string
	// Files of the prefix's lib folder by name, with the package owning each, empty for a file no package owns
	Libraries map[string]string
	// Libraries Android lets an app load, by file name
	System map[string]bool
}

// Status words of dpkg under which a package's files are on disk: unpacked or configured, triggers aside
var unpacked = []string{"unpacked", "half-configured", "triggers-awaiting", "triggers-pending", "installed"}

// Packages dpkg's status file records as on disk, by name, at their versions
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

// Files of a dpkg file list (info/<package>.list): one path a line, a trailing slash dropped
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

// Sections of a file of pacman's local database ("%NAME%", then its values a line each, then a blank line), by the name between the
// percent signs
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

// Name and version of a package as the desc file of pacman's local database records it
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

// Files of a package as the files file of pacman's local database lists them, each as an absolute path, directories left out
func ReadPacmanFiles(r io.Reader) []string {
	var out []string
	for _, path := range pacmanSections(r)["FILES"] {
		if !strings.HasSuffix(path, "/") {
			out = append(out, "/"+strings.TrimPrefix(path, "/"))
		}
	}
	return out
}

// Library files of a list of files, by name: those directly in the prefix's lib folder
func LibraryFiles(paths []string) []string {
	var out []string
	for _, path := range paths {
		if name, ok := strings.CutPrefix(path, Prefix+"/lib/"); ok && name != "" && !strings.Contains(name, "/") {
			out = append(out, name)
		}
	}
	return out
}

// Libraries of AOSP's list of public libraries (platform/system/core, rootdir/etc/public.libraries.android.txt), which Android installs
// as /system/etc/public.libraries.txt: what an app may load when the phone's own lists can't be read
var Public = []string{"libandroid.so", "libaaudio.so", "libamidi.so", "libbinder_ndk.so", "libc.so", "libcamera2ndk.so", "libdl.so", "libEGL.so",
	"libGLESv1_CM.so", "libGLESv2.so", "libGLESv3.so", "libicu.so", "libicui18n.so", "libicuuc.so", "libjnigraphics.so", "liblog.so",
	"libmediandk.so", "libm.so", "libnativehelper.so", "libnativewindow.so", "libneuralnetworks.so", "libOpenMAXAL.so", "libOpenSLES.so",
	"libRS.so", "libstdc++.so", "libsync.so", "libvulkan.so", "libwebviewchromium_plat_support.so", "libz.so"}

// Libraries a list of public libraries names for a process of the bitness given (32 or 64): a library a line, perhaps followed by 32 or
// 64 when it is there for one bitness alone and by nopreload. Comments after #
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

// The mirror of the main repository a mirror file of termux-tools names ("MAIN=" a quoted address, as pkg sources it), and its weight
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

// Addresses apt's sources name, in order: the address of each "deb" line of a sources.list, its options in brackets skipped, and of each
// "URIs:" field of a .sources file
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
