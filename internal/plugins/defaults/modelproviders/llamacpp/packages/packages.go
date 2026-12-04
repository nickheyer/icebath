// The builds of llama.cpp's server the local models run on, one package for each backend: CPU, CUDA, Vulkan, Metal, ROCm, SYCL, OpenVINO,
// Adreno and Snapdragon, each with the runtime libraries it loads beside it, from the releases of ggml-org/llama.cpp
package packages

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/termux"
)

//go:embed lock.json
var lock []byte

// Repository llama.cpp publishes its builds in, every build a release tagged b and its number
const repository = "ggml-org/llama.cpp"

// Pointer of llama.app's installer to the build it installs, which an update takes before newer builds that may still lack files, and
// the number of the build it names
const installerLatest = "https://huggingface.co/buckets/ggml-org/install.sh/resolve/latest"

var buildNumber = regexp.MustCompile(`[0-9]+`)

// The OpenMP library of Ubuntu 22.04 the Ubuntu builds load, by target: a release whose C library every build runs on
var openMP = map[string]string{
	"linux-x64":   "https://archive.ubuntu.com/ubuntu/pool/main/g/gcc-12/libgomp1_12-20220319-1ubuntu1_amd64.deb",
	"linux-arm64": "https://ports.ubuntu.com/ubuntu-ports/pool/main/g/gcc-12/libgomp1_12-20220319-1ubuntu1_arm64.deb",
}

// Folders the archives beside the build unpack into, so no file of theirs meets one of the build's before Stage takes what it needs
const (
	runtimeDir = ".runtime"
	openMPDir  = ".openmp"
)

// Feature the backends are listed under
const Feature = "Local models"

// Declares every backend to the package manager, each pinned as the lock pins it
func Register(registry *packages.Registry) {
	pins := packages.Pins(lock)
	var tools []packages.Package
	for _, backend := range Backends {
		tools = append(tools, declare(backend, pins[backend.Package]))
	}
	registry.Register(packages.Declared{Tools: tools})
}

// File name of llama.cpp's server on the target
func ServerName(target string) string {
	if strings.HasPrefix(target, "win32") {
		return "llama-server.exe"
	}
	return "llama-server"
}

// The backend as a package: optional, off PATH, its server at the root of its entry once Stage laid it out
func declare(b Backend, pin packages.Pin) packages.Package {
	gaps := map[string]string{}
	for _, target := range packages.Targets {
		if _, ok := b.Builds[target]; !ok {
			gaps[target] = fmt.Sprintf("llama.cpp publishes no %s build for %s", b.Title, Words(target))
		}
	}
	// Termux on the processors ggml-org builds nothing for: Termux's own llama.cpp serves on x86_64, the one of them its repository builds
	// it for besides aarch64
	for _, target := range packages.AndroidTargets {
		if _, ok := b.Builds[target]; ok || gaps[target] != "" {
			continue
		}
		gaps[target] = fmt.Sprintf("llama.cpp publishes no %s build for %s", b.Title, Words(target))
		if target == "linux-x64-bionic" {
			gaps[target] += ", and Termux's own llama.cpp installs in Termux with " + termux.Install("llama-cpp")
		}
	}
	return packages.Package{
		Name: b.Package, About: b.About, Feature: Feature, Optional: true, OffPath: true, Gaps: gaps, Pin: pin, NoProbe: true,
		Binary: map[string]string{"win32": ServerName("win32"), "posix": ServerName("linux")},
		URLs:   func(version, target string) ([]string, error) { return files(b, version, target) },
		Latest: func(cfg *config.Config, target, _ string) ([]string, error) { return latest(cfg, b, target) },
		Digest: digest,
		Unpack: unpack,
		Stage:  func(build *packages.Build) error { return stage(b, build) },
		Verify: func(entry, target string, standard func() string) string {
			if reason := standard(); reason != "" || target != packages.CurrentTarget() {
				return reason
			}
			return smoke(entry, target)
		},
		Repair: func(_ context.Context, _ *packages.Packages, _ packages.Reporter, _, _, reason string) (string, string) {
			return reason, remedy(b, reason)
		},
	}
}

// Addresses of the files of a version of the backend for the target, in the order they unpack: the build, the runtime of its toolkit
// where it has one, and the OpenMP library of an Ubuntu build. A version is the build's number, with the version of its toolkit after a
// plus where that differs from the one the backend was declared with
func files(b Backend, version, target string) ([]string, error) {
	build, ok := b.Builds[target]
	if !ok {
		return nil, fmt.Errorf("llama.cpp publishes no %s build for %s.", b.Title, Words(target))
	}
	number, toolkit, _ := strings.Cut(version, "+")
	if toolkit == "" {
		toolkit = build.Toolkit
	}
	infix := build.infix(toolkit)
	base := "https://github.com/" + repository + "/releases/download/b" + number + "/"
	windows := strings.HasPrefix(target, "win32")
	ext := "tar.gz"
	if windows {
		ext = "zip"
	}
	urls := []string{base + "llama-b" + number + "-bin-" + infix + "." + ext}
	switch {
	case build.Runtime && windows:
		urls = append(urls, base+"cudart-llama-bin-"+infix+".zip")
	case build.Runtime:
		urls = append(urls, base+"cudart-llama-b"+number+"-bin-"+infix+".tar.gz")
	}
	if deb, ok := openMP[target]; ok {
		urls = append(urls, deb)
	}
	return urls, nil
}

