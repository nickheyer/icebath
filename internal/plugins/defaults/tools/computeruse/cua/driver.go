// Package cua manages cua-driver discovery, contract verification, installation setup, and MCP sessions.
package cua

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	cuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	cupackages "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	darwin  = runtime.GOOS == "darwin"
	windows = runtime.GOOS == "windows"
	linux   = runtime.GOOS == "linux"
)

// Env var enabling direct Wayland support in cua-driver.
const waylandVar = "CUA_DRIVER_RS_ENABLE_WAYLAND"

// Supported reports whether cua-driver supports the current OS.
func Supported() bool { return darwin || windows || linux }

// Driver locates, verifies, and launches cua-driver for a profile.
type Driver struct {
	host     *terminal.Terminal
	packages *packages.Packages
	// Per-profile desktop target, which may run inside a sandboxed environment.
	Desktop *botdesktop.Desktop

	mu sync.Mutex
	// Cached contract verification result, keyed by binary path and mtime/size fingerprint for 30s.
	checked struct {
		fingerprint string
		at          time.Time
		contract    Contract
	}
	// Cached --no-overlay flag support for the last queried binary.
	overlay struct {
		command string
		known   bool
		takes   bool
	}
}

// New creates a Driver for host, package manager pm, and desktop.
func New(host *terminal.Terminal, pm *packages.Packages, desktop *botdesktop.Desktop) *Driver {
	return &Driver{host: host, packages: pm, Desktop: desktop}
}

// Terminal returns the terminal host whose environments the driver runs through.
func (d *Driver) Terminal() *terminal.Terminal { return d.host }

// Override returns the profile's custom driver binary path, or empty to use the managed driver.
func (d *Driver) Override(cfg *config.Config) string {
	return cfg.GetPath(cuconfig.DriverCommand)
}

// Shown returns the display path for binary, preserving unexpanded env var references from settings.
func (d *Driver) Shown(cfg *config.Config, binary string) string {
	written, ok := cfg.Written(cuconfig.DriverCommand).(string)
	if !ok || !config.Referencing(written) || d.Override(cfg) == "" {
		return binary
	}
	if found, err := d.Command(cfg, ""); err != nil || found != binary {
		return binary
	}
	return strings.TrimSpace(written)
}

// Command resolves the driver executable path from given, the profile override, or the managed package without installing.
func (d *Driver) Command(cfg *config.Config, given string) (string, error) {
	configured := cmp.Or(strings.TrimSpace(given), d.Override(cfg))
	if configured != "" {
		env := d.host.ChildEnv(cfg, nil)
		key, _ := terminal.PathKey(env)
		return packages.Which(fsx.ExpandHome(configured), env[key]), nil
	}
	installed, err := d.packages.Installed(cupackages.CuaDriver, false)
	if err != nil || installed == nil {
		return "", err
	}
	return installed.Binary, nil
}

func separators() string {
	if windows {
		return `\/`
	}
	return "/"
}

// Installed reports whether a driver binary is available for the profile.
func (d *Driver) Installed(cfg *config.Config) (bool, error) {
	binary, err := d.Command(cfg, "")
	return binary != "", err
}

// InstallHint instructs the user how to install a missing cua-driver.
const InstallHint = "cua-driver is not installed. Install it with /programs install cua-driver."

// Env builds the child process environment for cua-driver, including display, telemetry, and Wayland flags.
func (d *Driver) Env(cfg *config.Config) map[string]string {
	env := d.Desktop.Env(context.Background(), cfg, d.host.ChildEnv(cfg, telemetry(cfg)))
	if linux && env["WAYLAND_DISPLAY"] != "" && cfg.GetBool(cuconfig.NativeWayland) {
		env[waylandVar] = "1"
	}
	return env
}

// telemetry returns environment variables disabling update checks and configuring telemetry per profile.
func telemetry(cfg *config.Config) map[string]string {
	vars := map[string]string{cupackages.UpdateCheck: "false"}
	if cfg.GetBool(cuconfig.Telemetry) {
		maps.Copy(vars, map[string]string{"CUA_DRIVER_RS_TELEMETRY_ENABLED": "true", "CUA_TELEMETRY_ENABLED": "true", "CUA_TELEMETRY": "", "DO_NOT_TRACK": ""})
	} else {
		maps.Copy(vars, cupackages.TelemetryOff())
	}
	return vars
}

// Sandboxed returns the host command and environment to launch cua-driver inside the desktop sandbox, or nil if running on host.
func (d *Driver) Sandboxed(ctx context.Context, cfg *config.Config) ([]string, map[string]string, error) {
	return d.Desktop.Command(ctx, cfg, []string{"cua-driver", "mcp", "--no-overlay"}, telemetry(cfg), "host cua-driver", true)
}

