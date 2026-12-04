// cua-driver, the program computer use drives the desktop through: where it is, whether it keeps the contract icebath needs, what readies it
// once it installs and the sessions of it a backend holds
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
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	cuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	cupackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	darwin  = runtime.GOOS == "darwin"
	windows = runtime.GOOS == "windows"
	linux   = runtime.GOOS == "linux"
)

// Variable opting the driver into Wayland directly
const waylandVar = "CUA_DRIVER_RS_ENABLE_WAYLAND"

// Platforms the driver runs on
func Supported() bool { return darwin || windows || linux }

// The driver of this machine, as each profile picks it: the managed driver is one per machine, and a profile may name its own program
type Driver struct {
	host     *terminal.Terminal
	packages *packages.Packages
	// Each profile's own screen, which the driver acts on while it runs, from inside the terminal backend's sandbox when it lives there
	Desktop *botdesktop.Desktop

	mu sync.Mutex
	// Contract of the binary last checked, by its path, change time and size, for thirty seconds
	checked struct {
		fingerprint string
		at          time.Time
		contract    Contract
	}
	// Whether the driver last asked takes --no-overlay
	overlay struct {
		command string
		known   bool
		takes   bool
	}
}

// The driver, which the package manager readies with Settle each time a user installs it
func New(host *terminal.Terminal, pm *packages.Packages, desktop *botdesktop.Desktop) *Driver {
	return &Driver{host: host, packages: pm, Desktop: desktop}
}

// Program the profile names in place of the managed driver, empty for none
func (d *Driver) Override(cfg *config.Config) string {
	return cfg.GetPath(cuconfig.DriverCommand)
}

// Binary of the driver as a user is told it: the profile's override as the settings write it when they name a variable in it and the
// binary is the one it names, so nothing told shows the variable's value. The binary itself else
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

// Binary of the profile's driver: the program given or the profile's override, found on the search path of the driver's environment when
// it is a bare name, otherwise the managed one. Empty when there is none, never installing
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

// Whether a driver is there to run for the profile, its override or the managed one
func (d *Driver) Installed(cfg *config.Config) (bool, error) {
	binary, err := d.Command(cfg, "")
	return binary != "", err
}

// Guidance for a missing driver
const InstallHint = "cua-driver is not installed. Install it in /programs."

// Variables of the driver's children: this machine's child environment for the profile with the display of its Bot Desktop while it runs,
// the driver's telemetry off unless the profile allows it, no update check of its own, and Wayland directly when asked for on a Wayland
// session
func (d *Driver) Env(cfg *config.Config) map[string]string {
	env := d.Desktop.Env(context.Background(), cfg, d.host.ChildEnv(cfg, telemetry(cfg)))
	if linux && env["WAYLAND_DISPLAY"] != "" && cfg.GetBool(cuconfig.NativeWayland) {
		env[waylandVar] = "1"
	}
	return env
}

// Variables keeping the driver's telemetry off unless the profile allows it, and its own update check off
func telemetry(cfg *config.Config) map[string]string {
	vars := map[string]string{cupackages.UpdateCheck: "false"}
	if cfg.GetBool(cuconfig.Telemetry) {
		maps.Copy(vars, map[string]string{"CUA_DRIVER_RS_TELEMETRY_ENABLED": "true", "CUA_TELEMETRY_ENABLED": "true", "CUA_TELEMETRY": "", "DO_NOT_TRACK": ""})
	} else {
		maps.Copy(vars, cupackages.TelemetryOff)
	}
	return vars
}

// Command of this machine that runs the driver's MCP server on the profile's screen inside the terminal backend's sandbox, the screen
// started first, and the variables of this machine it runs with, those of the profile the sandbox's client reads. nil for a screen on
// this machine
func (d *Driver) Sandboxed(ctx context.Context, cfg *config.Config) ([]string, map[string]string, error) {
	return d.Desktop.Command(ctx, cfg, []string{"cua-driver", "mcp", "--no-overlay"}, telemetry(cfg), "host cua-driver", true)
}