// Newest first versions of the backend llama.cpp publishes whole for the target, the build and its toolkit's runtime both there: the one
// llama.app's installer points at when it is among them, otherwise every one GitHub lists
func latest(cfg *config.Config, b Backend, target string) ([]string, error) {
	build, ok := b.Builds[target]
	if !ok {
		return nil, nil
	}
	releases, err := packages.GitHubBuilds(cfg, repository, 3)
	if err != nil {
		return nil, err
	}
	ext := `tar\.gz`
	if strings.HasPrefix(target, "win32") {
		ext = `zip`
	}
	toolkit := ""
	if build.Toolkit != "" {
		toolkit = `([0-9][0-9.]*)`
	}
	asset := regexp.MustCompile(`^llama-b([0-9]+)-bin-` + regexp.QuoteMeta(build.Prefix) + toolkit + regexp.QuoteMeta(build.Suffix) + `\.` + ext + `$`)
	var versions []string
	for _, release := range releases {
		for _, name := range release.Assets {
			m := asset.FindStringSubmatch(name)
			if m == nil || "b"+m[1] != release.Tag {
				continue
			}
			version := m[1]
			if len(m) > 2 && m[2] != build.Toolkit {
				version += "+" + m[2]
			}
			if urls, err := files(b, version, target); err == nil && carries(release, urls) {
				versions = append(versions, version)
			}
			break
		}
	}
	if body, err := packages.Fetch(cfg, installerLatest); err == nil {
		if number := buildNumber.Find(body); number != nil {
			for _, version := range versions {
				if n, _, _ := strings.Cut(version, "+"); n == string(number) {
					return []string{version}, nil
				}
			}
		}
	}
	return versions, nil
}

// Whether the release carries every file of the addresses that are its own
func carries(release packages.Release, urls []string) bool {
	prefix := "https://github.com/" + repository + "/releases/download/" + release.Tag + "/"
	for _, u := range urls {
		if name, own := strings.CutPrefix(u, prefix); own && !slices.Contains(release.Assets, name) {
			return false
		}
	}
	return true
}

// Digest GitHub publishes for a file of a release of llama.cpp, so pinning it downloads nothing. Empty for any other file, which is hashed
func digest(cfg *config.Config, version, url string) (string, error) {
	number, _, _ := strings.Cut(version, "+")
	tag := "b" + number
	name, own := strings.CutPrefix(url, "https://github.com/"+repository+"/releases/download/"+tag+"/")
	if !own {
		return "", nil
	}
	digests, err := packages.GitHubDigests(cfg, repository, tag)
	if err != nil {
		return "", err
	}
	return digests[name], nil
}

// Unpacks one archive: the build into the staged tree, the runtime of its toolkit and the OpenMP package each into a folder of its own
func unpack(b *packages.Build, archive string) error {
	name := filepath.Base(archive)
	switch {
	case strings.HasPrefix(name, "cudart-"):
		return packages.Extract(archive, filepath.Join(b.Dir, runtimeDir))
	case strings.HasSuffix(name, ".deb"):
		return packages.Extract(archive, filepath.Join(b.Dir, openMPDir))
	}
	return packages.Extract(archive, b.Dir)
}

// Lays the entry out with the server at its root: the folder that holds it hoisted, the runtime libraries of its toolkit and OpenMP put
// beside it, the folders they came in removed
func stage(b Backend, build *packages.Build) error {
	server := ServerName(build.Target)
	found := ""
	err := filepath.WalkDir(build.Dir, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && (d.Name() == runtimeDir || d.Name() == openMPDir):
			return filepath.SkipDir
		case found == "" && !d.IsDir() && strings.EqualFold(d.Name(), server):
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return err
	}
	if found == "" {
		return packages.Failure(b.Package, "The archive of llama.cpp holds no "+server+".", "Pin another version on its page in /programs.")
	}
	if err := hoist(filepath.Dir(found), build.Dir); err != nil {
		return err
	}
	runtimeFiles := filepath.Join(build.Dir, runtimeDir)
	if fsx.IsDir(runtimeFiles) {
		if err := spread(lone(runtimeFiles), build.Dir); err != nil {
			return err
		}
		if err := os.RemoveAll(runtimeFiles); err != nil {
			return err
		}
	}
	openMPFiles := filepath.Join(build.Dir, openMPDir)
	if fsx.IsDir(openMPFiles) {
		libs, _ := filepath.Glob(filepath.Join(openMPFiles, "usr", "lib", "*", "libgomp.so.1"))
		if len(libs) == 0 {
			return packages.Failure(b.Package, "The OpenMP package holds no libgomp.so.1.", "")
		}
		if err := fsx.Copy(libs[0], filepath.Join(build.Dir, "libgomp.so.1")); err != nil {
			return err
		}
		if err := os.RemoveAll(openMPFiles); err != nil {
			return err
		}
	}
	return nil
}

