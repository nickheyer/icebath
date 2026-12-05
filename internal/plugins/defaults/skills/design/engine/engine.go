// The native engine of Impeccable, which its launchers and its hooks run: found where the launchers look for it, otherwise downloaded from
// the project's releases and checked against the digests the skill pins, kept where the launchers find it again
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

	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Address the releases of the engine are downloaded from, which IMPECCABLE_DOWNLOAD_BASE replaces
const Releases = "https://github.com/pbakaus/impeccable/releases/download"

// How long a download may take, and a run of engine-probe
const (
	downloadLimit = 5 * time.Minute
	probeLimit    = 15 * time.Second
)

// Where an engine was found
const (
	// The program a user named in the settings or in IMPECCABLE_BIN
	Named = "named"
	// The one the skill ships for this computer
	Bundled = "bundled"
	// The one Impeccable's own installer puts in the home folder
	Home = "home"
	// A download kept for the pinned version and checked against its digest
	Cached = "cached"
	// The one on the search path
	Path = "path"
	// Downloaded now
	Downloaded = "downloaded"
)

// An engine to run: the program, its version when it said one, and where it was found
type Engine struct {
	Program string
	Version string
	Source  string
}

// Why no engine can run, in lines a user reads
type Error struct {
	Lines []string
}

func (e *Error) Error() string { return strings.Join(e.Lines, "\n") }

// What finds the engine for the scripts of a rendered skill, as the launcher there does
type Resolver struct {
	// Folder of the launcher, holding VERSION and engine-checksums.txt
	Scripts string
	// Environment the engine runs in, whose HOME, PATH and IMPECCABLE_ variables the search reads
	Env map[string]string
	// Program the settings name, IMPECCABLE_BIN's when set
	Named string
	// Folder downloads are kept in, IMPECCABLE_HOME's when set, otherwise .impeccable in the home folder
	Folder string
	// Operating system and architecture, this computer's when empty
	GOOS, GOARCH string
	// Client downloads are made with, one of the environment's proxies when nil
	Client *http.Client
}

func (r *Resolver) goos() string {
	if r.GOOS != "" {
		return r.GOOS
	}
	return runtime.GOOS
}

// Names of the system and the architecture the release assets are named with, unknown for those the engine has no build for. On Windows
// the processor decides, since an x64 build of icebath may run on an ARM64 one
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

// Home folder of the environment, as the launchers read it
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

// Folder downloads are kept in
func (r *Resolver) root() string {
	if r.Folder != "" {
		return fsx.ExpandHome(r.Folder)
	}
	return filepath.Join(r.home(), ".impeccable")
}

// Version of the engine the skill pins, the first line of VERSION
func (r *Resolver) Pinned() string {
	data, err := os.ReadFile(filepath.Join(r.Scripts, "VERSION"))
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.ReplaceAll(string(data), "\r", ""), "\n")
	return strings.TrimSpace(line)
}

// Asset of the release this computer downloads
func (r *Resolver) Asset() string {
	system, arch := r.platform()
	return "impeccable-" + system + "-" + arch + r.exe()
}

// Where the download of the pinned version is kept
func (r *Resolver) Cache() string {
	return filepath.Join(r.root(), "bin", r.Pinned(), "impeccable"+r.exe())
}

// The launcher of the scripts, which the engine is told it runs for
func (r *Resolver) launcher() string {
	if r.goos() == "windows" {
		return filepath.Join(r.Scripts, "impeccable.cmd")
	}
	return filepath.Join(r.Scripts, "impeccable")
}

// Variables the launcher exports to the engine: the skill's folder, the launcher, and the folder and address of downloads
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

// The environment with the launcher's exports and more over it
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

// The engine run with the arguments, in the environment the launcher gives it
func (r *Resolver) Command(ctx context.Context, engine Engine, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, engine.Program, args...)
	cmd.Env = r.environ(nil)
	proc.HideWindow(cmd)
	return cmd
}

// Version the program says it is when asked engine-probe, false when it does not answer as the engine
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

// Digest the skill pins for an asset of a version, empty when it pins none. The asset's name read in any case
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

// Digests a download may have: that of this computer's asset, and on ARM64 Windows that of the x64 one, which runs there too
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

// Digest and version of the file a verified stamp records, its last line read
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

// Records that the download was checked: its digest and the version of the file it was read from (fsx.Version), which its time, size,
// file and time of change make, in a stamp beside it
func (r *Resolver) seal(path, digest, version string) {
	end := "\n"
	if r.goos() == "windows" {
		end = "\r\n"
	}
	_ = os.WriteFile(path+".verified", []byte(digest+" "+version+end), 0o644)
}

// Whether the cached download is the one the skill pins: its stamp says so for the version the file has now, otherwise its digest does. The
// version is taken before the bytes are read and a stamp written only for a file settled then (fsx.Settled), as one changed a moment ago
// may change again without its version moving. A file put in its place, whatever its time, moves its time of change and is read again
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

