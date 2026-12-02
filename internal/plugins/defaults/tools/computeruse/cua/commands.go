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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Why the profile's computer_use.backend names no provider there is, nil for the built-in one
func Unknown(cfg *config.Config) error {
	name := strings.TrimSpace(cfg.GetString(cuconfig.Backend))
	if name == "" || name == cuconfig.Cua {
		return nil
	}
	return fmt.Errorf("Computer use is set to the driver “%s”, which icebath does not have. Choose cua-driver as the Driver of computer use.",
		name)
}

// One probe of the driver's own doctor
type Probe struct {
	Label   string `json:"label"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

// How ready computer use is on this machine, as the permissions command and the status show it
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

// Readiness of the profile's provider: for the driver its version, its doctor's probes, and on macOS its privacy grants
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

// Verdict and probes of `cua-driver doctor --json`, found false when it gave none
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

// The macOS grants `cua-driver permissions status --json` reports
func (d *Driver) grants(ctx context.Context, cfg *config.Config, binary string, st *Status) {
	out, err := d.run(ctx, cfg, binary, 10*time.Second, "permissions", "status", "--json")
	if err != nil {
		text := "Could not read the permissions from cua-driver: " + err.Error() + "."
		if _, timedOut := errors.AsType[*timeoutError](err); timedOut {
			text = "cua-driver took too long to report its permissions."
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

// Rows of the grants macOS keeps for the driver, by the field of the status that reports them
var tcc = []struct{ field, service string }{{"accessibility", "Accessibility"}, {"screen_recording", "ScreenCapture"}}

// How to reset grants System Settings shows on that no longer match the installed driver's signature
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
	return "If System Settings already shows CuaDriver as on, that grant belongs to an older copy of the driver. Run " +
		strings.Join(resets, " && ") + ", then use Grant in /computer."
}

// Says what a provider other than the driver is, ending the command, false for the driver
func unknownProvider(cfg *config.Config, say Say) (int, bool) {
	if err := Unknown(cfg); err != nil {
		say(err.Error(), Bad)
		return 2, true
	}
	return 0, false
}

// `computer-use status`: the driver selected, where it came from, its contract, and on Linux the serve daemons that are not listening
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
	if version := firstLine(c.Version, 120); version != "" {
		line = "cua-driver " + version + " is installed at " + shown + "."
	}
	say(line, Plain)
	if override != "" {
		say("  It is your own copy, named by the variable "+cuconfig.DriverCommandEnv+".", Dim)
	}
	if !c.Ready {
		say("  cua-driver cannot be used yet: "+cmp.Or(c.Reason, "it does not offer everything icebath needs")+".", Warn)
		if override != "" {
			say("    Update the program "+cuconfig.DriverCommandEnv+" names, or unset "+cuconfig.DriverCommandEnv+" and install cua-driver in /programs.",
				Dim)
		} else {
			say("    Update it on the page of cua-driver in /programs, or choose Check there, which installs it again.", Dim)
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
				say(fmt.Sprintf("  The background service %s is not running. Nothing answers on %s.", u.unit, where), Bad)
				say(fmt.Sprintf("    Check it with systemctl --user status %s. Installing the driver again does not start it.", u.unit), Dim)
				code = 1
			}
		}
	}
	if override != "" {
		say("  cua-driver is ready. You keep this copy up to date yourself.", Good)
	} else {
		say("  cua-driver is ready. It is the version icebath installs and keeps up to date.", Good)
	}
	return code, nil
}

// First line of text that is not blank, cut to the limit
func firstLine(text string, limit int) string {
	for _, line := range strings.Split(text, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			return strs.Head(s, limit)
		}
	}
	return ""
}

// Whether a serve daemon answers on the socket, unknown when the probe itself failed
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

// Says whether macOS granted a permission: granted, not granted or unknown
func granted(say Say, name string, v *bool) {
	switch {
	case v == nil:
		say("  Could not tell whether "+name+" is granted.", Warn)
	case *v:
		say("  "+name+" is granted.", Good)
	default:
		say("  "+name+" is not granted.", Bad)
	}
}

// Name of an operating system as a person knows it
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

// `computer-use permissions status`: the grants of the provider as JSON written to out, or said as a checklist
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
			say(fmt.Sprintf("  Could not tell whether cua-driver works. %s has no permissions to grant.", system(st.Platform)), Warn)
		case *st.Ready:
			say(fmt.Sprintf("  cua-driver works. %s has no permissions to grant.", system(st.Platform)), Good)
		default:
			say(fmt.Sprintf("  cua-driver does not work. %s has no permissions to grant, so run Health in /computer to see why.", system(st.Platform)),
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

// Value as indented JSON with its keys sorted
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

// `computer-use permissions grant`: asks macOS for the grants, the dialog attributed to the driver, what the driver prints written to out
// and errOut as it is
func (d *Driver) GrantCommand(ctx context.Context, cfg *config.Config, say Say, out, errOut io.Writer) (int, error) {
	if code, ended := unknownProvider(cfg, say); ended {
		return code, nil
	}
	if !darwin {
		say("Only macOS asks for permissions for computer use, so there is nothing to grant here.", Plain)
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
	say("macOS shows a dialog from CuaDriver, whose ID is "+bundleID+". Approve it, then come back here.", Dim)
	cmd := exec.CommandContext(ctx, binary, "permissions", "grant")
	cmd.Env = proc.Environ(d.Env(cfg))
	cmd.Stdout, cmd.Stderr = out, errOut
	err = cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return proc.ExitCode(exit.ProcessState), nil
	}
	if err != nil {
		say(fmt.Sprintf("Could not run cua-driver to ask for the permissions: %s.", err), Bad)
		return 2, nil
	}
	return 0, nil
}
