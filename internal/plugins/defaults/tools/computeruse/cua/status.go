package cua

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	cuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	computerusev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Permission states by their short names.
const (
	stateGranted   = computerusev1.PermissionState_PERMISSION_STATE_GRANTED
	stateDenied    = computerusev1.PermissionState_PERMISSION_STATE_DENIED
	stateUnknown   = computerusev1.PermissionState_PERMISSION_STATE_UNKNOWN
	stateNotNeeded = computerusev1.PermissionState_PERMISSION_STATE_NOT_NEEDED
)

// System returns the product name for the operating system GOOS names, such as "macOS" for "darwin".
func System(goos string) string {
	switch goos {
	case "darwin":
		return "macOS"
	case "linux":
		return "Linux"
	case "windows":
		return "Windows"
	case "freebsd":
		return "FreeBSD"
	}
	return goos
}

// Sentence writes text as a whole sentence that starts with a capital letter, except that a sentence starting with the program name
// cua-driver keeps it in lower case, the way the program writes its name.
func Sentence(text string) string {
	if strings.HasPrefix(strings.TrimSpace(text), "cua-driver") {
		return strs.Sentence(text)
	}
	return strs.Full(text)
}

// firstLine returns the first non-empty trimmed line of text.
func firstLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			return s
		}
	}
	return ""
}

// tcc maps permission fields to their macOS TCC service names.
var tcc = []struct{ field, service string }{{"accessibility", "Accessibility"}, {"screen_recording", "ScreenCapture"}}

// staleGrantHint returns reset instructions when System Settings grants belong to an older driver signature.
func staleGrantHint(missing ...string) string {
	var resets []string
	for _, f := range missing {
		for _, row := range tcc {
			if row.field == f {
				resets = append(resets, "tccutil reset "+row.service+" "+bundleID)
			}
		}
	}
	if len(resets) == 0 {
		return ""
	}
	return "If System Settings already shows CuaDriver enabled, that grant belongs to an older driver build. Run " +
		strings.Join(resets, " && ") + ", then run /computer grant."
}

// minimum returns the minimum cua-driver version the runtime contract accepts, such as "0.20.0".
func minimum() string {
	return fmt.Sprintf("%d.%d.%d", contractMin[0], contractMin[1], contractMin[2])
}

// versionOf returns the first x.y.z version in what a program printed, or its first line when no version appears.
func versionOf(text string) string {
	text = strings.TrimSpace(text)
	if m := versionRe().FindStringSubmatch(text); m != nil {
		return m[1]
	}
	return firstLine(text)
}

// Status reports the built-in driver on the server's computer: whether the operating system supports it, where its program is, the
// version and runtime contract the program reports, whether its servers answer, its macOS privacy permissions, and whether it is ready.
func (d *Driver) Status(ctx context.Context, cfg *config.Config) (*computerusev1.DriverStatus, error) {
	st := &computerusev1.DriverStatus{Name: cuconfig.Cua, Title: "cua-driver", Builtin: true, Platform: runtime.GOOS,
		Supported: Supported(), Doctor: true, Sandboxed: d.Desktop.InSandbox(cfg)}
	binary, err := d.Command(cfg, "")
	if err != nil {
		return nil, err
	}
	if st.Installed = binary != ""; st.Installed {
		if err := d.program(ctx, cfg, binary, st); err != nil {
			return nil, err
		}
	}
	// A sandboxed desktop brings its own cua-driver, so the profile's sessions need nothing of the program on the server's computer.
	st.Ready = st.Supported && (st.Sandboxed || st.Ready)
	return st, nil
}

