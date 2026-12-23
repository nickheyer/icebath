package packages

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Pinned native build inputs for Windows ARM64 source builds.
const (
	// Visual Studio Build Tools bootstrapper, whose Authenticode signature is checked before it runs.
	vsBootstrapper = "https://aka.ms/vs/17/release/vs_BuildTools.exe"
	// rustup installer for ARM64 Windows and its published SHA-256 digest.
	rustupInstaller = "https://static.rust-lang.org/rustup/archive/1.28.2/aarch64-pc-windows-msvc/rustup-init.exe"
	rustupDigest    = "de9f7d29ccd39efa59a3dda3ec363b396e09b92681229b9b8f6aaa4c84285e9c"
	// Rust toolchain installed for ARM64 source builds.
	rustToolchain = "1.98.0-aarch64-pc-windows-msvc"
	// vcpkg repository and the commit its OpenSSL port is pinned to.
	vcpkgRepository = "https://github.com/microsoft/vcpkg.git"
	vcpkgCommit     = "00c5775211f45cd08b37fce0484b4cb940e422ab"
	// vcpkg triplet for a static OpenSSL linked against the dynamic C runtime.
	opensslTriplet = "arm64-windows-static-md"
)

// Python packages whose source builds link OpenSSL (openssl-sys).
var opensslBuilds = []string{"cryptography"}

// Visual Studio components providing the C/C++ compiler for each Windows architecture.
var vcComponent = sync.OnceValue(func() map[string]string {
	return map[string]string{"x64": "Microsoft.VisualStudio.Component.VC.Tools.x86.x64", "arm64": "Microsoft.VisualStudio.Component.VC.Tools.ARM64"}
})

// nativeEnvironment prepares the native build tools set e needs to compile from source on target and returns the build environment.
// On Windows that means a Visual Studio C/C++ toolset, installed when missing. On ARM64 it also means the toolset's developer
// environment, Clang, Rust, and a static OpenSSL built with vcpkg, because packages such as cryptography ship no ARM64 wheel.
func (h *Packages) nativeEnvironment(ctx context.Context, cfg *config.Config, e *Extra, target string, base map[string]string,
	r Reporter) (map[string]string, error) {
	builds := e.Build[target]
	if len(builds) == 0 || !strings.HasPrefix(target, "win32-") {
		return base, nil
	}
	r = reporter(r)
	arch := strings.TrimPrefix(target, "win32-")
	root := h.buildToolsRoot()
	if err := os.MkdirAll(root, 0o777); err != nil {
		return nil, err
	}
	b := &builder{h: h, ctx: ctx, cfg: cfg, root: root, log: filepath.Join(root, "build.log"), report: r, title: e.Title, name: e.Name}
	if arch != "arm64" {
		if compilerPresent(ctx, base) {
			return base, nil
		}
		if _, err := b.visualStudio(arch, false); err != nil {
			return nil, err
		}
		return base, nil
	}
	env := cloneEnv(base)
	vs, err := b.visualStudio(arch, true)
	if err != nil {
		return nil, err
	}
	clang := findClang(vs, env)
	r.Line(fmt.Sprintf("%s builds %s with the ARM64 C++ tools in %s.", e.Title, strs.And(builds), vs), ToneDetail)
	if err := b.developerEnvironment(vs, env); err != nil {
		return nil, err
	}
	linker := filepath.Join(getEnv(env, "VCToolsInstallDir"), "bin", "HostARM64", "ARM64", "link.exe")
	if getEnv(env, "VCToolsInstallDir") == "" || !fsx.IsFile(linker) {
		return nil, b.failure(fmt.Sprintf("The MSVC linker is missing from %q.", getEnv(env, "VCToolsInstallDir")), "")
	}
	// rustc's cc crate would take link.exe from PATH, which under Git Bash is coreutils' link, so the MSVC linker is pinned.
	setEnv(env, "CARGO_TARGET_AARCH64_PC_WINDOWS_MSVC_LINKER", linker)
	setEnv(env, "CC_aarch64_pc_windows_msvc", clang)
	if rusty(e.BuildDeps) {
		if err := b.rust(env); err != nil {
			return nil, err
		}
	}
	if slices.ContainsFunc(builds, func(name string) bool { return slices.Contains(opensslBuilds, normalName(name)) }) {
		if err := b.openssl(vs, env); err != nil {
			return nil, err
		}
	}
	return env, nil
}