// The engine to run without downloading one: the named program, the skill's own build for this computer when it says the pinned version,
// the one Impeccable's installer put in the home folder, the checked download of the pinned version, then the one on the search path.
// What it passed over and why, for a person to read, beside it
func (r *Resolver) Find(ctx context.Context) (Engine, []string, error) {
	var passed []string
	if r.Named != "" {
		named := fsx.ExpandHome(r.Named)
		if executable(named) {
			version, _ := r.probe(ctx, named)
			return Engine{Program: named, Version: version, Source: Named}, passed, nil
		}
		passed = append(passed, fmt.Sprintf("The engine program %s the settings name is not a program of this computer.", named))
	}
	version := r.Pinned()
	system, arch := r.platform()
	bundled := filepath.Join(r.Scripts, "bin", system+"-"+arch, "impeccable"+r.exe())
	if fsx.IsFile(bundled) && (executable(bundled) || os.Chmod(bundled, 0o755) == nil) {
		probed, ok := r.probe(ctx, bundled)
		if version == "" || ok && probed == version {
			return Engine{Program: bundled, Version: probed, Source: Bundled}, passed, nil
		}
		said := fmt.Sprintf("%s says it is engine %s, but the skill pins %s.", bundled, probed, version)
		if probed == "" {
			said = fmt.Sprintf("%s names no version, but the skill pins %s.", bundled, version)
		}
		passed = append(passed, said)
	}
	home := filepath.Join(r.home(), ".impeccable", "bin", "impeccable"+r.exe())
	if executable(home) {
		if probed, ok := r.probe(ctx, home); ok {
			return Engine{Program: home, Version: probed, Source: Home}, passed, nil
		}
		passed = append(passed, home+" does not answer as the engine of Impeccable.")
	}
	if cached := r.Cache(); version != "" && executable(cached) {
		if r.verified(cached) {
			return Engine{Program: cached, Version: version, Source: Cached}, passed, nil
		}
		passed = append(passed, fmt.Sprintf("%s does not match the digest the skill pins for engine %s, so it is not run.", cached, version))
	}
	found := packages.Lookup("impeccable", r.Env)
	if found == "impeccable" {
		found, _ = exec.LookPath("impeccable")
	}
	if found != "" {
		if probed, ok := r.probe(ctx, found); ok {
			return Engine{Program: found, Version: probed, Source: Path}, passed, nil
		}
		passed = append(passed, found+" on the search path does not answer as the engine of Impeccable.")
	}
	return Engine{}, passed, &Error{Lines: append(passed, engineOf(version)+" is not on this computer.")}
}

// engineOf names the engine, with its version when one is known.
func engineOf(version string) string {
	if version == "" {
		return "The engine of Impeccable"
	}
	return "The engine " + version + " of Impeccable"
}

// The engine to run: the one Find finds, otherwise the pinned version downloaded from the releases of Impeccable, checked against the
// digest the skill pins and kept where its launchers find it again. A download cut short leaves nothing behind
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
			"Impeccable has no engine for this computer.",
			"Name an engine you built under Engine program in the Design skills settings, or set IMPECCABLE_BIN. Docs: https://impeccable.style"}}
	}
	own, x64 := r.digests()
	if own == "" && x64 == "" {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("Engine %s (%s) was not downloaded because the skill has no pinned digest for it.",
			version, r.Asset())}}
	}
	help := fmt.Sprintf("Setting up engine %s needs the network and a folder that can be written: choose another under Engine folder, or name "+
		"an engine under Engine program.", version)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("%s could not be made: %s", folder, err), help}}
	}
	part, err := os.CreateTemp(folder, ".impeccable.part.*")
	if err != nil {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("%s can't be written: %s", folder, err), help}}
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
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("Engine %s could not be downloaded from %s: %s", version, url, fetchErr), help}}
	}
	if !fsx.IsFile(tmp) {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("The file downloaded from %s was removed before it could be checked. Look in your "+
			"antivirus quarantine, and do not turn off the protection.", url)}}
	}
	if size(tmp) == "0" {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("The file downloaded from %s is empty, so it is not used.", url)}}
	}
	actual := hash(tmp)
	if actual == "" {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("The file downloaded from %s could not be read for checking, so it is not used.", url)}}
	}
	if !strings.EqualFold(actual, expected) {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("The file downloaded from %s does not match the skill's pinned digest, so it is not used.",
			url)}}
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("The checked file from %s could not be made executable: %s", url, err)}}
	}
	if err := os.Rename(tmp, cached); err != nil {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("The checked file from %s could not be saved to %s: %s", url, cached, err)}}
	}
	if !fsx.IsFile(cached) {
		return Engine{}, &Error{Lines: []string{fmt.Sprintf("%s was removed as soon as it was saved. Look in your antivirus quarantine, and "+
			"do not turn off the protection.", cached)}}
	}
	// No stamp is written for a file just kept: the next look reads its digest again and stamps it once it settled
	return Engine{Program: cached, Version: version, Source: Downloaded}, nil
}

// A failed answer of the releases, by its status
type status struct{ code int }

func (s *status) Error() string {
	return "the server answered " + strconv.Itoa(s.code) + " " + http.StatusText(s.code)
}

// Downloads the address into the file, following redirects, tried three times while the server fails or asks to wait, as the launchers'
// curl is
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
