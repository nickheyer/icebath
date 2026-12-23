package cua

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	cuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	computerusev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

var (
	// versionRe takes the first x.y.z version, with any pre-release or build suffix, from cua-driver --version output.
	versionRe = lazyRegexp(`(\p{Nd}+\.\p{Nd}+\.\p{Nd}+(?:[-+][\p{L}\p{N}_.]+)?)`)
	// versionToken takes the first x.y or x.y.z version, with any suffix, used to compare the program with its health report.
	versionToken = lazyRegexp(`(\p{Nd}+\.\p{Nd}+(?:\.\p{Nd}+)?(?:[-+][\p{L}\p{N}_.]+)?)`)
)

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
		return nil, &unavailable{"cua-driver health report is missing required fields. Found keys: " + keysOf(sc)}
	}
	return nil, &exchangeError{"cua-driver returned an unreadable health report. Response keys: " + keysOf(result)}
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
	return status, versionOf(text)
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
			return check{"status": "skip", "message": "Not required on " + System(platform) + "."}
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
		return check{"status": "pass", "message": "Accessibility is granted, and listing open applications was skipped."}
	}
	return check{"status": "skip", "message": "Not checked."}
}

// selfCheck is one check the driver's own doctor command reports.
type selfCheck struct{ label, status, message string }

// selfChecks runs the driver's doctor command with JSON output and returns its ok flag, its checks, and whether the output was
// readable.
func (d *Driver) selfChecks(ctx context.Context, cfg *config.Config, binary string) (bool, []selfCheck, bool) {
	out, err := d.run(ctx, cfg, binary, 12*time.Second, "doctor", "--json")
	if err != nil {
		return false, nil, false
	}
	obj := object(out.stdout)
	if obj == nil {
		return false, nil, false
	}
	var checks []selfCheck
	listed, _ := obj["probes"].([]any)
	for _, raw := range listed {
		p, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		checks = append(checks, selfCheck{label: textField(p, "label"), status: textField(p, "status"), message: textField(p, "message")})
	}
	return config.Truthy(obj["ok"]), checks, true
}

// fallback builds a schema v1 health report from the driver's other answers when the driver has no readable health report: its
// version, its MCP permission and app listing tools, and its own doctor command.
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
	platformRow := check{"status": "pass", "message": System(platform) + "."}
	if !slices.Contains([]string{"darwin", "linux", "windows"}, platform) {
		platformRow = check{"status": "fail", "message": "Computer use does not work on " + System(platform) + "."}
	}
	type row struct {
		name  string
		found check
	}
	rows := []row{
		{"binary_version", check{"status": status, "message": message}},
		{"platform_supported", platformRow},
		{"session_active", check{"status": "skip", "message": "Skipped because health checks do not start a cua-driver session."}},
		{"tcc_accessibility", grantRow(p, platform, "accessibility", "Accessibility", false)},
		{"tcc_screen_recording", grantRow(p, platform, "screen_recording", "Screen Recording", true)},
		{"ax_capability", axRow(p)},
		{"health_report_path", check{"status": "skip", "message": "Synthesized checks because this driver version does not provide a readable " +
			"health report. " + strs.Full(short)}},
	}
	selfOK, listed, selfRead := d.selfChecks(ctx, cfg, binary)
	for _, c := range listed {
		verdict := "pass"
		if c.status != "ok" {
			verdict = "warn"
		}
		rows = append(rows, row{"doctor " + c.label, check{"status": verdict, "message": c.message}})
	}
	if !selfRead {
		if out, err := d.run(ctx, cfg, binary, 8*time.Second, "doctor"); err == nil {
			if text := strings.TrimSpace(out.stdout + out.stderr); text != "" {
				said := check{"status": "skip", "message": strings.TrimSpace(strings.Split(text, "\n")[0]), "data": map[string]any{"output": text}}
				if strings.Contains(strings.ToLower(text), "[ok") || strings.Contains(text, "ok  ]") {
					said["status"] = "pass"
				}
				rows = append(rows, row{"cli_doctor", said})
			}
		}
	}
	checks := []any{}
	statuses := map[string]any{}
	failed := false
	for _, r := range rows {
		r.found["name"] = r.name
		checks = append(checks, r.found)
		statuses[r.name] = r.found["status"]
		failed = failed || r.found["status"] == "fail"
	}
	overall := "degraded"
	switch tcc := statuses["tcc_accessibility"]; {
	case statuses["binary_version"] != "pass":
		overall = "failed"
	case (tcc == "pass" || tcc == "skip" || tcc == nil) && !failed && (!selfRead || selfOK):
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
		shown := cmp.Or(u.socket, "the default socket")
		switch d.serving(ctx, cfg, binary, u.socket) {
		case computerusev1.Serving_SERVING_UP:
			checks = append(checks, map[string]any{"name": "service " + u.unit, "status": "pass", "message": "cua-driver serve is listening on " + shown + "."})
		case computerusev1.Serving_SERVING_DOWN:
			checks = append(checks, map[string]any{"name": "service " + u.unit, "status": "fail", "message": fmt.Sprintf(deadDaemonMsg, u.unit, shown),
				"hint": fmt.Sprintf(deadDaemonHint, u.unit, u.unit)})
			degrade(r)
		}
	}
	r["checks"] = checks
}