// builder runs the steps of one native build environment preparation.
type builder struct {
	h      *Packages
	ctx    context.Context
	cfg    *config.Config
	root   string
	log    string
	report Reporter
	title  string
	// Name of the Python set being prepared, which /programs install takes
	name string
}

// failure returns an InstallError for the set being prepared, pointing at the build log.
func (b *builder) failure(cause, remedy string) error {
	if remedy == "" {
		remedy = "See the full output in " + b.log + ", then " + b.reinstall() + "."
	}
	return Failure(b.title, cause, remedy)
}

// reinstall says how to install the set being prepared again.
func (b *builder) reinstall() string {
	return "reinstall " + b.title + " with /programs install " + b.name
}

// step runs argv with env, streaming its output into the build log and the newest line into the status, and fails with the last
// lines of output when the command does.
func (b *builder) step(label string, env map[string]string, dir string, argv ...string) error {
	b.report.Line(label+"...", ToneDetail)
	logFile, err := os.OpenFile(b.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o666)
	if err != nil {
		return err
	}
	defer logFile.Close()
	fmt.Fprintf(logFile, "==> %s (%s)\n", label, time.Now().UTC().Format(time.RFC3339))
	cmd := exec.CommandContext(b.ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = proc.Environ(env)
	cmd.WaitDelay = 5 * time.Second
	proc.HideWindow(cmd)
	reader, writer := io.Pipe()
	cmd.Stdout, cmd.Stderr = writer, writer
	if err := cmd.Start(); err != nil {
		writer.Close()
		return b.failure(fmt.Sprintf("Could not run %s: %v", filepath.Base(argv[0]), err), "")
	}
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		writer.Close()
		done <- err
	}()
	var recent []string
	lines := bufio.NewScanner(reader)
	lines.Buffer(make([]byte, 64*1024), 1024*1024)
	for lines.Scan() {
		line := strings.TrimRight(lines.Text(), "\r")
		fmt.Fprintln(logFile, line)
		// git and vcpkg redraw progress with bare carriage returns, so the newest part is the status.
		if parts := strings.Split(line, "\r"); strings.TrimSpace(parts[len(parts)-1]) != "" {
			b.report.Status(label + ": " + strings.TrimSpace(parts[len(parts)-1]))
		}
		recent = append(recent, line)
		if len(recent) > 20 {
			recent = recent[1:]
		}
	}
	if scanErr := lines.Err(); scanErr != nil {
		// Drain the rest so the command is not blocked writing output nobody reads.
		_, _ = io.Copy(io.Discard, reader)
	}
	err = <-done
	b.report.Status("")
	if err == nil {
		return nil
	}
	if b.ctx.Err() != nil {
		return b.ctx.Err()
	}
	return b.failure(fmt.Sprintf("%s failed: %v. Last output:\n%s", label, err, strings.Join(recent, "\n")), "")
}