// program fills st with what the program at binary reports: where it is and who updates it, its version and runtime contract, whether
// its servers answer, its macOS privacy permissions, and whether it is ready.
func (d *Driver) program(ctx context.Context, cfg *config.Config, binary string, st *computerusev1.DriverStatus) error {
	st.Program, st.Custom = d.Shown(cfg, binary), d.Override(cfg) != ""
	c, err := d.Contract(ctx, cfg, binary)
	if err != nil {
		return err
	}
	st.Contract = &computerusev1.Contract{Met: c.Ready, Version: c.Version, Minimum: minimum(), Reason: c.Reason}
	if st.Version = c.Version; st.Version == "" {
		st.Version = d.version(ctx, cfg, binary)
	}
	// Each socket is asked once, so a service on the default socket shares the answer that running reports.
	answers := map[string]computerusev1.Serving{}
	answer := func(socket string) computerusev1.Serving {
		state, asked := answers[socket]
		if !asked {
			state = d.serving(ctx, cfg, binary, socket)
			answers[socket] = state
		}
		return state
	}
	st.Running, st.Permissions = answer(""), d.permissions(ctx, cfg, binary)
	granted := st.GetPermissions().GetAccessibility() == stateGranted && st.GetPermissions().GetScreenRecording() == stateGranted
	st.Ready = c.Ready && (!darwin || granted)
	if !linux {
		return nil
	}
	for _, u := range units("") {
		if !u.serve {
			continue
		}
		state := answer(u.socket)
		st.Daemons = append(st.Daemons, &computerusev1.Daemon{Unit: u.unit, Kind: u.kind, Path: u.path, Socket: u.socket, State: state})
		st.Ready = st.Ready && state != computerusev1.Serving_SERVING_DOWN
	}
	return nil
}

// serving reports whether a cua-driver server answers on socket, or on the driver's default socket when socket is empty, by asking the
// driver's own status command.
func (d *Driver) serving(ctx context.Context, cfg *config.Config, binary, socket string) computerusev1.Serving {
	args := []string{"status"}
	if socket != "" {
		args = append(args, "--socket", socket)
	}
	out, err := d.run(ctx, cfg, binary, 3*time.Second, args...)
	switch {
	case err != nil:
		return computerusev1.Serving_SERVING_UNKNOWN
	case out.code == 0:
		return computerusev1.Serving_SERVING_UP
	case strings.Contains(strings.ToLower(out.stdout+"\n"+out.stderr), "not running"):
		return computerusev1.Serving_SERVING_DOWN
	}
	return computerusev1.Serving_SERVING_UNKNOWN
}

// version returns the version the program at binary prints, or empty when the command fails.
func (d *Driver) version(ctx context.Context, cfg *config.Config, binary string) string {
	out, err := d.run(ctx, cfg, binary, 5*time.Second, "--version")
	if err != nil || out.code != 0 {
		return ""
	}
	return versionOf(out.stdout + out.stderr)
}

// Permissions reports whether CuaDriver has the macOS Accessibility and Screen Recording permissions, from the driver's own permission
// status, and asks for nothing. Linux and Windows have neither permission.
func (d *Driver) Permissions(ctx context.Context, cfg *config.Config) (*computerusev1.DriverPermissions, error) {
	binary, err := d.Command(cfg, "")
	if err != nil {
		return nil, err
	}
	return d.permissions(ctx, cfg, binary), nil
}

// permissions reads the permission status the program at binary reports, where binary is empty when the driver is not installed.
func (d *Driver) permissions(ctx context.Context, cfg *config.Config, binary string) *computerusev1.DriverPermissions {
	p := &computerusev1.DriverPermissions{Driver: cuconfig.Cua}
	if !darwin {
		p.Accessibility, p.ScreenRecording, p.Capture = stateNotNeeded, stateNotNeeded, stateNotNeeded
		return p
	}
	p.App, p.Accessibility, p.ScreenRecording, p.Capture = bundleID, stateUnknown, stateUnknown, stateUnknown
	if binary == "" {
		p.Problem, p.Fixes = "cua-driver is not installed.", []string{"Install it with /programs install cua-driver."}
		return p
	}
	out, err := d.run(ctx, cfg, binary, 10*time.Second, "permissions", "status", "--json")
	if _, timedOut := errors.AsType[*timeoutError](err); timedOut {
		p.Problem = "cua-driver ran out of time reporting its permissions."
		return p
	}
	if err != nil {
		p.Problem = "Could not read the permissions from cua-driver. " + strs.Full(err.Error())
		return p
	}
	status := object(out.stdout)
	if status == nil {
		p.Problem = "cua-driver did not report its permissions."
		if said := strs.Last(out.stderr); said != "" {
			p.Problem += " It said: " + strs.Full(said)
		}
		return p
	}
	readGrants(p, status)
	return p
}

