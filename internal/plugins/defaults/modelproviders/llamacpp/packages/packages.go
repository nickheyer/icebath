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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/termux"
)

//go:embed lock.json
var lock []byte

// GitHub repository publishing llama.cpp releases.
const repository = "ggml-org/llama.cpp"

// Official installer pointer used to select the latest verified release build.
const installerLatest = "https://huggingface.co/buckets/ggml-org/install.sh/resolve/latest"

// buildNumber matches the build number in an installer or release body, compiled on first use.
var buildNumber = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[0-9]+`) })

// openMP returns the Ubuntu 22.04 OpenMP runtime package bundled alongside the Linux build for target, or false if target has none.
func openMP(target string) (string, bool) {
	switch target {
	case "linux-x64":
		return "https://archive.ubuntu.com/ubuntu/pool/main/g/gcc-12/libgomp1_12-20220319-1ubuntu1_amd64.deb", true
	case "linux-arm64":
		return "https://ports.ubuntu.com/ubuntu-ports/pool/main/g/gcc-12/libgomp1_12-20220319-1ubuntu1_arm64.deb", true
	}
	return "", false
}

// Staging subdirectories for unpacking companion runtime archives.
const (
	runtimeDir = ".runtime"
	openMPDir  = ".openmp"
)

// Feature groups llama.cpp packages in the package manager.
const Feature = "llama.cpp"

// Section is the key of the llama.cpp settings section, llamacppconfig.Key, whose package imports this one.
const Section = "llamacpp"

// Register declares all llama.cpp backend packages with their lockfile pins.
func Register(registry *packages.Registry) {
	pins := packages.Pins(lock)
	var tools []packages.Package
	for _, backend := range Backends() {
		tools = append(tools, declare(backend, pins[backend.Package]))
	}
	registry.Register(packages.Declared{Tools: tools})
}

// ServerName returns the llama-server executable name for target.
func ServerName(target string) string {
	if strings.HasPrefix(target, "win32") {
		return "llama-server.exe"
	}
	return "llama-server"
}

// declare constructs the package manager definition for backend b.
func declare(b Backend, pin packages.Pin) packages.Package {
	gaps := map[string]string{}
	for _, target := range packages.Targets {
		if _, ok := b.Builds[target]; !ok {
			gaps[target] = fmt.Sprintf("No %s build of llama.cpp is published for %s", b.Title, Words(target))
		}
	}
	// Termux provides its own llama-cpp package on x86_64.
	for _, target := range packages.AndroidTargets {
		if _, ok := b.Builds[target]; ok || gaps[target] != "" {
			continue
		}
		gaps[target] = fmt.Sprintf("No %s build of llama.cpp is published for %s", b.Title, Words(target))
		if target == "linux-x64-bionic" {
			gaps[target] += ", or install Termux's llama-cpp with " + termux.Install("llama-cpp")
		}
	}
	return packages.Package{
		Name: b.Package, About: b.About, Feature: Feature, Section: Section, Optional: true, OffPath: true, Gaps: gaps, Pin: pin, NoProbe: true,
		MinimumGlibc: b.MinimumGlibc,
		Binary:       map[string]string{"win32": ServerName("win32"), "posix": ServerName("linux")},
		URLs:         func(version, target string) ([]string, error) { return files(b, version, target) },
		Latest:       func(cfg *config.Config, target, _ string) ([]string, error) { return latest(cfg, b, target) },
		Digest:       digest,
		Unpack:       unpack,
		Stage:        func(build *packages.Build) error { return stage(b, build) },
		Verify: func(entry, target string, standard func() string) string {
			if reason := standard(); reason != "" || target != packages.CurrentTarget() {
				return reason
			}
			return smoke(entry, target)
		},
		Repair: func(_ context.Context, _ *packages.Packages, _ *config.Config, _ packages.Reporter, _, _, reason string) (string, string) {
			return reason, remedy(b, reason)
		},
	}
}

// files returns release download URLs for backend version and target in unpack order.
func files(b Backend, version, target string) ([]string, error) {
	build, ok := b.Builds[target]
	if !ok {
		return nil, fmt.Errorf("No %s build of llama.cpp is published for %s.", b.Title, Words(target))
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
	if deb, ok := openMP(target); ok {
		urls = append(urls, deb)
	}
	return urls, nil
}

// latest returns available release versions for b and target, preferring the installer-pinned build.
func latest(cfg *config.Config, b Backend, target string) ([]string, error) {
	build, ok := b.Builds[target]
	if !ok {
		return nil, nil
	}
	releases, err := packages.GitHubBuilds(cfg, repository, 3)
	if err != nil {
		if versions := bucketVersions(cfg, b, target); len(versions) > 0 {
			return versions, nil
		}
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
		if number := buildNumber().Find(body); number != nil {
			for _, version := range versions {
				if n, _, _ := strings.Cut(version, "+"); n == string(number) {
					return []string{version}, nil
				}
			}
		}
	}
	return versions, nil
}

// installBucket is the Hugging Face bucket the official llama.cpp installer reads its builds from.
const installBucket = "ggml-org/install.sh"

// bucketVersions lists builds for b and target from the installer's Hugging Face bucket when the GitHub release index cannot be read: the
// installer's latest build first, then the builds the bucket tree lists, newest first, keeping only builds whose archives resolve.
func bucketVersions(cfg *config.Config, b Backend, target string) []string {
	var numbers []string
	if body, err := packages.Fetch(cfg, installerLatest); err == nil {
		if number := buildNumber().Find(body); number != nil {
			numbers = append(numbers, string(number))
		}
	}
	if listed, err := packages.HuggingFaceBucketTags(cfg, installBucket); err == nil {
		numbers = append(numbers, listed...)
	}
	var versions []string
	for _, number := range numbers {
		version := bucketVersion(b, target, number)
		if slices.Contains(versions, version) {
			continue
		}
		if _, err := files(b, version, target); err == nil {
			versions = append(versions, version)
		}
	}
	return versions
}

// bucketVersion returns the version string for build number of b on target, adding the CUDA toolkit the build was made with when it
// differs from the table's, as the release asset names carry it.
func bucketVersion(b Backend, target, number string) string {
	build, ok := b.Builds[target]
	n, err := strconv.Atoi(number)
	if !ok || err != nil || b.Name != "cuda" {
		return number
	}
	toolkit := cudaToolkit(n)
	if shown := fmt.Sprintf("%d.%d", toolkit[0], toolkit[1]); shown != build.Toolkit {
		return number + "+" + shown
	}
	return number
}

// carries reports whether release contains all assets expected for urls.
func carries(release packages.Release, urls []string) bool {
	prefix := "https://github.com/" + repository + "/releases/download/" + release.Tag + "/"
	for _, u := range urls {
		if name, own := strings.CutPrefix(u, prefix); own && !slices.Contains(release.Assets, name) {
			return false
		}
	}
	return true
}

// digest fetches the GitHub asset SHA-256 digest for release files, or empty for non-GitHub URLs.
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

// unpack extracts build, CUDA runtime, and OpenMP archives into separate staging directories.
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

// stage moves the server binary to the package root and merges companion runtime libraries.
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
		return packages.Failure(b.Package, "llama.cpp archive does not contain "+server+".", "Pin another version with /programs pin "+b.Package+" <version>.")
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
			return packages.Failure(b.Package, "The OpenMP package does not contain libgomp.so.1.", "")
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

// hoist moves contents of dir into root and removes empty parent directories.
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
			return fmt.Errorf("llama.cpp archive has duplicate %s in server and root directories.", item.Name())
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

// lone unwraps a single top-level directory inside dir if present.
func lone(dir string) string {
	items, err := os.ReadDir(dir)
	if err == nil && len(items) == 1 && items[0].IsDir() {
		return filepath.Join(dir, items[0].Name())
	}
	return dir
}

// spread moves files from src into root without overwriting existing files.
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

// Environment prepends entry to the platform dynamic library search path.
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

// smoke runs llama-server --version in entry and returns an error description on failure.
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
	said := strings.TrimSpace(strings.ToValidUTF8(out.String(), "�"))
	switch {
	case ctx.Err() != nil:
		return "`llama-server --version` timed out after 60 seconds"
	case err == nil:
		return ""
	}
	reason := "Failed to run `llama-server --version`: " + err.Error()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		reason = fmt.Sprintf("`llama-server --version` exited with code %d", exit.ExitCode())
	}
	if said != "" {
		reason += ": " + said
	}
	return reason
}

// remedy returns troubleshooting advice based on a verification failure message.
func remedy(b Backend, reason string) string {
	lower := strings.ToLower(reason)
	switch {
	case strings.Contains(lower, "libcuda") || strings.Contains(lower, "nvcuda"):
		return missing("cuda") + " Or run /llamacpp engine vulkan or /llamacpp engine cpu, then /llamacpp install."
	case strings.Contains(lower, "vulkan"):
		return missing("vulkan")
	case strings.Contains(lower, "amdhip") || strings.Contains(lower, "rocm") || strings.Contains(lower, "hsa"):
		return missing("rocm")
	case strings.Contains(lower, "ze_loader") || strings.Contains(lower, "sycl") || strings.Contains(lower, "level_zero"):
		return missing("levelzero")
	case strings.Contains(lower, "opencl"):
		return missing("opencl")
	case strings.Contains(lower, "glibc_") || strings.Contains(lower, "glibcxx_"):
		return "System C library is older than required by llama.cpp builds. Upgrade the OS to run local models."
	case strings.Contains(lower, "libgomp"):
		return "Bundled OpenMP library is missing. /programs check " + b.Package + " reinstalls it."
	}
	return "Reinstall the engine with /programs check " + b.Package + ", or choose another engine with /llamacpp engine <name>, then run " +
		"/llamacpp install."
}