// visualStudio returns the newest Visual Studio installation with the C/C++ toolset for arch (and Clang when clang is set),
// installing the Build Tools when they are missing.
func (b *builder) visualStudio(arch string, clang bool) (string, error) {
	vs := findVisualStudio(b.ctx, arch)
	if vs != "" && (!clang || findClang(vs, proc.Machine()) != "") {
		return vs, nil
	}
	missing := "The C++ build tools for " + arch + " Windows are missing"
	if clang {
		missing = "The ARM64 C++ or Clang build tools are missing"
	}
	elevated := windows.GetCurrentProcessToken().IsElevated()
	if !elevated && !canPrompt() {
		return "", b.failure(missing+", and administrator approval cannot be asked for from this session.",
			"Install them from an administrator PowerShell:"+installLines(compilerInstall)+"\nThen "+b.reinstall()+".")
	}
	installer := filepath.Join(b.root, "vs-buildtools.exe")
	b.report.Line("Installing Visual Studio Build Tools to compile packages that have no prebuilt Windows "+arch+" build. This downloads "+
		"several GB and can take 20 minutes or more. The Visual Studio installer shows its progress in its own window.", ToneStep)
	if _, err := b.h.Download(b.cfg.Getenv, []Source{{URL: vsBootstrapper, Dest: installer}}).Run(b.ctx, nil); err != nil {
		return "", b.failure("Could not download the Visual Studio Build Tools installer: "+err.Error(), retryDownloadRemedy)
	}
	if err := microsoftSigned(b.ctx, installer); err != nil {
		os.Remove(installer)
		return "", b.failure(err.Error(), "")
	}
	args := []string{"--passive", "--wait", "--norestart", "--nocache", "--add", "Microsoft.VisualStudio.Workload.VCTools", "--includeRecommended",
		"--add", vcComponent()[arch]}
	if clang {
		args = append(args, "--add", "Microsoft.VisualStudio.Component.VC.Llvm.Clang")
	}
	if vs != "" {
		args = append([]string{"modify", "--installPath", vs}, args...)
	}
	code, err := runInstaller(b.ctx, installer, args, elevated, b.report)
	if err != nil {
		return "", b.failure(err.Error(), "")
	}
	if code != 0 && code != 3010 {
		return "", b.failure(fmt.Sprintf("The Visual Studio installer exited with code %d.", code), "")
	}
	vs = findVisualStudio(b.ctx, arch)
	if vs == "" {
		return "", b.failure("The C++ build tools are still unavailable after installing them.", "Restart Windows if the installer asked for it, "+
			"then "+b.reinstall()+".")
	}
	if clang && findClang(vs, proc.Machine()) == "" {
		return "", b.failure("The Clang compiler is still missing after installing the build tools.", "")
	}
	b.report.Line("Installed Visual Studio Build Tools in "+vs+".", ToneGood)
	return vs, nil
}