// readGrants takes the permission states and their source from the driver's permission status, and the steps that get each missing
// permission.
func readGrants(p *computerusev1.DriverPermissions, status map[string]any) {
	p.Accessibility, p.ScreenRecording = stateOf(status["accessibility"]), stateOf(status["screen_recording"])
	p.Capture, p.Source = stateOf(status["screen_recording_capturable"]), nil
	if source, ok := status["source"].(map[string]any); ok {
		p.Source = map[string]string{}
		for key, value := range source {
			if value != nil {
				p.Source[key] = word(value)
			}
		}
	}
	p.Fixes = grantFixes(p)
}

// stateOf returns the state of a permission the driver reported as true or false, or unknown when it reported nothing.
func stateOf(v any) computerusev1.PermissionState {
	granted, ok := v.(bool)
	switch {
	case !ok:
		return stateUnknown
	case granted:
		return stateGranted
	}
	return stateDenied
}

// grantFixes returns the steps that get the driver each permission p lacks.
func grantFixes(p *computerusev1.DriverPermissions) []string {
	var missing []string
	if p.GetAccessibility() == stateDenied {
		missing = append(missing, "accessibility")
	}
	if p.GetScreenRecording() == stateDenied {
		missing = append(missing, "screen_recording")
	}
	var fixes []string
	if len(missing) > 0 {
		fixes = append(fixes, "Ask macOS for the missing permissions with /computer grant.")
		if hint := staleGrantHint(missing...); hint != "" {
			fixes = append(fixes, hint)
		}
	}
	if p.GetScreenRecording() == stateGranted && p.GetCapture() == stateDenied {
		fixes = append(fixes, "Restart CuaDriver, or grant Screen Recording again in System Settings.")
	}
	return fixes
}

// Grant asks macOS for each Accessibility and Screen Recording permission CuaDriver lacks, through the driver's own grant command, which
// makes macOS show its prompt on the server's computer. It then reports the permissions the driver has once the command ends. Linux
// and Windows have neither permission, so nothing is asked there.
func (d *Driver) Grant(ctx context.Context, cfg *config.Config) (*computerusev1.DriverPermissions, error) {
	binary, err := d.Command(cfg, "")
	if err != nil {
		return nil, err
	}
	if !darwin || binary == "" {
		return d.permissions(ctx, cfg, binary), nil
	}
	said := &tail{}
	cmd := exec.CommandContext(ctx, binary, "permissions", "grant")
	cmd.Env, cmd.Stdout, cmd.Stderr = proc.Environ(d.Env(cfg)), said, said
	ran := cmd.Run()
	// A tail keeps a line back until its line break comes, and the driver's last line may have none.
	fmt.Fprintln(said)
	p := d.permissions(ctx, cfg, binary)
	if ran == nil || p.GetProblem() != "" {
		return p, nil
	}
	exit, exited := errors.AsType[*exec.ExitError](ran)
	switch {
	case !exited:
		p.Problem = "Could not run cua-driver to ask for the permissions. " + strs.Full(ran.Error())
	case p.GetAccessibility() != stateGranted || p.GetScreenRecording() != stateGranted:
		p.Problem = fmt.Sprintf("cua-driver ended the request with exit code %d.", proc.ExitCode(exit.ProcessState))
		if lines := said.last(3); len(lines) > 0 {
			p.Problem += " It said: " + strs.Full(strings.Join(lines, " / "))
		}
	}
	return p, nil
}
