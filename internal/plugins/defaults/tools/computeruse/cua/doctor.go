package cua

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	cuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var (
	// versionRe takes the first x.y.z version, with any pre-release or build suffix, from cua-driver --version output.
	versionRe = lazyRegexp(`(\p{Nd}+\.\p{Nd}+\.\p{Nd}+(?:[-+][\p{L}\p{N}_.]+)?)`)
	// versionToken takes the first x.y or x.y.z version, with any suffix, used to compare the CLI with the health report.
	versionToken = lazyRegexp(`(\p{Nd}+\.\p{Nd}+(?:\.\p{Nd}+)?(?:[-+][\p{L}\p{N}_.]+)?)`)
)

// statusTone returns the display tone for a check status and whether the status has a tone.
func statusTone(status string) (Tone, bool) {
	switch status {
	case "pass":
		return Good, true
	case "fail":
		return Bad, true
	case "skip":
		return Dim, true
	}
	return Plain, false
}

// overallSaid returns the summary text and display tone for an overall report verdict and whether the verdict has them.
func overallSaid(overall string) (string, Tone, bool) {
	switch overall {
	case "ok":
		return "is working", Good, true
	case "degraded":
		return "is partially working", Warn, true
	case "failed":
		return "is not working", Bad, true
	}
	return "", Plain, false
}

// tccField returns the check_permissions field a macOS TCC health check reports, or "" for any other check.
func tccField(check string) string {
	switch check {
	case "tcc_accessibility":
		return "accessibility"
	case "tcc_screen_recording":
		return "screen_recording"
	}
	return ""
}

const (
	tccHint         = "Grant %s to CuaDriver in System Settings > Privacy & Security."
	zeroDisplayMsg  = "macOS screen capture is enabled, but no active display is available, so screenshots are empty."
	zeroDisplayHint = "Wake the built-in display, connect a monitor or dummy HDMI plug, or enable a virtual display (Screen Sharing, VNC, " +
		"BetterDisplay). Inspect displays with system_profiler SPDisplaysDataType."
	prunedUnitMsg  = "Service references %s, which was removed during a cua-driver update."
	prunedUnitHint = "Point the %s at ~/.cua-driver/packages/current/cua-driver, which remains stable across updates (only the latest 5 " +
		"versioned directories are retained)."
	deadDaemonMsg  = "%s is configured to run cua-driver serve, but nothing is listening on %s (crashed, stopped, or never started)."
	deadDaemonHint = "Check status with systemctl --user status %s or journalctl --user -u %s. Reinstalling the driver does not start or " +
		"repair this service."
)

// unavailable indicates that health_report was refused or invalid, triggering fallback probing.
type unavailable struct{ msg string }

func (e *unavailable) Error() string { return e.msg }

// check represents a single health report check entry.
type check = map[string]any

// exchangeError represents a failed MCP request during health checks.
type exchangeError struct{ msg string }

func (e *exchangeError) Error() string { return e.msg }

func validReport(v any) bool {
	o, ok := v.(map[string]any)
	if !ok {
		return false
	}
	_, schema := o["schema_version"]
	_, overall := o["overall"]
	_, checks := o["checks"].([]any)
	return schema && overall && checks
}

// texts extracts all text content entries from a tools/call result.
func texts(result map[string]any) []string {
	var out []string
	content, _ := result["content"].([]any)
	for _, raw := range content {
		if part, ok := raw.(map[string]any); ok && part["type"] == "text" {
			out = append(out, textField(part, "text"))
		}
	}
	return out
}

func firstText(result map[string]any, def string) string {
	return cmp.Or(strs.Filled(texts(result)...), def)
}

func keysOf(m map[string]any) string {
	keys := slices.Sorted(func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	})
	return strings.Join(keys, ", ")
}

// reportOf parses a health_report result, returning unavailable if refused or malformed.
func reportOf(result map[string]any) (map[string]any, error) {
	if result["isError"] == true {
		return nil, &unavailable{firstText(result, "cua-driver refused the health_report request")}
	}
	if validReport(result["structuredContent"]) {
		return result["structuredContent"].(map[string]any), nil
	}
	for _, text := range texts(result) {
		var parsed any
		if json.Unmarshal([]byte(text), &parsed) == nil && validReport(parsed) {
			return parsed.(map[string]any), nil
		}
	}
	if sc, ok := result["structuredContent"].(map[string]any); ok {
		return nil, &unavailable{"cua-driver health report is missing required fields; found keys: " + keysOf(sc)}
	}
	return nil, &exchangeError{"cua-driver returned an unreadable health report; response keys: " + keysOf(result)}
}

