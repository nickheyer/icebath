// Package engine locates, verifies, and downloads the Impeccable engine binary.
package engine

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	designconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Releases is the default base URL for engine downloads, overridable via IMPECCABLE_DOWNLOAD_BASE.
const Releases = "https://github.com/pbakaus/impeccable/releases/download"

// Timeouts for engine downloads and probes.
const (
	downloadLimit = 5 * time.Minute
	probeLimit    = 15 * time.Second
)

// Engine resolution sources.
const (
	// Configured in settings or IMPECCABLE_BIN.
	Named = "named"
	// Bundled with the skill for this platform.
	Bundled = "bundled"
	// Installed in the user's home folder by Impeccable's installer.
	Home = "home"
	// Cached download verified against the pinned checksum.
	Cached = "cached"
	// Found on PATH.
	Path = "path"
	// Downloaded during this install call.
	Downloaded = "downloaded"
)

// Engine describes a resolved Impeccable engine binary.
type Engine struct {
	Program string
	Version string
	Source  string
}

// Error stores user-facing diagnostic lines when no engine is available.
type Error struct {
	Lines []string
}

func (e *Error) Error() string { return strings.Join(e.Lines, "\n") }

// Resolver locates, probes, and installs the Impeccable engine matching launcher rules.
type Resolver struct {
	// Launcher folder containing VERSION and engine-checksums.txt.
	Scripts string
	// Process environment containing HOME, PATH, and IMPECCABLE_* variables.
	Env map[string]string
	// Configured binary path from settings or IMPECCABLE_BIN.
	Named string
	// Cache root folder from settings, IMPECCABLE_HOME, or ~/.impeccable.
	Folder string
	// Target OS and architecture; defaults to runtime values when empty.
	GOOS, GOARCH string
	// HTTP client used for downloads; defaults to environment proxy settings when nil.
	Client *http.Client
}

func (r *Resolver) goos() string {
	if r.GOOS != "" {
		return r.GOOS
	}
	return runtime.GOOS
}

// platform maps GOOS and GOARCH to release asset OS and architecture names.
// On Windows, processor environment variables select ARM64 even under x64 emulation.
func (r *Resolver) platform() (string, string) {
	system := "unknown"
	switch r.goos() {
	case "darwin", "linux", "windows":
		system = r.goos()
	}
	goarch := r.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	arch := "unknown"
	switch goarch {
	case "arm64":
		arch = "arm64"
	case "amd64":
		arch = "x64"
	}
	if system == "windows" {
		arch = "x64"
		if goarch == "arm64" || strings.EqualFold(r.Env["PROCESSOR_ARCHITECTURE"], "ARM64") ||
			strings.EqualFold(r.Env["PROCESSOR_ARCHITEW6432"], "ARM64") {
			arch = "arm64"
		}
	}
	return system, arch
}

func (r *Resolver) exe() string {
	if r.goos() == "windows" {
		return ".exe"
	}
	return ""
}

// home returns the user's home folder from the configured environment.
func (r *Resolver) home() string {
	if r.goos() == "windows" {
		if home := r.Env["USERPROFILE"]; home != "" {
			return home
		}
	}
	if home := r.Env["HOME"]; home != "" {
		return home
	}
	home, _ := os.UserHomeDir()
	return home
}

// root returns the base folder for cached engine downloads.
func (r *Resolver) root() string {
	if r.Folder != "" {
		return fsx.ExpandHome(r.Folder)
	}
	return filepath.Join(r.home(), ".impeccable")
}

// Pinned returns the engine version pinned in VERSION.
func (r *Resolver) Pinned() string {
	data, err := os.ReadFile(filepath.Join(r.Scripts, "VERSION"))
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.ReplaceAll(string(data), "\r", ""), "\n")
	return strings.TrimSpace(line)
}

// Asset returns the release asset filename for the target platform.
func (r *Resolver) Asset() string {
	system, arch := r.platform()
	return "impeccable-" + system + "-" + arch + r.exe()
}