// Whether the driver acts on Linux: on this machine, or always inside the terminal backend's sandbox
func (d *Driver) Linux(cfg *config.Config) bool {
	return linux || d.Desktop.InSandbox(cfg)
}

// Display a driver started now acts on, which a kept backend must still match
func (d *Driver) Display(cfg *config.Config) string {
	return d.Env(cfg)["DISPLAY"]
}

// How a short run of a program ended, its output as text with every line ending a newline
type completed struct {
	code           int
	stdout, stderr string
}

// A program that could not be started at all
type spawnError struct{ err error }

func (e *spawnError) Error() string { return e.err.Error() }
func (e *spawnError) Unwrap() error { return e.err }

// A program killed at its deadline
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

// Runs a short probe with its output captured, killed at the deadline, the negated signal number for one a signal ended. env nil runs a
// program of this machine that acts for no profile with the variables of the machine alone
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

// Runs one verb of the driver with the profile's driver environment
func (d *Driver) run(ctx context.Context, cfg *config.Config, binary string, timeout time.Duration, args ...string) (*completed, error) {
	return run(ctx, append([]string{binary}, args...), timeout, d.Env(cfg), nil)
}

// Object a verb printed as JSON, nil when it failed, printed nothing or no object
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

// What a driver must be to work with icebath: 0.20 or newer, with these flags on these verbs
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
	semver = regexp.MustCompile(`^v?([0-9]+)\.([0-9]+)\.([0-9]+)(?:[-+].*)?$`)
)

// Whether the driver keeps the contract, and why not
type Contract struct {
	Ready   bool
	Binary  string
	Version string
	Reason  string
}

// Arguments of a manifest's MCP launch when every one is text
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

// Why a manifest breaks the contract, empty when it keeps it
func manifestReason(manifest map[string]any) string {
	if manifest == nil {
		return "it did not say what it can do"
	}
	version, _ := manifest["binary_version"].(string)
	m := semver.FindStringSubmatch(strings.TrimSpace(version))
	if m == nil {
		return "it did not report its version"
	}
	for i := range 3 {
		n, _ := strconv.Atoi(m[i+1])
		if n != contractMin[i] {
			if n < contractMin[i] {
				return "computer use needs cua-driver 0.20.0 or newer"
			}
			break
		}
	}
	if args, ok := launchArgs(manifest["mcp_invocation"]); !ok || len(args) == 0 {
		return "it did not say how to start it"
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
		return "it lacks options icebath needs: " + strings.Join(missing, ", ")
	}
	return ""
}