// step wraps a single MCP request with timeout and error formatting.
type step func(method string, call func(context.Context) error) error

// exchange opens a temporary cua-driver MCP session and runs fn with timeout-guarded steps.
func (d *Driver) exchange(ctx context.Context, cfg *config.Config, binary string, timeout time.Duration, fn func(c *client, do step) error) error {
	c, err := open(binary, []string{"mcp"}, d.Env(cfg), d.host.Supervisor)
	if err != nil {
		return &spawnError{err}
	}
	defer c.close()
	return fn(c, func(method string, call func(context.Context) error) error {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		switch err := call(ctx); {
		case errors.Is(err, errClosed):
			if lines := c.stderr.last(3); len(lines) > 0 {
				return &exchangeError{fmt.Sprintf("cua-driver exited before answering %q. Recent output: %s", method, strings.Join(lines, " / "))}
			}
			return &exchangeError{fmt.Sprintf("cua-driver exited before answering %q with no output", method)}
		case errors.Is(err, context.DeadlineExceeded):
			return &exchangeError{fmt.Sprintf("cua-driver timed out answering %q after %s", method, strs.Span(timeout))}
		case err != nil:
			return &exchangeError{fmt.Sprintf("cua-driver rejected %q: %s", method, err)}
		}
		return nil
	})
}

// healthReport queries cua-driver's built-in health_report MCP tool.
func (d *Driver) healthReport(ctx context.Context, cfg *config.Config, binary string, include, skip []string) (map[string]any, error) {
	args := map[string]any{}
	if len(include) > 0 {
		args["include"] = include
	}
	if len(skip) > 0 {
		args["skip"] = skip
	}
	var result map[string]any
	err := d.exchange(ctx, cfg, binary, 12*time.Second, func(c *client, do step) error {
		if err := do("initialize", func(ctx context.Context) error { _, err := c.initialize(ctx); return err }); err != nil {
			return err
		}
		return do("tools/call", func(ctx context.Context) (err error) { result, err = c.call(ctx, "health_report", args); return err })
	})
	if err != nil {
		return nil, err
	}
	return reportOf(result)
}

// probes stores results from fallback CLI and MCP checks.
type probes struct {
	version     any
	permissions map[string]any
	permErr     string
	appsProbed  bool
	appsOK      bool
	appsErr     string
	apps        *int
}

// probe queries initialize, check_permissions, and list_apps in a single MCP session.
func (d *Driver) probe(ctx context.Context, cfg *config.Config, binary string) (*probes, error) {
	p := &probes{}
	err := d.exchange(ctx, cfg, binary, 12*time.Second, func(c *client, do step) error {
		var init map[string]any
		if err := do("initialize", func(ctx context.Context) (err error) { init, err = c.initialize(ctx); return err }); err != nil {
			return err
		}
		if info, ok := init["serverInfo"].(map[string]any); ok {
			p.version = info["version"]
		}
		tool := func(name string) (map[string]any, string, error) {
			var result map[string]any
			err := do("tools/call", func(ctx context.Context) (err error) { result, err = c.call(ctx, name, nil); return err })
			if exchange, ok := errors.AsType[*exchangeError](err); ok {
				return nil, exchange.msg, nil
			}
			if err != nil {
				return nil, "", err
			}
			if result["isError"] == true {
				return nil, firstText(result, name+" isError"), nil
			}
			return result, "", nil
		}
		perms, permErr, err := tool("check_permissions")
		if err != nil {
			return err
		}
		p.permErr = permErr
		if perms != nil {
			if p.permissions, _ = perms["structuredContent"].(map[string]any); p.permissions == nil {
				p.permissions = map[string]any{}
			}
		}
		apps, appsErr, err := tool("list_apps")
		if err != nil {
			return err
		}
		p.appsProbed, p.appsOK, p.appsErr = true, apps != nil, appsErr
		if sc, ok := apps["structuredContent"].(map[string]any); ok {
			if list, ok := sc["apps"].([]any); ok {
				n := len(list)
				p.apps = &n
			}
		}
		return nil
	})
	return p, err
}