// findVisualStudio asks vswhere for the newest installation carrying the C/C++ toolset for arch.
func findVisualStudio(ctx context.Context, arch string) string {
	locator := vswhere()
	if locator == "" {
		return ""
	}
	out, err := proc.Helper(ctx, nil, locator, "-latest", "-products", "*", "-requires", vcComponent()[arch], "-property", "installationPath").Output()
	if err != nil {
		return ""
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(first)
}

// findClang returns clang.exe from PATH, LLVM's own install, or the Visual Studio installation's bundled LLVM.
func findClang(vs string, env map[string]string) string {
	if found := Which("clang.exe", env[pathKey(env)]); found != "" {
		return found
	}
	candidates := []string{filepath.Join(os.Getenv("ProgramFiles"), "LLVM", "bin", "clang.exe")}
	if vs != "" {
		candidates = append(candidates, filepath.Join(vs, "VC", "Tools", "Llvm", "ARM64", "bin", "clang.exe"), filepath.Join(vs, "VC", "Tools", "Llvm", "bin", "clang.exe"))
	}
	for _, candidate := range candidates {
		if fsx.IsFile(candidate) {
			return candidate
		}
	}
	return ""
}

// canPrompt reports whether a UAC prompt can reach someone: an interactive desktop session that is not CI or a remote shell.
func canPrompt() bool {
	for _, name := range []string{"CI", "GITHUB_ACTIONS", "SSH_CONNECTION", "SSH_CLIENT"} {
		if os.Getenv(name) != "" {
			return false
		}
	}
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil {
		return false
	}
	// Session 0 hosts services, which have no desktop to show a prompt on.
	return session != 0
}

// microsoftSigned verifies that file carries a valid Authenticode signature from Microsoft Corporation.
func microsoftSigned(ctx context.Context, file string) error {
	shell := powershell()
	if shell == "" {
		return errors.New("PowerShell is required to verify the Visual Studio installer's signature.")
	}
	script := "$s = Get-AuthenticodeSignature -LiteralPath $env:ICEBATH_SIGNED; [Console]::Out.Write($s.Status.ToString() + '|' + " +
		"$s.SignerCertificate.Subject)"
	env := proc.Machine()
	env["ICEBATH_SIGNED"] = file
	out, err := run(ctx, command{argv: []string{shell, "-NoProfile", "-NonInteractive", "-Command", script}, env: env, timeout: 2 * time.Minute})
	if err != nil {
		return fmt.Errorf("Could not check the Visual Studio installer's signature: %v", err)
	}
	status, subject, _ := strings.Cut(strings.TrimSpace(out.stdout), "|")
	// The organization must be a whole field of the subject, not a substring of a longer name.
	organization := slices.ContainsFunc(strings.Split(subject, ","), func(field string) bool { return strings.TrimSpace(field) == "O=Microsoft Corporation" })
	if status != "Valid" || !organization {
		return errors.New("The downloaded Visual Studio installer does not carry a valid Microsoft signature, so it was not run.")
	}
	return nil
}

// powershell returns Windows PowerShell or PowerShell 7 from PATH, or "".
func powershell() string {
	path := os.Getenv("PATH")
	return cmp.Or(Which("powershell.exe", path), Which("pwsh.exe", path))
}

// runInstaller runs the Visual Studio installer and returns its exit code, asking for administrator approval when not elevated.
func runInstaller(ctx context.Context, installer string, args []string, elevated bool, r Reporter) (int, error) {
	if elevated {
		cmd := exec.CommandContext(ctx, installer, args...)
		err := cmd.Run()
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return exit.ExitCode(), nil
		}
		if err != nil {
			return 0, fmt.Errorf("Could not run the Visual Studio installer: %v", err)
		}
		return 0, nil
	}
	shell := powershell()
	if shell == "" {
		return 0, errors.New("PowerShell is required to ask for administrator approval.")
	}
	r.Line("Windows asks for administrator approval to install the build tools.", ToneDetail)
	// Start-Process joins its argument list with spaces and quotes nothing, so each argument is quoted for the installer's command
	// line (an install path under Program Files holds spaces) and then written as a single-quoted PowerShell literal.
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = "'" + strings.ReplaceAll(syscall.EscapeArg(arg), "'", "''") + "'"
	}
	// A declined approval is an error Start-Process raises, and stopping on it exits non-zero instead of printing an empty exit code.
	script := "$ErrorActionPreference = 'Stop'; $p = Start-Process -FilePath $env:ICEBATH_INSTALLER -ArgumentList @(" + strings.Join(quoted, ",") +
		") -Verb RunAs -Wait -PassThru; [Console]::Out.Write($p.ExitCode)"
	env := proc.Machine()
	env["ICEBATH_INSTALLER"] = installer
	out, err := run(ctx, command{argv: []string{shell, "-NoProfile", "-NonInteractive", "-Command", script}, env: env})
	if err != nil {
		return 0, fmt.Errorf("Could not start the Visual Studio installer: %v", err)
	}
	if out.code != 0 {
		return 0, errors.New("Administrator approval was declined or is unavailable, so the build tools were not installed.")
	}
	var code int
	if _, err := fmt.Sscan(strings.TrimSpace(out.stdout), &code); err != nil {
		return 0, fmt.Errorf("The Visual Studio installer did not report an exit code: %s", strs.Line(out.stdout+out.stderr))
	}
	return code, nil
}