// Linux reports whether the driver targets a Linux environment (host or sandboxed).
func (d *Driver) Linux(cfg *config.Config) bool {
	return linux || d.Desktop.InSandbox(cfg)
}

// Display returns the DISPLAY value for the profile's current environment.
func (d *Driver) Display(cfg *config.Config) string {
	return d.Env(cfg)["DISPLAY"]
}

// completed stores the exit code and normalized stdout/stderr from a short command execution.
type completed struct {
	code           int
	stdout, stderr string
}

// spawnError wraps an error starting a subprocess.
type spawnError struct{ err error }

func (e *spawnError) Error() string { return e.err.Error() }
func (e *spawnError) Unwrap() error { return e.err }

// timeoutError indicates a subprocess exceeded its execution deadline.
type timeoutError struct {
	argv    []string
	timeout time.Duration
}

func (e *timeoutError) Error() string {
	return fmt.Sprintf("Command '%s' timed out after %g seconds", strings.Join(e.argv, " "), e.timeout.Seconds())
}

func textOf(b []byte) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.ToValidUTF8(string(b), "�"), "\r\n", "\n"), "\r", "\n")
}

// run executes argv with a timeout and captures normalized output; a nil env uses the base machine environment.
func run(ctx context.Context, argv []string, timeout time.Duration, env map[string]string, stdin io.Reader) (*completed, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.WaitDelay = time.Second
	if env == nil {
		env = proc.Machine()
	}
	cmd.Env = proc.Environ(env)
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	proc.HideWindow(cmd)
	if err := cmd.Start(); err != nil {
		return nil, &spawnError{err}
	}
	err := cmd.Wait()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, &timeoutError{argv: argv, timeout: timeout}
	}
	code := 0
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		code = proc.ExitCode(exit.ProcessState)
	} else if err != nil {
		return nil, &spawnError{err}
	}
	return &completed{code: code, stdout: textOf(stdout.Bytes()), stderr: textOf(stderr.Bytes())}, nil
}

// run invokes the driver binary with the profile's driver environment.
func (d *Driver) run(ctx context.Context, cfg *config.Config, binary string, timeout time.Duration, args ...string) (*completed, error) {
	return run(ctx, append([]string{binary}, args...), timeout, d.Env(cfg), nil)
}

// object runs a driver subcommand and parses its stdout as a JSON object, returning nil on error.
func (d *Driver) object(ctx context.Context, cfg *config.Config, binary string, timeout time.Duration, args ...string) map[string]any {
	out, err := d.run(ctx, cfg, binary, timeout, args...)
	if err != nil || out.code != 0 {
		return nil
	}
	return object(out.stdout)
}

func object(text string) map[string]any {
	var obj map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(text)), &obj) != nil {
		return nil
	}
	return obj
}

// Minimum cua-driver version and required subcommand flags.
var (
	contractMin  = [3]int{0, 20, 0}
	contractArgs = []struct {
		verb  string
		flags []string
	}{
		{"mcp", []string{"--socket", "--grant"}},
		{"serve", []string{"--socket", "--permission-mode", "--capability-manifest", "--approve-capability-manifest", "--embedded"}},
		{"stop", []string{"--socket"}},
	}
	// semver takes the major, minor and patch numbers of a version with an optional leading v and any suffix.
	semver = lazyRegexp(`^v?([0-9]+)\.([0-9]+)\.([0-9]+)(?:[-+].*)?$`)
)

// Contract reports whether a cua-driver binary satisfies icebath's version and CLI flag requirements.
type Contract struct {
	Ready   bool
	Binary  string
	Version string
	Reason  string
}