// versionCheck runs cua-driver --version and returns its status and parsed version.
func (d *Driver) versionCheck(ctx context.Context, cfg *config.Config, binary string) (string, string) {
	out, err := d.run(ctx, cfg, binary, 5*time.Second, "--version")
	if err != nil {
		return "fail", "cua-driver --version failed: " + err.Error() + "."
	}
	text := strings.TrimSpace(out.stdout + out.stderr)
	if out.code != 0 && text == "" {
		return "fail", fmt.Sprintf("cua-driver --version exited with code %d.", out.code)
	}
	status := "pass"
	if out.code != 0 {
		status = "fail"
	}
	if m := versionRe().FindStringSubmatch(text); m != nil {
		return status, m[1]
	}
	return status, firstLine(text)
}

// grantRow formats a health check row for a macOS permission reported by check_permissions.
func grantRow(p *probes, platform, field, label string, bound bool) check {
	if p.permissions == nil {
		if p.permErr != "" {
			return check{"status": "fail", "message": strs.Full(p.permErr)}
		}
		return check{"status": "skip", "message": "cua-driver could not report its permissions."}
	}
	granted, ok := p.permissions[field].(bool)
	if !ok {
		if bound && platform != "darwin" {
			return check{"status": "skip", "message": "Not required on " + system(platform) + "."}
		}
		return check{"status": "skip", "message": "cua-driver did not report whether " + label + " is granted."}
	}
	if !granted {
		return check{"status": "fail", "message": label + " is not granted.", "hint": fmt.Sprintf(tccHint, label), "data": map[string]any{field: false}}
	}
	data := map[string]any{field: true}
	if field == "screen_recording" {
		data["screen_recording_capturable"] = p.permissions["screen_recording_capturable"]
		if data["screen_recording_capturable"] == false {
			return check{"status": "fail", "message": "Screen Recording is granted, but the screen still cannot be captured.", "data": data,
				"hint": "Restart CuaDriver, or grant Screen Recording again in System Settings."}
		}
	}
	return check{"status": "pass", "message": label + " is granted.", "data": data}
}

// axRow builds the accessibility capability check from list_apps or the permission status.
func axRow(p *probes) check {
	granted := p.permissions != nil && p.permissions["accessibility"] == true
	switch {
	case p.appsProbed && p.appsOK:
		message := "cua-driver listed open applications."
		if p.apps != nil {
			message = "cua-driver listed " + strs.Count(*p.apps, "open app") + "."
		}
		return check{"status": "pass", "message": message}
	case p.appsProbed && p.appsErr != "":
		return check{"status": "fail", "message": strs.Full(p.appsErr)}
	case p.appsProbed:
		message := "cua-driver could not list the open apps."
		if granted {
			message = "cua-driver could not list the open apps, even though Accessibility is granted."
		}
		return check{"status": "fail", "message": message}
	case granted:
		return check{"status": "pass", "message": "Accessibility is granted; listing open applications was skipped."}
	}
	return check{"status": "skip", "message": "Not checked."}
}

