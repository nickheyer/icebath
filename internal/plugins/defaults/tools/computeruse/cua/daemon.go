package cua

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"gopkg.in/yaml.v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	cuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Bundle ID of CuaDriver.app and Apple Developer team IDs for official releases.
const bundleID = "com.trycua.driver"

var teams = []string{"4YEC26S9KF", "YCK386LBJ7"}

// appPath returns the enclosing CuaDriver.app bundle path for binary, or empty if not inside a bundle.
func appPath(binary string) string {
	head, _, found := strings.Cut(fsx.Resolved(binary), ".app/Contents/MacOS/")
	if !found {
		return ""
	}
	executable := filepath.Join(head+".app", "Contents", "MacOS", "cua-driver")
	if fsx.Executable(executable) {
		return head + ".app"
	}
	return ""
}

// verifyApp verifies that app is a CuaDriver.app bundle signed by an official team, unless unsigned drivers are allowed.
func (d *Driver) verifyApp(ctx context.Context, cfg *config.Config, app string) error {
	codesign, err := exec.LookPath("codesign")
	if err != nil {
		return errors.New("Checking the CuaDriver app signature requires codesign, which was not found.")
	}
	out, err := run(ctx, []string{codesign, "-dv", app}, 15*time.Second, nil, nil)
	if err != nil {
		return fmt.Errorf("Could not verify the CuaDriver app signature: %v.", err)
	}
	if out.code != 0 {
		return fmt.Errorf("The CuaDriver app at %s is not signed, so icebath refused to start it. codesign output: %s", app, strings.TrimSpace(out.stderr))
	}
	fields := map[string]string{}
	lines := strings.Split(out.stderr, "\n")
	for _, line := range slices.Backward(lines) {
		if k, v, ok := strings.Cut(line, "="); ok {
			fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	identifier, team := fields["Identifier"], fields["TeamIdentifier"]
	if identifier != bundleID {
		return fmt.Errorf("The CuaDriver app at %s has bundle ID %q instead of %q, so icebath refused to start it.", app, identifier, bundleID)
	}
	if slices.Contains(teams, team) || (team == "" || team == "not set") && cfg.GetBool(cuconfig.AllowUnsignedDriver) {
		return nil
	}
	return fmt.Errorf("The CuaDriver app at %s is signed by team %q instead of an official team (4YEC26S9KF or YCK386LBJ7), so icebath refused to "+
		"start it. Turn on "+cuconfig.AllowUnsignedDriver+" only for a locally built driver.", app, team)
}

// modeIndependent reports whether a capability manifest is v3 or newer, which applies across all permission modes.
func modeIndependent(path string) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		log.Debug().AnErr("err", err).Msg("could not read capability manifest " + path)
		return false
	}
	var manifest map[string]any
	if err := yaml.Unmarshal([]byte(strings.TrimPrefix(string(raw), "\ufeff")), &manifest); err != nil {
		log.Debug().AnErr("err", err).Msg("could not read capability manifest " + path)
		return false
	}
	version, ok := manifest["version"].(int)
	return ok && version >= 3
}

// daemon manages a private cua-driver serve instance for unrestricted or bounded permission modes.
type daemon struct {
	driver   *Driver
	config   *config.Config
	mode     string
	manifest string
	// Whether the capability manifest applies to this permission mode.
	applies bool
	command string
	args    []string
	proc    *terminal.HostProc
	owns    bool
	running bool
	tail    *tail
	socket  string
}

func newDaemon(d *Driver, cfg *config.Config, mode, manifest string) (*daemon, error) {
	if mode != cuconfig.Unrestricted && mode != cuconfig.Bounded {
		return nil, fmt.Errorf("Private cua-driver daemon requires unrestricted or bounded mode, not %s.", mode)
	}
	manifest = strings.TrimSpace(manifest)
	if manifest == "" && mode == cuconfig.Bounded {
		return nil, errors.New("Bounded access requires a capability manifest file. Set " + cuconfig.CapabilityManifest + " to one.")
	}
	if manifest != "" {
		abs, err := filepath.Abs(fsx.ExpandHome(manifest))
		if err != nil {
			return nil, err
		}
		manifest = abs
		if !fsx.IsFile(manifest) {
			return nil, fmt.Errorf("Capability manifest file %s does not exist. Set %s to a file that exists.", manifest, cuconfig.CapabilityManifest)
		}
	}
	dm := &daemon{driver: d, config: cfg, mode: mode, manifest: manifest, args: []string{"mcp"}, tail: &tail{label: "embedded cua-driver: "}}
	dm.applies = manifest != "" && (mode == cuconfig.Bounded || modeIndependent(manifest))
	if manifest != "" && !dm.applies {
		log.Warn().Msgf("Capability manifest uses v1 or v2, which only applies in bounded mode and will not constrain this %s session. "+
			"Upgrade to v3 to enforce limits when approvals are bypassed.", mode)
	}
	if token := strs.Random(6); windows {
		dm.socket = `\\.\pipe\icebath-cua-` + token
	} else {
		dm.socket = filepath.Join(os.TempDir(), "hc-"+token+".sock")
	}
	return dm, nil
}