func tokenOf(text string) string {
	if m := versionToken().FindStringSubmatch(text); text != "" && m != nil {
		return m[1]
	}
	return strings.ToLower(strings.TrimSpace(text))
}

func or(m map[string]any, k string, def any) any {
	if v, ok := m[k]; ok && v != nil {
		return v
	}
	return def
}

// unhealthy is why the driver could not give a health report, and the steps that fix it.
type unhealthy struct {
	text string
	fix  []string
}

func (e *unhealthy) Error() string { return e.text }

// health runs the driver's health report, or builds one from its other answers when the driver has no readable report, and adds
// icebath's own checks of displays, macOS grants and Linux services. It returns the report and the program that gave it.
func (d *Driver) health(ctx context.Context, cfg *config.Config, include, skip []string) (map[string]any, string, error) {
	binary, err := d.Command(cfg, "")
	if err != nil {
		return nil, "", err
	}
	if binary == "" {
		return nil, "", &unhealthy{text: "cua-driver is not installed on PATH or in standard package locations.",
			fix: []string{"Install it with /programs install cua-driver."}}
	}
	r, err := d.healthReport(ctx, cfg, binary, include, skip)
	if denied, ok := errors.AsType[*unavailable](err); ok {
		r, err = d.fallback(ctx, cfg, binary, denied.msg)
	}
	if spawn, ok := errors.AsType[*spawnError](err); ok {
		// User-facing output shows the configured reference rather than the expanded path.
		shown := d.Shown(cfg, binary)
		return nil, "", &unhealthy{text: strings.ReplaceAll(fmt.Sprintf("cua-driver at %s could not be started: %v.", binary, spawn), binary, shown),
			fix: []string{"Computer use may still work if your shell finds another copy on PATH.",
				"Install cua-driver in a user-writable location or set " + cuconfig.DriverCommand + " to an executable copy.",
				"Then run /computer health again."}}
	}
	if exchange, ok := errors.AsType[*exchangeError](err); ok {
		return nil, "", &unhealthy{text: "cua-driver did not return a health report. " + strs.Full(exchange.Error())}
	}
	if err != nil {
		return nil, "", err
	}
	displayGuard(r)
	staleGrantGuard(r)
	staleUnitGuard(r)
	d.daemonGuard(ctx, cfg, r, binary)
	return r, binary, nil
}

// identify fills in the program the checks ran and the versions it and its health report give, flagging two different versions.
func (d *Driver) identify(ctx context.Context, cfg *config.Config, binary string, r map[string]any, response *computerusev1.DoctorResponse) {
	if out, err := d.run(ctx, cfg, binary, 5*time.Second, "--version"); err == nil {
		response.ProgramVersion = versionOf(cmp.Or(out.stdout, out.stderr))
	}
	if v := r["driver_version"]; config.Truthy(v) {
		response.ReportVersion = show(v)
	}
	program, reported := tokenOf(response.ProgramVersion), tokenOf(response.ReportVersion)
	response.Program, response.VersionMismatch = d.Shown(cfg, binary), program != "" && reported != "" && program != reported
}

