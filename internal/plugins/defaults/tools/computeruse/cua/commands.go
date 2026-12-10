package cua

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	cuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Unknown returns an error if computer_use.backend specifies an unsupported provider, or nil when using the built-in driver.
func Unknown(cfg *config.Config) error {
	name := strings.TrimSpace(cfg.GetString(cuconfig.Backend))
	if name == "" || name == cuconfig.Cua {
		return nil
	}
	return fmt.Errorf("Computer use driver %q is not supported. Select cua-driver as the computer use driver.",
		name)
}

// Probe represents a single check from cua-driver doctor.
type Probe struct {
	Label   string `json:"label"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

// Status describes computer use readiness, installation state, and platform permissions.
type Status struct {
	Platform                  string  `json:"platform"`
	PlatformSupported         bool    `json:"platform_supported"`
	Installed                 bool    `json:"installed"`
	Version                   *string `json:"version"`
	Ready                     *bool   `json:"ready"`
	CanGrant                  bool    `json:"can_grant"`
	Checks                    []Probe `json:"checks"`
	Source                    any     `json:"source"`
	Error                     *string `json:"error"`
	Accessibility             *bool   `json:"accessibility"`
	ScreenRecording           *bool   `json:"screen_recording"`
	ScreenRecordingCapturable *bool   `json:"screen_recording_capturable"`
}

// Status collects driver installation, version, doctor probes, and macOS privacy permissions.
func (d *Driver) Status(ctx context.Context, cfg *config.Config, given string) (*Status, error) {
	st := &Status{Platform: runtime.GOOS, PlatformSupported: Supported(), CanGrant: darwin, Checks: []Probe{}}
	if err := Unknown(cfg); err != nil {
		text := err.Error()
		st.PlatformSupported, st.CanGrant, st.Error = true, false, &text
		return st, nil
	}
	binary, err := d.Command(cfg, given)
	if err != nil {
		return nil, err
	}
	if st.Installed = binary != ""; !st.Installed {
		return st, nil
	}
	if out, err := d.run(ctx, cfg, binary, 5*time.Second, "--version"); err == nil {
		if v := strings.TrimSpace(out.stdout); v != "" {
			st.Version = &v
		}
	}
	ok, probes, found := d.doctorProbes(ctx, cfg, binary)
	if found {
		st.Checks = probes
	}
	switch {
	case darwin:
		d.grants(ctx, cfg, binary, st)
		if st.Error == nil {
			ready := st.Accessibility != nil && *st.Accessibility && st.ScreenRecording != nil && *st.ScreenRecording
			st.Ready = &ready
		}
	case found:
		st.Ready = &ok
	}
	return st, nil
}

// doctorProbes runs cua-driver doctor --json and returns its ok flag, probes, and whether output was valid.
func (d *Driver) doctorProbes(ctx context.Context, cfg *config.Config, binary string) (bool, []Probe, bool) {
	out, err := d.run(ctx, cfg, binary, 12*time.Second, "doctor", "--json")
	if err != nil {
		return false, nil, false
	}
	obj := object(out.stdout)
	if obj == nil {
		return false, nil, false
	}
	probes := []Probe{}
	listed, _ := obj["probes"].([]any)
	for _, raw := range listed {
		p, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		probes = append(probes, Probe{Label: textField(p, "label"), Status: textField(p, "status"), Message: textField(p, "message")})
	}
	return config.Truthy(obj["ok"]), probes, true
}

func textField(m map[string]any, key string) string {
	if v, ok := m[key]; ok && v != nil {
		return show(v)
	}
	return ""
}

// grants populates macOS Accessibility and Screen Recording permissions from cua-driver permissions status --json.
func (d *Driver) grants(ctx context.Context, cfg *config.Config, binary string, st *Status) {
	out, err := d.run(ctx, cfg, binary, 10*time.Second, "permissions", "status", "--json")
	if err != nil {
		text := "Could not read permissions from cua-driver: " + err.Error() + "."
		if _, timedOut := errors.AsType[*timeoutError](err); timedOut {
			text = "cua-driver timed out reporting permissions."
		}
		st.Error = &text
		return
	}
	obj := object(out.stdout)
	for key, target := range map[string]**bool{"accessibility": &st.Accessibility, "screen_recording": &st.ScreenRecording,
		"screen_recording_capturable": &st.ScreenRecordingCapturable} {
		if v, ok := obj[key].(bool); ok {
			*target = &v
		}
	}
	if source, ok := obj["source"].(map[string]any); ok {
		st.Source = source
	}
}

// tcc maps status permission fields to macOS TCC service names.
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
		strings.Join(resets, " && ") + ", then use Grant in /computer."
}

// unknownProvider reports an unsupported backend error via say and returns exit code 2, true if handled.
func unknownProvider(cfg *config.Config, say Say) (int, bool) {
	if err := Unknown(cfg); err != nil {
		say(err.Error(), Bad)
		return 2, true
	}
	return 0, false
}

// StatusCommand prints driver installation, contract status, and Linux daemon socket state.
func (d *Driver) StatusCommand(ctx context.Context, cfg *config.Config, say Say) (int, error) {
	if code, ended := unknownProvider(cfg, say); ended {
		return code, nil
	}
	binary, err := d.Command(cfg, "")
	if err != nil {
		return 0, err
	}
	override := d.Override(cfg)
	if binary == "" {
		say(InstallHint, Bad)
		return 1, nil
	}
	c, err := d.Contract(ctx, cfg, binary)
	if err != nil {
		return 0, err
	}
	shown := d.Shown(cfg, binary)
	line := "cua-driver is installed at " + shown + "."
	if version := firstLine(c.Version); version != "" {
		line = "cua-driver " + version + " is installed at " + shown + "."
	}
	say(line, Plain)
	if override != "" {
		say("  Using custom binary configured via "+cuconfig.DriverCommandEnv+".", Dim)
	}
	if !c.Ready {
		say("  cua-driver is not ready yet: "+cmp.Or(c.Reason, "missing required capabilities")+".", Warn)
		if override != "" {
			say("    Update the binary specified by "+cuconfig.DriverCommandEnv+", or unset "+cuconfig.DriverCommandEnv+" and install cua-driver in /programs.",
				Dim)
		} else {
			say("    Update it on the cua-driver page in /programs, or select Check there to reinstall it.", Dim)
		}
		return 1, nil
	}
	code := 0
	if linux {
		for _, u := range units("") {
			if !u.serve {
				continue
			}
			if listening, known := d.listening(ctx, cfg, binary, u.socket); known && !listening {
				where := cmp.Or(u.socket, "the default socket")
				say(fmt.Sprintf("  Background service %s is not running (nothing is listening on %s).", u.unit, where), Bad)
				say(fmt.Sprintf("    Check it with systemctl --user status %s. Reinstalling the driver does not start this service.", u.unit), Dim)
				code = 1
			}
		}
	}
	if override != "" {
		say("  cua-driver is ready (custom binary, manual updates required).", Good)
	} else {
		say("  cua-driver is ready (managed by icebath).", Good)
	}
	return code, nil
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

// listening reports whether a cua-driver serve daemon is listening on socket, returning false, false on probe error.
func (d *Driver) listening(ctx context.Context, cfg *config.Config, binary, socket string) (bool, bool) {
	args := []string{"status"}
	if socket != "" {
		args = append(args, "--socket", socket)
	}
	out, err := d.run(ctx, cfg, binary, 3*time.Second, args...)
	switch {
	case err != nil:
		return false, false
	case out.code == 0:
		return true, true
	case strings.Contains(strings.ToLower(out.stdout+"\n"+out.stderr), "not running"):
		return false, true
	}
	return false, false
}

// granted prints whether a macOS permission is granted, denied, or unknown.
func granted(say Say, name string, v *bool) {
	switch {
	case v == nil:
		say("  Could not determine whether "+name+" is granted.", Warn)
	case *v:
		say("  "+name+" is granted.", Good)
	default:
		say("  "+name+" is not granted.", Bad)
	}
}

// system returns a display name for GOOS.
func system(goos string) string {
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

// PermissionsCommand writes JSON permission status to out or prints a human-readable checklist.
func (d *Driver) PermissionsCommand(ctx context.Context, cfg *config.Config, say Say, out io.Writer, asJSON bool) (int, error) {
	if !asJSON {
		if code, ended := unknownProvider(cfg, say); ended {
			return code, nil
		}
	}
	st, err := d.Status(ctx, cfg, "")
	if err != nil {
		return 0, err
	}
	ready := st.Ready != nil && *st.Ready
	code := 1
	if ready {
		code = 0
	}
	if asJSON {
		text, err := sortedJSON(st)
		if err != nil {
			return 0, err
		}
		fmt.Fprintln(out, text)
		return code, nil
	}
	if !st.PlatformSupported {
		say("Computer use does not work on "+system(st.Platform)+".", Bad)
		return 1, nil
	}
	if !st.Installed {
		say(InstallHint, Bad)
		return 1, nil
	}
	if st.Version != nil {
		say(fmt.Sprintf("cua-driver %s is installed on %s.", *st.Version, system(st.Platform)), Plain)
	} else {
		say(fmt.Sprintf("cua-driver is installed on %s.", system(st.Platform)), Plain)
	}
	if st.CanGrant {
		granted(say, "Accessibility", st.Accessibility)
		granted(say, "Screen Recording", st.ScreenRecording)
		if !ready {
			say("  Grant them with Grant in /computer.", Dim)
			var missing []string
			for field, v := range map[string]*bool{"accessibility": st.Accessibility, "screen_recording": st.ScreenRecording} {
				if v != nil && !*v {
					missing = append(missing, field)
				}
			}
			if hint := staleGrantHint(sortedStrings(missing)...); hint != "" {
				say("  "+hint, Dim)
			}
		}
	} else {
		switch {
		case st.Ready == nil:
			say(fmt.Sprintf("  Could not determine cua-driver status. %s does not require separate OS permissions.", system(st.Platform)), Warn)
		case *st.Ready:
			say(fmt.Sprintf("  cua-driver is working. %s does not require separate OS permissions.", system(st.Platform)), Good)
		default:
			say(fmt.Sprintf("  cua-driver is not working. %s does not require separate OS permissions. Run Health in /computer to diagnose.", system(st.Platform)),
				Bad)
		}
	}
	for _, c := range st.Checks {
		if c.Status != "ok" {
			say(fmt.Sprintf("  %s: %s", c.Label, c.Message), Warn)
		}
	}
	if st.Error != nil {
		say("  "+*st.Error, Warn)
	}
	return code, nil
}

func sortedStrings(items []string) []string {
	out := []string{}
	for _, f := range []string{"accessibility", "screen_recording"} {
		for _, item := range items {
			if item == f {
				out = append(out, f)
			}
		}
	}
	return out
}

// sortedJSON marshals v as indented JSON with sorted object keys.
func sortedJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return "", err
	}
	text, err := json.MarshalIndent(generic, "", "  ")
	return string(text), err
}

// GrantCommand prompts macOS for Accessibility and Screen Recording permissions for CuaDriver.
func (d *Driver) GrantCommand(ctx context.Context, cfg *config.Config, say Say, out, errOut io.Writer) (int, error) {
	if code, ended := unknownProvider(cfg, say); ended {
		return code, nil
	}
	if !darwin {
		say("Only macOS requires explicit OS permissions for computer use.", Plain)
		return 64, nil
	}
	binary, err := d.Command(cfg, "")
	if err != nil {
		return 0, err
	}
	if binary == "" {
		say(InstallHint, Bad)
		return 2, nil
	}
	say("Asking macOS to grant Accessibility and Screen Recording to CuaDriver.", Plain)
	say("macOS will show a prompt from CuaDriver ("+bundleID+"). Approve it and return here.", Dim)
	cmd := exec.CommandContext(ctx, binary, "permissions", "grant")
	cmd.Env = proc.Environ(d.Env(cfg))
	cmd.Stdout, cmd.Stderr = out, errOut
	err = cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return proc.ExitCode(exit.ProcessState), nil
	}
	if err != nil {
		say(fmt.Sprintf("Could not run cua-driver to request permissions: %s.", err), Bad)
		return 2, nil
	}
	return 0, nil
}