// fallback builds a schema v1 health report from CLI and MCP probes when health_report is unavailable.
func (d *Driver) fallback(ctx context.Context, cfg *config.Config, binary, reason string) (map[string]any, error) {
	platform := runtime.GOOS
	status, version := d.versionCheck(ctx, cfg, binary)
	p, err := d.probe(ctx, cfg, binary)
	if err != nil {
		return nil, err
	}
	if v := show(p.version); p.version != nil && v != "" {
		status, version = "pass", v
	}
	short := strs.Line(cmp.Or(reason, "cua-driver did not return a health report"))
	message := version
	if status == "pass" {
		message = "cua-driver " + version
	} else if message == "" {
		message = "Version unknown."
	}
	platformRow := check{"status": "pass", "message": system(platform) + "."}
	if !slices.Contains([]string{"darwin", "linux", "windows"}, platform) {
		platformRow = check{"status": "fail", "message": "Computer use does not work on " + system(platform) + "."}
	}
	rows := []struct {
		name string
		row  check
	}{
		{"binary_version", check{"status": status, "message": message}},
		{"platform_supported", platformRow},
		{"session_active", check{"status": "skip", "message": "Skipped because health checks do not start a cua-driver session."}},
		{"tcc_accessibility", grantRow(p, platform, "accessibility", "Accessibility", false)},
		{"tcc_screen_recording", grantRow(p, platform, "screen_recording", "Screen Recording", true)},
		{"ax_capability", axRow(p)},
		{"health_report_path", check{"status": "skip", "message": "Synthesized checks because this driver version does not provide a readable " +
			"health report. " + strs.Full(short)}},
	}
	if out, err := d.run(ctx, cfg, binary, 8*time.Second, "doctor"); err == nil {
		if text := strings.TrimSpace(out.stdout + out.stderr); text != "" {
			row := check{"status": "skip", "message": strings.TrimSpace(strings.Split(text, "\n")[0]), "data": map[string]any{"output": text}}
			if strings.Contains(strings.ToLower(text), "[ok") || strings.Contains(text, "ok  ]") {
				row["status"] = "pass"
			}
			rows = append(rows, struct {
				name string
				row  check
			}{"cli_doctor", row})
		}
	}
	checks := []any{}
	statuses := map[string]any{}
	failed := false
	for _, r := range rows {
		r.row["name"] = r.name
		checks = append(checks, r.row)
		statuses[r.name] = r.row["status"]
		failed = failed || r.row["status"] == "fail"
	}
	overall := "degraded"
	switch tcc := statuses["tcc_accessibility"]; {
	case statuses["binary_version"] != "pass":
		overall = "failed"
	case (tcc == "pass" || tcc == "skip" || tcc == nil) && !failed:
		overall = "ok"
	}
	driver := version
	if status != "pass" && driver == "" {
		driver = "?"
	}
	return map[string]any{"schema_version": "1", "platform": platform, "driver_version": driver, "overall": overall, "checks": checks, "fallback": true,
		"fallback_reason": cmp.Or(reason, "cua-driver did not return a health report")}, nil
}

func checksOf(r map[string]any) []map[string]any {
	list, _ := r["checks"].([]any)
	var out []map[string]any
	for _, c := range list {
		if o, ok := c.(map[string]any); ok {
			out = append(out, o)
		}
	}
	return out
}

func degrade(r map[string]any) {
	if r["overall"] == "ok" {
		r["overall"] = "degraded"
	}
}

// displayGuard marks screen_capture_capability as failed when display_count is zero.
func displayGuard(r map[string]any) {
	for _, c := range checksOf(r) {
		data, _ := c["data"].(map[string]any)
		if c["name"] == "screen_capture_capability" && c["status"] == "pass" && (data["display_count"] == 0.0 || data["display_count"] == false) {
			c["status"], c["message"], c["hint"] = "fail", zeroDisplayMsg, zeroDisplayHint
			degrade(r)
		}
	}
}

// staleGrantGuard appends tccutil reset instructions to failed macOS permission checks.
func staleGrantGuard(r map[string]any) {
	for _, c := range checksOf(r) {
		name, _ := c["name"].(string)
		if field := tccField(name); field != "" && c["status"] == "fail" {
			c["hint"] = strings.TrimSpace(textField(c, "hint") + " " + staleGrantHint(field))
		}
	}
}

// staleUnitGuard adds failed checks for Linux service or autostart files pointing to removed versions.
func staleUnitGuard(r map[string]any) {
	if !linux {
		return
	}
	for _, u := range staleUnits("") {
		checks, ok := r["checks"].([]any)
		if !ok {
			continue
		}
		r["checks"] = append(checks, map[string]any{"name": "service file " + u.unit, "status": "fail", "message": fmt.Sprintf(prunedUnitMsg, u.exec),
			"hint": fmt.Sprintf(prunedUnitHint, u.kind)})
		degrade(r)
	}
}

// daemonGuard checks whether configured Linux cua-driver serve sockets are listening.
func (d *Driver) daemonGuard(ctx context.Context, cfg *config.Config, r map[string]any, binary string) {
	checks, ok := r["checks"].([]any)
	if !linux || !ok {
		return
	}
	for _, u := range units("") {
		if !u.serve {
			continue
		}
		listening, known := d.listening(ctx, cfg, binary, u.socket)
		if !known {
			continue
		}
		shown := cmp.Or(u.socket, "the default socket")
		if listening {
			checks = append(checks, map[string]any{"name": "service " + u.unit, "status": "pass", "message": "cua-driver serve is listening on " + shown + "."})
			continue
		}
		checks = append(checks, map[string]any{"name": "service " + u.unit, "status": "fail", "message": fmt.Sprintf(deadDaemonMsg, u.unit, shown),
			"hint": fmt.Sprintf(deadDaemonHint, u.unit, u.unit)})
		degrade(r)
	}
	r["checks"] = checks
}