// Cache returns the expected local path for the pinned engine binary.
func (r *Resolver) Cache() string {
	return filepath.Join(r.root(), "bin", r.Pinned(), "impeccable"+r.exe())
}

// launcher returns the launcher script path passed to the engine.
func (r *Resolver) launcher() string {
	if r.goos() == "windows" {
		return filepath.Join(r.Scripts, "impeccable.cmd")
	}
	return filepath.Join(r.Scripts, "impeccable")
}

// exports returns the IMPECCABLE_* environment variables required by the engine.
func (r *Resolver) exports() map[string]string {
	out := map[string]string{"IMPECCABLE_SKILL_DIR": r.Env["IMPECCABLE_SKILL_DIR"], "IMPECCABLE_SELF": r.Env["IMPECCABLE_SELF"],
		"IMPECCABLE_HOME": r.root(), "IMPECCABLE_DOWNLOAD_BASE": r.base()}
	if out["IMPECCABLE_SKILL_DIR"] == "" {
		out["IMPECCABLE_SKILL_DIR"] = filepath.Dir(r.Scripts)
	}
	if out["IMPECCABLE_SELF"] == "" {
		out["IMPECCABLE_SELF"] = r.launcher()
	}
	return out
}

func (r *Resolver) base() string {
	if base := strings.TrimRight(r.Env["IMPECCABLE_DOWNLOAD_BASE"], "/"); base != "" {
		return base
	}
	return Releases
}

// environ merges r.Env, r.exports, and extra into a process environment slice.
func (r *Resolver) environ(extra map[string]string) []string {
	env := map[string]string{}
	for k, v := range r.Env {
		env[k] = v
	}
	for k, v := range r.exports() {
		env[k] = v
	}
	for k, v := range extra {
		env[k] = v
	}
	return proc.Environ(env)
}

// Command builds an exec.Cmd to run the engine with the launcher environment.
func (r *Resolver) Command(ctx context.Context, engine Engine, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, engine.Program, args...)
	cmd.Env = r.environ(nil)
	proc.HideWindow(cmd)
	return cmd
}

// probe runs engine-probe on program and returns its reported version and whether it responded as the Impeccable engine.
func (r *Resolver) probe(ctx context.Context, program string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, probeLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, "engine-probe")
	cmd.Env = r.environ(map[string]string{"IMPECCABLE_LAUNCHER_PROBE": "1"})
	proc.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "impeccable-engine") {
			continue
		}
		if fields := strings.Fields(line); len(fields) >= 2 {
			return fields[1], true
		}
		return "", true
	}
	return "", false
}

// digest returns the pinned SHA-256 hex digest for version and asset, or empty if unpinned.
func (r *Resolver) digest(version, asset string) string {
	f, err := os.Open(filepath.Join(r.Scripts, "engine-checksums.txt"))
	if err != nil {
		return ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") || strings.HasPrefix(fields[0], ";") {
			continue
		}
		if len(fields) >= 3 && fields[0] == version && strings.EqualFold(fields[1], asset) {
			return strings.ToLower(fields[2])
		}
	}
	return ""
}

// digests returns the expected SHA-256 digests for the host platform, including x64 on Windows ARM64.
func (r *Resolver) digests() (string, string) {
	version := r.Pinned()
	system, arch := r.platform()
	x64 := ""
	if system == "windows" && arch == "arm64" {
		x64 = r.digest(version, "impeccable-windows-x64.exe")
	}
	return r.digest(version, r.Asset()), x64
}

func vouches(digest, own, x64 string) bool {
	digest = strings.ToLower(digest)
	return digest != "" && (digest == own || digest == x64)
}