// developerEnvironment loads the ARM64 Visual Studio developer environment into env, reusing one the environment already carries.
// VsDevCmd prepends its paths again on every call, so a matching, usable environment is kept rather than stacked.
func (b *builder) developerEnvironment(vs string, env map[string]string) error {
	ready := strings.EqualFold(strings.TrimRight(getEnv(env, "VSINSTALLDIR"), `\`), strings.TrimRight(vs, `\`)) &&
		getEnv(env, "VSCMD_ARG_HOST_ARCH") == "arm64" && getEnv(env, "VSCMD_ARG_TGT_ARCH") == "arm64" && getEnv(env, "INCLUDE") != "" &&
		getEnv(env, "LIB") != "" && Which("cl.exe", env[pathKey(env)]) != ""
	if !ready {
		devCmd := filepath.Join(vs, "Common7", "Tools", "VsDevCmd.bat")
		comspec := cmp.Or(getEnv(env, "ComSpec"), filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"))
		cmd := exec.CommandContext(b.ctx, comspec)
		// cmd.exe parses its own command line, so the whole line (program name first) is passed exactly as written, outer quotes kept.
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: syscall.EscapeArg(comspec) + ` /d /s /c ""` + devCmd +
			`" -no_logo -arch=arm64 -host_arch=arm64 >nul && set"`}
		cmd.Env = proc.Environ(env)
		proc.HideWindow(cmd)
		out, err := cmd.Output()
		if err != nil {
			return b.failure("Could not initialize the ARM64 Visual Studio developer environment: "+err.Error()+".", "")
		}
		for _, line := range strings.Split(string(out), "\n") {
			if key, value, ok := strings.Cut(strings.TrimRight(line, "\r"), "="); ok && key != "" {
				setEnv(env, key, value)
			}
		}
	}
	if Which("cl.exe", env[pathKey(env)]) == "" {
		return b.failure("The ARM64 C++ compiler is unavailable after loading the developer environment.", "")
	}
	return nil
}

// rust makes the ARM64 Rust toolchain available in env, installing rustup and the pinned toolchain when missing.
func (b *builder) rust(env map[string]string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	// Child builds may isolate HOME, so Rust stays anchored to the homes used here.
	for key, fallback := range map[string]string{"CARGO_HOME": filepath.Join(home, ".cargo"), "RUSTUP_HOME": filepath.Join(home, ".rustup")} {
		value := cmp.Or(getEnv(env, key), fallback)
		if abs, err := filepath.Abs(value); err == nil {
			value = abs
		}
		setEnv(env, key, value)
	}
	cargoBin := filepath.Join(getEnv(env, "CARGO_HOME"), "bin")
	key := pathKey(env)
	if !slices.ContainsFunc(filepath.SplitList(env[key]), func(dir string) bool { return strings.EqualFold(filepath.Clean(dir), cargoBin) }) {
		env[key] = cargoBin + string(os.PathListSeparator) + env[key]
	}
	rustup := Which("rustup.exe", env[key])
	if rustup == "" {
		installer := filepath.Join(b.root, "rustup-init.exe")
		if _, err := b.h.Download(b.cfg.Getenv, []Source{{URL: rustupInstaller, Dest: installer, SHA256: rustupDigest}}).Run(b.ctx, nil); err != nil {
			return b.failure("Could not download the Rust installer: "+err.Error(), retryDownloadRemedy)
		}
		if err := b.step("Installing the Rust toolchain ("+rustToolchain+")", env, b.root, installer, "-y", "--no-modify-path", "--profile", "minimal",
			"--default-toolchain", rustToolchain); err != nil {
			return err
		}
		if rustup = Which("rustup.exe", env[key]); rustup == "" {
			return b.failure("rustup is still missing after installing Rust.", "")
		}
	}
	info := ""
	if rustc := Which("rustc.exe", env[key]); rustc != "" {
		if out, err := run(b.ctx, command{argv: []string{rustc, "-vV"}, env: env, timeout: time.Minute}); err == nil {
			info = out.stdout
		}
	}
	if !strings.Contains(info, "host: aarch64-pc-windows-msvc") {
		if err := b.step("Installing Rust "+rustToolchain, env, b.root, rustup, "toolchain", "install", rustToolchain, "--profile", "minimal"); err != nil {
			return err
		}
		setEnv(env, "RUSTUP_TOOLCHAIN", rustToolchain)
	}
	b.report.Line(b.title+" builds using the ARM64 Rust toolchain.", ToneDetail)
	return nil
}

// openssl builds or reuses a static ARM64 OpenSSL with vcpkg and points OPENSSL_DIR at it.
func (b *builder) openssl(vs string, env map[string]string) error {
	root, err := b.vcpkg(env)
	if err != nil {
		return err
	}
	setEnv(env, "VCPKG_ROOT", root)
	// vcpkg picks the newest Visual Studio itself, which may lack the native ARM64 toolset, so it uses the one loaded here instead.
	if getEnv(env, "VCPKG_VISUAL_STUDIO_PATH") == "" {
		setEnv(env, "VCPKG_VISUAL_STUDIO_PATH", vs)
	}
	prefix := filepath.Join(root, "installed", opensslTriplet)
	required := []string{filepath.Join("include", "openssl", "ssl.h"), filepath.Join("lib", "libcrypto.lib"), filepath.Join("lib", "libssl.lib")}
	present := func() []string {
		var missing []string
		for _, rel := range required {
			if !fsx.IsFile(filepath.Join(prefix, rel)) {
				missing = append(missing, rel)
			}
		}
		return missing
	}
	if len(present()) > 0 {
		// vcpkg refuses a binary cache directory that does not exist yet.
		if cache := getEnv(env, "VCPKG_DEFAULT_BINARY_CACHE"); cache != "" {
			if err := os.MkdirAll(cache, 0o777); err != nil {
				return err
			}
		}
		if err := b.step("Building static ARM64 OpenSSL with vcpkg (several minutes)", env, root, filepath.Join(root, "vcpkg.exe"), "install",
			"openssl:"+opensslTriplet, "--classic", "--disable-metrics", "--x-install-root="+filepath.Join(root, "installed")); err != nil {
			return err
		}
	}
	if missing := present(); len(missing) > 0 {
		return b.failure(fmt.Sprintf("The OpenSSL installation in %s is damaged: %s is missing.", prefix, strs.And(missing)),
			"Repair the openssl:"+opensslTriplet+" package in "+root+", then "+b.reinstall()+".")
	}
	setEnv(env, "OPENSSL_DIR", prefix)
	setEnv(env, "OPENSSL_STATIC", "1")
	b.report.Line(b.title+" builds against the static OpenSSL in "+prefix+".", ToneDetail)
	return nil
}

// vcpkg returns a vcpkg checkout with an OpenSSL port, cloning and bootstrapping a pinned one when none exists. Visual Studio's own
// manifest-only vcpkg has no ports tree, so it does not count.
func (b *builder) vcpkg(env map[string]string) (string, error) {
	candidates := []string{getEnv(env, "VCPKG_ROOT"), getEnv(env, "VCPKG_INSTALLATION_ROOT")}
	if found := Which("vcpkg.exe", env[pathKey(env)]); found != "" {
		candidates = append(candidates, filepath.Dir(found))
	}
	own := filepath.Join(b.root, "vcpkg")
	candidates = append(candidates, filepath.Join(getEnv(env, "SystemDrive")+`\`, "vcpkg"), own)
	for _, candidate := range candidates {
		if candidate != "" && fsx.IsFile(filepath.Join(candidate, "vcpkg.exe")) && fsx.IsFile(filepath.Join(candidate, "ports", "openssl", "portfile.cmake")) {
			return candidate, nil
		}
	}
	if !fsx.Lexists(filepath.Join(own, ".git")) {
		git, err := b.git(env)
		if err != nil {
			return "", err
		}
		if err := b.step("Downloading vcpkg to build OpenSSL for ARM64", env, b.root, git, "clone", "--progress", vcpkgRepository, own); err != nil {
			return "", err
		}
		if err := b.step("Pinning vcpkg", env, own, git, "-C", own, "checkout", "--detach", vcpkgCommit); err != nil {
			return "", err
		}
	}
	if err := b.step("Building vcpkg", env, own, filepath.Join(own, "bootstrap-vcpkg.bat"), "-disableMetrics"); err != nil {
		return "", err
	}
	return own, nil
}

// git returns a git executable, installing icebath's managed Git for Windows when none is on PATH.
func (b *builder) git(env map[string]string) (string, error) {
	if found := Which("git.exe", env[pathKey(env)]); found != "" {
		return found, nil
	}
	runner, err := b.h.Ensure(b.ctx, b.cfg, Git, Ensuring{Explicit: true, Report: b.report})
	if err != nil {
		return "", err
	}
	if found := Which("git.exe", runner.Env[pathKey(runner.Env)]); found != "" {
		return found, nil
	}
	return "", b.failure("Git is installed, but git.exe was not found.", "")
}

// cloneEnv returns a copy of env.
func cloneEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	return out
}

// getEnv returns env's value for name, matching the name case-insensitively as Windows does.
func getEnv(env map[string]string, name string) string {
	for k, v := range env {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// setEnv sets name in env, replacing any spelling of it.
func setEnv(env map[string]string, name, value string) {
	for k := range env {
		if strings.EqualFold(k, name) {
			delete(env, k)
		}
	}
	env[name] = value
}