func tokenOf(text string) string {
	if m := versionToken().FindStringSubmatch(text); text != "" && m != nil {
		return m[1]
	}
	return strings.ToLower(strings.TrimSpace(text))
}

// identity compares the driver binary's CLI version against the version in its health report.
func (d *Driver) identity(ctx context.Context, cfg *config.Config, binary string, r map[string]any) map[string]any {
	cli := ""
	if out, err := d.run(ctx, cfg, binary, 5*time.Second, "--version"); err == nil {
		cli = firstLine(cmp.Or(out.stdout, out.stderr))
	}
	reported := ""
	if v := r["driver_version"]; config.Truthy(v) {
		reported = show(v)
	}
	tc, tr := tokenOf(cli), tokenOf(reported)
	return map[string]any{"resolved_binary": binary, "cli_version": strs.Nullable(cli), "health_report_driver_version": strs.Nullable(reported),
		"version_mismatch": tc != "" && tr != "" && tc != tr}
}

func or(m map[string]any, k string, def any) any {
	if v, ok := m[k]; ok && v != nil {
		return v
	}
	return def
}

// sayReport prints the formatted health report summary, identity details, and individual checks.
func sayReport(say Say, r map[string]any, identity, environment map[string]any) {
	platform, reported, overall := system(show(or(r, "platform", ""))), or(r, "driver_version", ""), show(or(r, "overall", ""))
	cli := ""
	if v := identity["cli_version"]; config.Truthy(v) {
		cli = show(v)
	}
	driver := strings.TrimSpace("cua-driver " + cmp.Or(cli, show(reported)))
	if platform != "" {
		driver += " on " + platform
	}
	if said, tone, known := overallSaid(overall); known {
		say(driver+" "+said+".", tone)
	} else {
		say(driver+" reported status "+overall+".", Plain)
	}
	if b := identity["resolved_binary"]; config.Truthy(b) {
		say("  Program: "+show(b), Dim)
	}
	if rv := show(reported); cli != "" && config.Truthy(reported) && !strings.Contains(cli, rv) && !strings.Contains(rv, cli) {
		say("  CLI version: "+cli, Dim)
		say("  Health report version: "+rv, Dim)
	}
	sayEnvironment(say, environment)
	if identity["version_mismatch"] == true {
		say(fmt.Sprintf("  Version mismatch: health report reports %s, CLI reports %s.", show(reported), cli), Warn)
		say("    Trust the CLI version; on Windows the health report can report a cached version.", Dim)
	}
	for _, c := range checksOf(r) {
		status := show(or(c, "status", ""))
		message := ""
		if m := c["message"]; config.Truthy(m) {
			message = show(m)
		}
		name := show(or(c, "name", "check"))
		switch tone, known := statusTone(status); {
		case status == "skip":
			say(fmt.Sprintf("  Skipped %s: %s", name, message), tone)
		case known:
			say(fmt.Sprintf("  %s: %s", name, message), tone)
		default:
			say(fmt.Sprintf("  %s: %s", name, message), Plain)
		}
		if h := c["hint"]; config.Truthy(h) {
			say("    "+show(h), Dim)
		}
		if data, ok := c["data"].(map[string]any); ok {
			for _, k := range slices.Sorted(maps.Keys(data)) {
				value := ""
				switch v := data[k].(type) {
				case nil:
					// Omit nil fields from report output.
					continue
				case bool:
					value = map[bool]string{true: "Yes", false: "No"}[v]
				default:
					value = show(v)
				}
				say("    "+k+": "+value, Dim)
			}
		}
	}
}

// Unhealthy describes why the driver could not produce a health report and how to fix it.
type Unhealthy struct {
	Text string
	Fix  []string
}

func (e *Unhealthy) Error() string { return e.Text }

// environment describes where the health checks ran when the driver sees a Wayland display on Linux. The checks run inside the icebath
// server with the driver's own environment, the same one computer use sessions use, which can differ from the shell a client runs in.
func (d *Driver) environment(cfg *config.Config, r map[string]any) map[string]any {
	env := d.Env(cfg)
	if r["platform"] != "linux" || env["WAYLAND_DISPLAY"] == "" {
		return nil
	}
	return map[string]any{"scope": "server_process", "sessions_share_environment": true, "wayland_display": env["WAYLAND_DISPLAY"],
		"display": strs.Nullable(env["DISPLAY"]), "native_wayland": env[waylandVar] == "1"}
}