// launchArgs extracts string CLI arguments from manifest mcp_invocation.
func launchArgs(invocation any) ([]string, bool) {
	inv, ok := invocation.(map[string]any)
	if !ok {
		return nil, false
	}
	list, ok := inv["args"].([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, a := range list {
		s, ok := a.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// manifestReason validates a driver manifest against minimum version and required flags, returning "" if valid.
func manifestReason(manifest map[string]any) string {
	if manifest == nil {
		return "missing manifest output"
	}
	version, _ := manifest["binary_version"].(string)
	m := semver().FindStringSubmatch(strings.TrimSpace(version))
	if m == nil {
		return "missing binary_version in manifest"
	}
	for i := range 3 {
		n, _ := strconv.Atoi(m[i+1])
		if n != contractMin[i] {
			if n < contractMin[i] {
				return "requires cua-driver " + minimum() + " or newer"
			}
			break
		}
	}
	if args, ok := launchArgs(manifest["mcp_invocation"]); !ok || len(args) == 0 {
		return "missing mcp_invocation args in manifest"
	}
	advertised := map[string]map[string]bool{}
	subcommands, _ := manifest["subcommands"].([]any)
	for _, raw := range subcommands {
		sub, _ := raw.(map[string]any)
		name, ok := sub["name"].(string)
		if !ok {
			continue
		}
		flags := map[string]bool{}
		args, _ := sub["args"].([]any)
		for _, a := range args {
			if arg, ok := a.(map[string]any); ok {
				if n, ok := arg["name"].(string); ok {
					flags[n] = true
				}
			}
		}
		advertised[name] = flags
	}
	var missing []string
	for _, need := range contractArgs {
		for _, flag := range slices.Sorted(slices.Values(need.flags)) {
			if !advertised[need.verb][flag] {
				missing = append(missing, need.verb+" "+flag)
			}
		}
	}
	if len(missing) > 0 {
		return "missing required CLI options: " + strings.Join(missing, ", ")
	}
	return ""
}

// check runs cua-driver manifest and validates the result against the runtime contract.
func (d *Driver) check(ctx context.Context, cfg *config.Config, binary string) Contract {
	c := Contract{Binary: binary, Reason: "driver is not installed"}
	if binary == "" {
		return c
	}
	timeout := 5 * time.Second
	if windows {
		timeout = 15 * time.Second
	}
	out, err := d.run(ctx, cfg, binary, timeout, "manifest")
	switch {
	case err != nil:
		c.Reason = "failed to query manifest: " + err.Error()
		return c
	case out.code != 0:
		lines := strings.Split(strings.TrimSpace(cmp.Or(out.stderr, out.stdout, "manifest command failed")), "\n")
		c.Reason = lines[len(lines)-1]
		return c
	}
	manifest := object(out.stdout)
	c.Reason = manifestReason(manifest)
	if version, ok := manifest["binary_version"].(string); ok {
		c.Version = strings.TrimSpace(version)
	}
	c.Ready = c.Reason == ""
	return c
}

// Contract checks and caches the driver's runtime contract for 30s while the binary file remains unchanged.
func (d *Driver) Contract(ctx context.Context, cfg *config.Config, binary string) (Contract, error) {
	if binary == "" {
		var err error
		if binary, err = d.Command(cfg, ""); err != nil {
			return Contract{}, err
		}
	}
	// Skip caching until fsx.Settled reports the binary mtime is stable so in-place writes are not missed.
	version, settled := fsx.Settled(binary)
	if binary == "" || version == "" || !settled {
		return d.check(ctx, cfg, binary), nil
	}
	fingerprint := binary + "\x00" + version
	d.mu.Lock()
	if d.checked.fingerprint == fingerprint && time.Since(d.checked.at) < 30*time.Second {
		c := d.checked.contract
		d.mu.Unlock()
		return c, nil
	}
	d.mu.Unlock()
	c := d.check(ctx, cfg, binary)
	d.mu.Lock()
	d.checked.fingerprint, d.checked.at, d.checked.contract = fingerprint, time.Now(), c
	d.mu.Unlock()
	return c, nil
}

// forget invalidates the cached contract check.
func (d *Driver) forget() {
	d.mu.Lock()
	d.checked.fingerprint = ""
	d.mu.Unlock()
}

// Printer forwards post-install setup messages and warnings to a package Reporter.
type Printer struct {
	r packages.Reporter
}

func (p Printer) Info(text string)    { p.r.Line(text, packages.ToneDetail) }
func (p Printer) Warning(text string) { p.r.Line(text, packages.ToneWarn) }

// fail logs a warning and returns false.
func (p Printer) fail(message string) bool {
	p.Warning(message)
	return false
}

// tail logs non-empty lines from stderr (or stdout if stderr is empty).
func (p Printer) tail(out *completed) {
	for _, line := range strings.Split(strings.TrimSpace(cmp.Or(out.stderr, out.stdout)), "\n") {
		if line != "" {
			p.Info(line)
		}
	}
}

// Settle verifies the installed driver contract and completes platform setup (Windows logon task or macOS Launch Services registration).
func (d *Driver) Settle(ctx context.Context, cfg *config.Config, binary string, r packages.Reporter) error {
	p := Printer{r: r}
	d.forget()
	c, err := d.Contract(ctx, cfg, binary)
	if err != nil {
		return err
	}
	if !c.Ready {
		return errors.New("cua-driver is not ready yet: " + cmp.Or(c.Reason, "missing required capabilities") + ". Run /computer health for details.")
	}
	if windows && !d.repairAutostart(ctx, cfg, p, binary) {
		return errors.New("cua-driver is installed, but Windows sign-in autostart setup failed.")
	}
	if darwin {
		app := appPath(binary)
		if app == "" {
			return errors.New("Computer use on macOS requires the signed CuaDriver.app bundle, which was not found.")
		}
		if err := d.verifyApp(ctx, cfg, app); err != nil {
			return errors.New("Could not register CuaDriver.app with macOS Launch Services. " + strs.Full(err.Error()))
		}
		out, err := run(ctx, []string{lsregister, "-f", app}, 15*time.Second, nil, nil)
		if err != nil {
			return errors.New("Could not register CuaDriver.app with macOS Launch Services. " + strs.Full(err.Error()))
		}
		if out.code != 0 {
			p.tail(out)
			return errors.New("Could not register CuaDriver.app with macOS Launch Services. See output above for details.")
		}
	}
	platformNotes(p)
	return nil
}

const lsregister = "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"

// platformNotes prints platform-specific guidance after installation.
func platformNotes(p Printer) {
	switch {
	case windows:
		p.Info("cua-driver may start a helper program, cua-driver-uia.exe. Windows SmartScreen may ask about it the first time it runs.")
	case linux:
		p.Warning("Computer use on Linux is new and may not always work.")
	default:
		p.Warning("Grant Accessibility and Screen Recording permissions in System Settings > Privacy & Security if not already enabled.")
	}
}

// noOverlay reports whether the driver cursor overlay should be disabled via config or platform defaults.
func (d *Driver) noOverlay(cfg *config.Config) bool {
	if hide, set := overlayChoice(cfg); set {
		return hide
	}
	if !linux {
		return darwin
	}
	env := d.Env(cfg)
	return wsl() || env["DISPLAY"] == "" || env["XDG_SESSION_TYPE"] != "wayland" && env["WAYLAND_DISPLAY"] == ""
}

// overlayChoice returns whether the Overlay setting explicitly hides the cursor overlay, and false for set when it is automatic.
func overlayChoice(cfg *config.Config) (hide, set bool) {
	switch strings.ToLower(strings.TrimSpace(cfg.GetString(cuconfig.NoOverlay))) {
	case cuconfig.OverlayOff, "yes", "on", "1":
		return true, true
	case cuconfig.OverlayOn, "no", "off", "0":
		return false, true
	}
	return false, false
}

// wsl reports whether the current process is running inside Windows Subsystem for Linux.
func wsl() bool {
	if !linux {
		return false
	}
	if os.Getenv("WSL_DISTRO_NAME") != "" || os.Getenv("WSL_INTEROP") != "" {
		return true
	}
	version, err := os.ReadFile("/proc/version")
	return err == nil && strings.Contains(strings.ToLower(string(version)), "microsoft")
}

// takesNoOverlay checks and caches whether binary accepts the --no-overlay flag.
func (d *Driver) takesNoOverlay(ctx context.Context, cfg *config.Config, binary string) bool {
	d.mu.Lock()
	if d.overlay.known && d.overlay.command == binary {
		takes := d.overlay.takes
		d.mu.Unlock()
		return takes
	}
	d.mu.Unlock()
	takes := false
	if out, err := d.run(ctx, cfg, binary, 3*time.Second, "--help"); err == nil {
		takes = strings.Contains(out.stdout+out.stderr, "--no-overlay")
	}
	d.mu.Lock()
	d.overlay.command, d.overlay.known, d.overlay.takes = binary, true, takes
	d.mu.Unlock()
	return takes
}

// overlaid appends --no-overlay to args when configured and supported by binary.
func (d *Driver) overlaid(ctx context.Context, cfg *config.Config, args []string, binary string) []string {
	out := slices.Clone(args)
	if d.noOverlay(cfg) && d.takesNoOverlay(ctx, cfg, binary) {
		out = append(out, "--no-overlay")
	}
	return out
}

// windowsAbsolute matches the drive letter, colon and separator that start an absolute Windows path.
var windowsAbsolute = lazyRegexp(`^[A-Za-z]:[\\/]`)

// wslPath translates a Windows drive path to a /mnt/<drive>/... path under WSL.
func wslPath(path string) string {
	if !windowsAbsolute().MatchString(path) || !wsl() {
		return path
	}
	parts := []string{"/mnt", strings.ToLower(path[:1])}
	for _, p := range strings.FieldsFunc(path[2:], func(r rune) bool { return r == '\\' || r == '/' }) {
		if p != "." {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "/")
}

// launch returns the command and arguments to start the driver's stdio MCP server from its manifest or fallback.
func (d *Driver) launch(ctx context.Context, cfg *config.Config, binary string) (string, []string) {
	manifest := d.object(ctx, cfg, binary, 6*time.Second, "manifest")
	args, ok := launchArgs(manifest["mcp_invocation"])
	command := ""
	if ok {
		inv, _ := manifest["mcp_invocation"].(map[string]any)
		if c, isText := inv["command"].(string); isText {
			command = wslPath(c)
		}
	} else {
		args = []string{"mcp"}
	}
	if command == "" || !strings.ContainsAny(command, separators()) {
		command = binary
	}
	return command, d.overlaid(ctx, cfg, args, command)
}