func hash(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return ""
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func size(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return strconv.FormatInt(info.Size(), 10)
}

// stamp reads the digest and file version from a .verified stamp file.
func stamp(path string) (string, string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	digest, version := "", ""
	for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r", ""), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		digest, version = fields[0], ""
		if len(fields) > 1 {
			version = fields[1]
		}
	}
	return digest, version
}

// seal writes a .verified stamp alongside path with its SHA-256 digest and fsx.Version.
func (r *Resolver) seal(path, digest, version string) {
	end := "\n"
	if r.goos() == "windows" {
		end = "\r\n"
	}
	_ = os.WriteFile(path+".verified", []byte(digest+" "+version+end), 0o644)
}

// verified reports whether path matches a valid .verified stamp or the pinned SHA-256 digest, sealing settled files after verification.
func (r *Resolver) verified(path string) bool {
	own, x64 := r.digests()
	version, settled := fsx.Settled(path)
	sealed, at := stamp(path + ".verified")
	if sealed != "" && settled && version != "" && at == version && vouches(sealed, own, x64) {
		return true
	}
	if actual := hash(path); vouches(actual, own, x64) {
		if settled && version != "" && fsx.Version(path) == version {
			r.seal(path, actual, version)
		}
		return true
	}
	return false
}

func executable(path string) bool {
	return path != "" && fsx.Executable(path)
}

// Find searches configured, bundled, home, cached, and PATH locations for a usable Impeccable engine and returns skipped candidates.
func (r *Resolver) Find(ctx context.Context) (Engine, []string, error) {
	var passed []string
	if r.Named != "" {
		named := fsx.ExpandHome(r.Named)
		if executable(named) {
			version, _ := r.probe(ctx, named)
			return Engine{Program: named, Version: version, Source: Named}, passed, nil
		}
		passed = append(passed, fmt.Sprintf("Configured engine path %s is not executable.", named))
	}
	version := r.Pinned()
	system, arch := r.platform()
	bundled := filepath.Join(r.Scripts, "bin", system+"-"+arch, "impeccable"+r.exe())
	if fsx.IsFile(bundled) && (executable(bundled) || os.Chmod(bundled, 0o755) == nil) {
		probed, ok := r.probe(ctx, bundled)
		if version == "" || ok && probed == version {
			return Engine{Program: bundled, Version: probed, Source: Bundled}, passed, nil
		}
		said := fmt.Sprintf("%s reports engine %s, but the skill pins %s.", bundled, probed, version)
		if probed == "" {
			said = fmt.Sprintf("%s did not report a version, but the skill pins %s.", bundled, version)
		}
		passed = append(passed, said)
	}
	home := filepath.Join(r.home(), ".impeccable", "bin", "impeccable"+r.exe())
	if executable(home) {
		if probed, ok := r.probe(ctx, home); ok {
			return Engine{Program: home, Version: probed, Source: Home}, passed, nil
		}
		passed = append(passed, home+" did not respond as the Impeccable engine.")
	}
	if cached := r.Cache(); version != "" && executable(cached) {
		if r.verified(cached) {
			return Engine{Program: cached, Version: version, Source: Cached}, passed, nil
		}
		passed = append(passed, fmt.Sprintf("%s does not match the pinned checksum for engine %s and will not run.", cached, version))
	}
	found := packages.Lookup("impeccable", r.Env)
	if found == "impeccable" {
		found, _ = exec.LookPath("impeccable")
	}
	if found != "" {
		if probed, ok := r.probe(ctx, found); ok {
			return Engine{Program: found, Version: probed, Source: Path}, passed, nil
		}
		passed = append(passed, found+" on PATH did not respond as the Impeccable engine.")
	}
	return Engine{}, passed, &Error{Lines: append(passed, engineOf(version)+" is not installed.")}
}

// engineOf formats the engine name with an optional version.
func engineOf(version string) string {
	if version == "" {
		return "The Impeccable engine"
	}
	return "Impeccable engine " + version
}