// sayEnvironment prints where the health checks ran.
func sayEnvironment(say Say, environment map[string]any) {
	if environment == nil {
		return
	}
	say("  Environment: the icebath server, which computer use sessions also use, not the shell this command ran from.", Dim)
	line := "  Wayland display: " + show(environment["wayland_display"])
	if display := environment["display"]; display != nil {
		line += ", X11 display: " + show(display)
	}
	if environment["native_wayland"] == true {
		line += ", connecting to Wayland directly"
	}
	say(line, Dim)
}

// Health runs driver health checks (or fallback probes) and augments them with display, TCC, and service checks.
func (d *Driver) Health(ctx context.Context, cfg *config.Config, include, skip []string) (map[string]any, map[string]any, error) {
	binary, err := d.Command(cfg, "")
	if err != nil {
		return nil, nil, err
	}
	if binary == "" {
		return nil, nil, &Unhealthy{Text: "cua-driver is not installed on PATH or in standard package locations.",
			Fix: []string{"Install it in /programs."}}
	}
	r, err := d.healthReport(ctx, cfg, binary, include, skip)
	if denied, ok := errors.AsType[*unavailable](err); ok {
		r, err = d.fallback(ctx, cfg, binary, denied.msg)
	}
	if spawn, ok := errors.AsType[*spawnError](err); ok {
		// Display the configured reference rather than the expanded path in user-facing output.
		shown := d.Shown(cfg, binary)
		return nil, nil, &Unhealthy{Text: strings.ReplaceAll(fmt.Sprintf("cua-driver at %s could not be started: %v.", binary, spawn), binary, shown),
			Fix: []string{"Computer use may still work if your shell finds another copy on PATH.",
				"Install cua-driver in a user-writable location or set " + cuconfig.DriverCommandEnv + " to an executable copy.",
				"Then run Health in /computer again."}}
	}
	if exchange, ok := errors.AsType[*exchangeError](err); ok {
		return nil, nil, &Unhealthy{Text: "cua-driver did not return a health report. " + strs.Full(exchange.Error())}
	}
	if err != nil {
		return nil, nil, err
	}
	displayGuard(r)
	staleGrantGuard(r)
	staleUnitGuard(r)
	d.daemonGuard(ctx, cfg, r, binary)
	return r, d.identity(ctx, cfg, binary, r), nil
}

// Checked represents a single parsed health report check.
type Checked struct {
	Name, Status, Message, Hint string
}

// Checks extracts ordered check results and the overall verdict from a health report.
func Checks(report map[string]any) ([]Checked, string) {
	var out []Checked
	for _, c := range checksOf(report) {
		checked := Checked{Name: show(or(c, "name", "check")), Status: show(or(c, "status", ""))}
		if m := c["message"]; config.Truthy(m) {
			checked.Message = show(m)
		}
		if h := c["hint"]; config.Truthy(h) {
			checked.Hint = show(h)
		}
		out = append(out, checked)
	}
	return out, show(or(report, "overall", ""))
}

// Doctor runs driver health checks and outputs the report, returning 0 if ok, 1 if degraded/failed, or 2 if unavailable.
func (d *Driver) Doctor(ctx context.Context, cfg *config.Config, say Say, out io.Writer, include, skip []string, asJSON bool) (int, error) {
	r, identity, err := d.Health(ctx, cfg, include, skip)
	if unhealthy, ok := errors.AsType[*Unhealthy](err); ok {
		say(unhealthy.Text, Bad)
		for _, line := range unhealthy.Fix {
			say("  "+line, Dim)
		}
		return 2, nil
	}
	if err != nil {
		return 0, err
	}
	environment := d.environment(cfg, r)
	if asJSON {
		// The driver's report keys stay as they are, and icebath's own keys are added on top.
		payload := map[string]any{}
		maps.Copy(payload, r)
		payload["icebath_identity"] = identity
		if environment != nil {
			payload["icebath_environment"] = environment
		}
		text, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			return 0, err
		}
		fmt.Fprintln(out, string(text))
	} else {
		sayReport(say, r, identity, environment)
	}
	if r["overall"] == "ok" {
		return 0, nil
	}
	return 1, nil
}