// Moves what the folder holds into root, which holds it, the folders left empty on the way removed. Nothing for the root itself
func hoist(dir, root string) error {
	if filepath.Clean(dir) == filepath.Clean(root) {
		return nil
	}
	items, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, item := range items {
		target := filepath.Join(root, item.Name())
		if fsx.Lexists(target) {
			return fmt.Errorf("The archive of llama.cpp has %s both beside its server and above it.", item.Name())
		}
		if err := fsx.Retry(func() error { return os.Rename(filepath.Join(dir, item.Name()), target) }); err != nil {
			return err
		}
	}
	for at := dir; filepath.Clean(at) != filepath.Clean(root) && fsx.Within(at, root); at = filepath.Dir(at) {
		if left, err := os.ReadDir(at); err != nil || len(left) > 0 || os.Remove(at) != nil {
			break
		}
	}
	return nil
}

// The folder an archive's lone top folder is, otherwise the folder itself
func lone(dir string) string {
	items, err := os.ReadDir(dir)
	if err == nil && len(items) == 1 && items[0].IsDir() {
		return filepath.Join(dir, items[0].Name())
	}
	return dir
}

// Moves the files of src into root at the same places below it, a file root already holds kept as the build has it
func spread(src, root string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(root, rel)
		if fsx.Lexists(target) {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o777); err != nil {
			return err
		}
		return fsx.Retry(func() error { return os.Rename(path, target) })
	})
}

// Variables the server of an entry runs with: the variables given, with the entry first where the system's loader looks for libraries, so
// it loads those it came with rather than others of the computer
func Environment(entry string, base map[string]string) map[string]string {
	env := maps.Clone(base)
	if env == nil {
		env = map[string]string{}
	}
	key := ""
	switch runtime.GOOS {
	case "linux", "android", "freebsd":
		key = "LD_LIBRARY_PATH"
	case "darwin":
		key = "DYLD_FALLBACK_LIBRARY_PATH"
	}
	if key != "" {
		env[key] = strings.Trim(entry+string(os.PathListSeparator)+env[key], string(os.PathListSeparator))
	}
	return env
}

// Why the entry's server does not run on this computer, from a run of its --version in its own folder. Empty when it answers
func smoke(entry, target string) string {
	server := filepath.Join(entry, ServerName(target))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, server, "--version")
	cmd.Dir = entry
	cmd.Env = proc.Environ(Environment(entry, proc.Machine()))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	proc.HideWindow(cmd)
	err := cmd.Run()
	said := strs.Tail(strings.TrimSpace(strings.ToValidUTF8(out.String(), "�")), 300)
	switch {
	case ctx.Err() != nil:
		return "`llama-server --version` did not finish within 60 seconds"
	case err == nil:
		return ""
	}
	reason := "`llama-server --version` could not run: " + err.Error()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		reason = fmt.Sprintf("`llama-server --version` ended with exit code %d", exit.ExitCode())
	}
	if said != "" {
		reason += " and said: " + said
	}
	return reason
}

// What a user does about a backend that did not pass its check, from what it said
func remedy(b Backend, reason string) string {
	lower := strings.ToLower(reason)
	switch {
	case strings.Contains(lower, "libcuda") || strings.Contains(lower, "nvcuda"):
		return missing("cuda") + " Or install the Vulkan or CPU backend in /local."
	case strings.Contains(lower, "vulkan"):
		return missing("vulkan")
	case strings.Contains(lower, "amdhip") || strings.Contains(lower, "rocm") || strings.Contains(lower, "hsa"):
		return missing("rocm")
	case strings.Contains(lower, "ze_loader") || strings.Contains(lower, "sycl") || strings.Contains(lower, "level_zero"):
		return missing("levelzero")
	case strings.Contains(lower, "opencl"):
		return missing("opencl")
	case strings.Contains(lower, "glibc_") || strings.Contains(lower, "glibcxx_"):
		return "The C library of this system is older than the one llama.cpp's builds need. Use a newer system to run local models."
	case strings.Contains(lower, "libgomp"):
		return "The OpenMP library that came with it is missing. Choose Check on its page in /programs, which installs it again."
	}
	return "Choose Check on its page in /programs, which installs it again, or pick another backend in /local."
}