// environment says where the health checks ran when the driver sees a Wayland display on Linux. The checks run inside the icebath
// server with the driver's own environment, the same one computer use sessions use, which can differ from a client's shell.
func (d *Driver) environment(cfg *config.Config, platform string) *computerusev1.Environment {
	if platform != "linux" {
		return nil
	}
	env := d.Env(cfg)
	if env["WAYLAND_DISPLAY"] == "" {
		return nil
	}
	return &computerusev1.Environment{WaylandDisplay: env["WAYLAND_DISPLAY"], X11Display: env["DISPLAY"], NativeWayland: env[waylandVar] == "1"}
}

// Doctor runs the driver's health checks, limited to the checks include names when it names any and without those skip names, and
// adds icebath's own checks of displays, macOS grants and Linux services. A driver without a readable health report is checked through
// its other answers. Checks that cannot run at all give VERDICT_UNAVAILABLE with the reason and the steps that fix it.
func (d *Driver) Doctor(ctx context.Context, cfg *config.Config, include, skip []string) (*computerusev1.DoctorResponse, error) {
	response := &computerusev1.DoctorResponse{Driver: cuconfig.Cua}
	r, binary, err := d.health(ctx, cfg, include, skip)
	if sick, ok := errors.AsType[*unhealthy](err); ok {
		response.Verdict, response.Problem, response.Fixes = computerusev1.Verdict_VERDICT_UNAVAILABLE, sick.text, sick.fix
		return response, nil
	}
	if err != nil {
		return nil, err
	}
	overall := textField(r, "overall")
	response.Verdict, response.Reported, response.Platform = verdictOf(overall), overall, textField(r, "platform")
	response.Synthesized, response.SynthesizedReason = r["fallback"] == true, textField(r, "fallback_reason")
	response.Environment = d.environment(cfg, response.Platform)
	d.identify(ctx, cfg, binary, r, response)
	for _, c := range checksOf(r) {
		response.Checks = append(response.Checks, checkOf(c))
	}
	return response, nil
}

// textField returns the value under key as text, or "" when it is missing or null.
func textField(m map[string]any, key string) string {
	if v, ok := m[key]; ok && v != nil {
		return show(v)
	}
	return ""
}

// word writes a value a check measured as text: a boolean as true or false, a number or a string as itself, and anything else as JSON.
func word(v any) string {
	if b, ok := v.(bool); ok {
		return strconv.FormatBool(b)
	}
	return show(v)
}

// checkOf returns the typed form of one health report check.
func checkOf(c map[string]any) *computerusev1.Check {
	status := textField(c, "status")
	out := &computerusev1.Check{Name: show(or(c, "name", "check")), Status: statusOf(status), Reported: status, Detail: textField(c, "message"),
		Fix: textField(c, "hint")}
	data, _ := c["data"].(map[string]any)
	for key, value := range data {
		if value == nil {
			continue
		}
		if out.Data == nil {
			out.Data = map[string]string{}
		}
		out.Data[key] = word(value)
	}
	return out
}

// statusOf returns the status a check's word gives: pass, warn, fail or skip, and unspecified for any other word.
func statusOf(status string) computerusev1.CheckStatus {
	switch status {
	case "pass":
		return computerusev1.CheckStatus_CHECK_STATUS_PASS
	case "warn":
		return computerusev1.CheckStatus_CHECK_STATUS_WARN
	case "fail":
		return computerusev1.CheckStatus_CHECK_STATUS_FAIL
	case "skip":
		return computerusev1.CheckStatus_CHECK_STATUS_SKIP
	}
	return computerusev1.CheckStatus_CHECK_STATUS_UNSPECIFIED
}

// verdictOf returns the verdict a health report's overall word gives.
func verdictOf(overall string) computerusev1.Verdict {
	switch overall {
	case "ok":
		return computerusev1.Verdict_VERDICT_OK
	case "degraded":
		return computerusev1.Verdict_VERDICT_DEGRADED
	case "failed":
		return computerusev1.Verdict_VERDICT_FAILED
	}
	return computerusev1.Verdict_VERDICT_UNSPECIFIED
}