// Reads the driver's manifest and checks it against the contract
func (d *Driver) check(ctx context.Context, cfg *config.Config, binary string) Contract {
	c := Contract{Binary: binary, Reason: "it is not installed"}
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
		c.Reason = "it did not answer when asked what it can do: " + err.Error()
		return c
	case out.code != 0:
		lines := strings.Split(strings.TrimSpace(cmp.Or(out.stderr, out.stdout, "it failed when asked what it can do")), "\n")
		c.Reason = strs.Head(lines[len(lines)-1], 200)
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

// Contract of the binary, the selected one when empty, kept thirty seconds while the binary stays the same file
func (d *Driver) Contract(ctx context.Context, cfg *config.Config, binary string) (Contract, error) {
	if binary == "" {
		var err error
		if binary, err = d.Command(cfg, ""); err != nil {
			return Contract{}, err
		}
	}
	// A binary that changed too lately for its version to tell a later write in place (fsx.Settled) is checked each time until it settles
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

// Forgets the contract last checked, before an install reads the binary again
func (d *Driver) forget() {
	d.mu.Lock()
	d.checked.fingerprint = ""
	d.mu.Unlock()
}

// Where readying the driver tells the user what it does: notes and warnings, as lines of the install in their tones
type Printer struct {
	r packages.Reporter
}

func (p Printer) Info(text string)    { p.r.Line(text, packages.ToneDim) }
func (p Printer) Warning(text string) { p.r.Line(text, packages.ToneWarn) }

// Prints the warning, answering false as a failed step does
func (p Printer) fail(message string) bool {
	p.Warning(message)
	return false
}

// Last three lines of what a run printed on stderr, otherwise stdout, each cut at 200 characters
func (p Printer) tail(out *completed) {
	lines := strings.Split(strings.TrimSpace(cmp.Or(out.stderr, out.stdout)), "\n")
	for _, line := range lines[max(0, len(lines)-3):] {
		if line != "" {
			p.Info(strs.Head(line, 200))
		}
	}
}

// Readies the driver a user installed for this computer: it must keep the contract icebath needs, then gets what its platform needs, the
// logon task on Windows and the signed app registered with Launch Services on macOS. A failure says what is left to do
func (d *Driver) Settle(ctx context.Context, cfg *config.Config, binary string, r packages.Reporter) error {
	p := Printer{r: r}
	d.forget()
	c, err := d.Contract(ctx, cfg, binary)
	if err != nil {
		return err
	}
	if !c.Ready {
		return errors.New("cua-driver cannot be used yet: " + cmp.Or(c.Reason, "it does not offer everything icebath needs") + ". See why with Health in /computer.")
	}
	if windows && !d.repairAutostart(ctx, cfg, p, binary) {
		return errors.New("cua-driver works, but it could not be set up to start when you sign in to Windows.")
	}
	if darwin {
		app := appPath(binary)
		if app == "" {
			return errors.New("Computer use on macOS needs the signed CuaDriver app, and this cua-driver is not signed.")
		}
		if err := d.verifyApp(ctx, cfg, app); err != nil {
			return errors.New("The CuaDriver app could not be registered with macOS. " + strs.Full(err.Error()))
		}
		out, err := run(ctx, []string{lsregister, "-f", app}, 15*time.Second, nil, nil)
		if err != nil {
			return errors.New("The CuaDriver app could not be registered with macOS. " + strs.Full(err.Error()))
		}
		if out.code != 0 {
			p.tail(out)
			return errors.New("The CuaDriver app could not be registered with macOS. The lines above say why.")
		}
	}
	platformNotes(p)
	return nil
}

const lsregister = "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"

// What a ready install says of its platform
func platformNotes(p Printer) {
	switch {
	case windows:
		p.Info("cua-driver may start a helper program, cua-driver-uia.exe. Windows SmartScreen may ask about it the first time it runs.")
	case linux:
		p.Warning("Computer use on Linux is new and may not always work.")
	default:
		p.Warning("Grant computer use its macOS permissions if you have not yet: Accessibility and Screen Recording, in System Settings › " +
			"Privacy & Security.")
	}
}

// Whether the driver's cursor overlay is hidden: the profile's choice, otherwise on macOS, and on Linux without a Wayland session on the
// display the driver acts on
func (d *Driver) noOverlay(cfg *config.Config) bool {
	switch strings.ToLower(strings.TrimSpace(cfg.GetString(cuconfig.NoOverlay))) {
	case cuconfig.OverlayOff, "yes", "on", "1":
		return true
	case cuconfig.OverlayOn, "no", "off", "0":
		return false
	}
	if !linux {
		return darwin
	}
	env := d.Env(cfg)
	return wsl() || env["DISPLAY"] == "" || env["XDG_SESSION_TYPE"] != "wayland" && env["WAYLAND_DISPLAY"] == ""
}

// Whether this Linux runs under Windows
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

// Whether the driver's help names --no-overlay, asked once for the driver last asked about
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

// Arguments with --no-overlay after them when the profile hides the overlay and the driver takes the flag
func (d *Driver) overlaid(ctx context.Context, cfg *config.Config, args []string, binary string) []string {
	out := slices.Clone(args)
	if d.noOverlay(cfg) && d.takesNoOverlay(ctx, cfg, binary) {
		out = append(out, "--no-overlay")
	}
	return out
}

var windowsAbsolute = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

// Path of a Windows program under WSL's drive mounts, any other path as it is
func wslPath(path string) string {
	if !windowsAbsolute.MatchString(path) || !wsl() {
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

// Command and arguments starting the driver's stdio MCP server as its manifest says, the mcp verb of the binary when it says nothing usable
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