// Install returns an existing engine from Find or downloads, verifies, and caches the pinned release binary.
func (r *Resolver) Install(ctx context.Context) (Engine, error) {
	if engine, _, err := r.Find(ctx); err == nil {
		return engine, nil
	}
	version := r.Pinned()
	system, arch := r.platform()
	cached := r.Cache()
	folder := filepath.Dir(cached)
	if version == "" || system == "unknown" || arch == "unknown" {
		return Engine{}, &Error{Lines: []string{
			"Impeccable does not provide a prebuilt engine for this platform.",
			"Set " + designconfig.ImpeccableEngine + " to an Impeccable executable you built, or set IMPECCABLE_BIN. " +
				"Docs: https://impeccable.style"}}
	}
	own, x64 := r.digests()
	if own == "" && x64 == "" {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("Engine %s (%s) was not downloaded because no pinned checksum exists for it.",
			version, r.Asset())}}
	}
	help := fmt.Sprintf("Installing engine %s requires network access and a writable folder: choose another Engine folder or configure "+
		"Engine executable.", version)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("Failed to create %s: %s", folder, err), help}}
	}
	part, err := os.CreateTemp(folder, ".impeccable.part.*")
	if err != nil {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("%s is not writable: %s", folder, err), help}}
	}
	tmp := part.Name()
	part.Close()
	defer os.Remove(tmp)
	url, expected := "", ""
	var fetchErr error
	if own != "" {
		url, expected = r.base()+"/engine-v"+version+"/"+r.Asset(), own
		fetchErr = r.fetch(ctx, url, tmp)
	}
	if (own == "" || fetchErr != nil) && x64 != "" {
		url, expected = r.base()+"/engine-v"+version+"/impeccable-windows-x64.exe", x64
		fetchErr = r.fetch(ctx, url, tmp)
	}
	if fetchErr != nil {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("Failed to download engine %s from %s: %s", version, url, fetchErr), help}}
	}
	if !fsx.IsFile(tmp) {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("The file downloaded from %s disappeared before verification. Check "+
			"antivirus quarantine without disabling protection.", url)}}
	}
	if size(tmp) == "0" {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("The file downloaded from %s is empty and cannot be used.", url)}}
	}
	actual := hash(tmp)
	if actual == "" {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("The file downloaded from %s could not be read for verification.", url)}}
	}
	if !strings.EqualFold(actual, expected) {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("The file downloaded from %s failed checksum verification.", url)}}
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("The verified file from %s could not be made executable: %s", url, err)}}
	}
	if err := os.Rename(tmp, cached); err != nil {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("Failed to save %s to %s: %s", url, cached, err)}}
	}
	if !fsx.IsFile(cached) {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("%s disappeared immediately after saving. Check antivirus quarantine without "+
			"disabling protection.", cached)}}
	}
	// Defer writing the .verified stamp until the next verification check after the file settles.
	return Engine{Program: cached, Version: version, Source: Downloaded}, nil
}

// status represents an HTTP error response from the release server.
type status struct{ code int }

func (s *status) Error() string {
	return "HTTP " + strconv.Itoa(s.code) + " " + http.StatusText(s.code)
}

// fetch downloads url into dest, retrying up to three times on transient server or timeout errors.
func (r *Resolver) fetch(ctx context.Context, url, dest string) error {
	client := r.Client
	if client == nil {
		client = httpx.Client(func(name string) string { return r.Env[name] }, downloadLimit)
	}
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		if last = r.fetchOnce(ctx, client, url, dest); last == nil {
			return nil
		}
		var failed *status
		if ctx.Err() != nil || errors.As(last, &failed) && failed.code < 500 && failed.code != http.StatusRequestTimeout &&
			failed.code != http.StatusTooManyRequests {
			return last
		}
	}
	return last
}

func (r *Resolver) fetchOnce(ctx context.Context, client *http.Client, url, dest string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", "icebath-agent")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		return &status{code: response.StatusCode}
	}
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, response.Body); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