// env returns the driver environment configured with the daemon's permission mode.
func (dm *daemon) env() map[string]string {
	env := dm.driver.Env(dm.config)
	env["CUA_DRIVER_PERMISSION_MODE"] = dm.mode
	if dm.mode == cuconfig.Unrestricted {
		env["CUA_DRIVER_DANGEROUSLY_BYPASS_APPROVALS"] = "1"
	}
	return env
}

// serveArgs builds the CLI arguments for cua-driver serve.
func (dm *daemon) serveArgs(ctx context.Context) []string {
	args := []string{"serve", "--embedded", "--socket", dm.socket, "--no-permissions-gate", "--permission-mode", dm.mode}
	if dm.mode == cuconfig.Unrestricted {
		args = append(args, "--dangerously-bypass-approvals")
	}
	if dm.applies {
		args = append(args, "--capability-manifest", dm.manifest, "--approve-capability-manifest")
	}
	return dm.driver.overlaid(ctx, dm.config, args, dm.command)
}

// spawnArgv builds the command line to launch the daemon, using /usr/bin/open on macOS to preserve bundle TCC grants.
func (dm *daemon) spawnArgv(ctx context.Context) ([]string, error) {
	serve := dm.serveArgs(ctx)
	if !darwin {
		return append([]string{dm.command}, serve...), nil
	}
	app := appPath(dm.command)
	if app == "" {
		hint := "Run /programs check cua-driver to reinstall it."
		if dm.driver.Override(dm.config) != "" {
			hint = "Set " + cuconfig.DriverCommand + " to the cua-driver inside a CuaDriver.app, or clear that setting."
		}
		return nil, errors.New("CuaDriver.app is required for private computer-use sessions on macOS. " + hint)
	}
	if err := dm.driver.verifyApp(ctx, dm.config, app); err != nil {
		return nil, err
	}
	return append([]string{"/usr/bin/open", "-n", "-g", "-a", app, "--args"}, serve...), nil
}

// start launches the private daemon and waits up to 15 seconds for its socket to respond.
func (dm *daemon) start(ctx context.Context) error {
	if dm.running {
		return nil
	}
	binary, err := dm.driver.Command(dm.config, "")
	if err != nil {
		return err
	}
	if binary == "" {
		return errors.New(InstallHint)
	}
	dm.command, dm.args = dm.driver.launch(ctx, dm.config, binary)
	env := dm.env()
	argv, err := dm.spawnArgv(ctx)
	if err != nil {
		return err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env, cmd.Stderr, cmd.WaitDelay = proc.Environ(env), dm.tail, time.Second
	if !darwin {
		terminal.NewSession(cmd)
	}
	proc.HideWindow(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	dm.proc, dm.owns = terminal.Watch(cmd), true
	if !darwin {
		dm.proc.Own(dm.driver.host.Supervisor)
	}
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if code, exited := dm.proc.Poll(); exited && (!darwin || code != 0) {
			return dm.failure("The embedded cua-driver exited during startup.", "No output was printed.")
		}
		if probe, err := run(ctx, []string{dm.command, "status", "--socket", dm.socket}, 2*time.Second, env, nil); err == nil && probe.code == 0 {
			dm.running = true
			return nil
		}
	}
	if err := dm.stop(); err != nil {
		return err
	}
	return dm.failure("The embedded cua-driver did not become ready within 15 seconds.", "No output was printed.")
}

// failure formats a startup error with recent stderr lines or fallback.
func (dm *daemon) failure(what, fallback string) error {
	said := fallback
	if lines := dm.tail.last(20); len(lines) > 0 {
		said = "Recent output: " + strings.Join(lines, " / ")
	}
	return errors.New(what + " " + said)
}

// proxy returns the driver command and flags to connect over the daemon's socket.
func (dm *daemon) proxy() (string, []string, error) {
	if !dm.running {
		return "", nil, errors.New("embedded cua-driver daemon is not running")
	}
	return dm.command, append(slices.Clone(dm.args), "--embedded", "--socket", dm.socket), nil
}

// stop shuts down the daemon process group and removes its socket file.
func (dm *daemon) stop() error {
	p, owns := dm.proc, dm.owns
	dm.proc, dm.owns, dm.running = nil, false, false
	if owns {
		run(context.Background(), []string{dm.command, "stop", "--socket", dm.socket}, 3*time.Second, dm.env(), nil)
	}
	if p != nil {
		if _, err := p.Wait(5 * time.Second); err != nil {
			p.KillTree()
		}
		p.Release()
	}
	if !windows {
		os.Remove(dm.socket)
	}
	return nil
}
