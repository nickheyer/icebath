package cua

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	cuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	cupackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/packages"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Element represents an interactable UI element from a capture, with bounds [x, y, width, height] in screen pixels.
type Element struct {
	Index    int
	Role     string
	Label    string
	Bounds   [4]int
	App      string
	PID      int
	WindowID int
	// Token is the capability token issued for this element in the current snapshot, if any.
	Token string
}

// Capture contains a screenshot, an element map, or both, depending on the requested capture mode.
type Capture struct {
	Mode   string
	Width  int
	Height int
	// Base64-encoded screenshot and MIME type, or empty if omitted.
	Image string
	Mime  string
	// Decoded byte size of the screenshot.
	Bytes    int
	Elements []Element
	App      string
	Title    string
	Note     string
	// Maximum element count for the accessibility walk, or 0 if uncapped.
	AXMax int
}

// Action records the outcome of a driver action and any verification metadata.
type Action struct {
	OK         bool
	Action     string
	Message    string
	Meta       map[string]any
	Verified   *bool
	Effect     *string
	Escalation map[string]any
	Path       *string
	Degraded   *bool
	Delivery   *string
	Code       *string
}

// Delivery specifies how input is delivered (background or foreground, optionally raising the target window first).
type Delivery struct {
	Mode  string
	Front bool
}

type Click struct {
	Element, X, Y *int
	Button        string
	Count         int
	Modifiers     []string
	Delivery
}

type Drag struct {
	From, To     *int
	FromXY, ToXY *[2]int
	Button       string
	Modifiers    []string
	Delivery
}

type Scroll struct {
	Direction     string
	Amount        int
	Element, X, Y *int
	Modifiers     []string
	Delivery
}

// Backend manages a cua-driver session for one icebath session, tracking the active target window from the last capture or focus.
type Backend struct {
	driver  *Driver
	config  *config.Config
	Mode    string
	daemon  *daemon
	session *session
	// Active target window PID, window ID, and application name.
	pid, window *int
	app         string
	// Element tokens from the most recent snapshot, keyed by element index.
	tokens map[int]string
	// Session label sent to cua-driver for this backend.
	label string
}

// Backend creates a driver backend for the given permission mode, using a dedicated daemon for non-standard modes.
func (d *Driver) Backend(cfg *config.Config, mode string) (*Backend, error) {
	if mode != cuconfig.Standard && mode != cuconfig.Bounded && mode != cuconfig.Unrestricted {
		return nil, fmt.Errorf("unsupported cua-driver permission mode: %s", mode)
	}
	b := &Backend{driver: d, config: cfg, Mode: mode, label: "icebath-" + strs.Random(6)}
	if mode != cuconfig.Standard {
		dm, err := newDaemon(d, cfg, mode, cfg.GetPath(cuconfig.CapabilityManifest))
		if err != nil {
			return nil, err
		}
		b.daemon = dm
	}
	b.session = newSession(d, cfg, b.daemon)
	b.session.reset = b.clear
	b.clear()
	return b, nil
}

// App returns the currently targeted application name, or empty if none is selected.
func (b *Backend) App() string { return b.app }

// Target returns the currently targeted PID and window ID, or nil if none is selected.
func (b *Backend) Target() (pid, window *int) { return b.pid, b.window }

// Start verifies the driver contract, starts any private daemon and MCP session, and configures session settings.
func (b *Backend) Start(ctx context.Context) error {
	if err := b.prepare(ctx); err != nil {
		return err
	}
	if b.daemon != nil {
		if err := b.daemon.start(ctx); err != nil {
			return errors.Join(err, b.daemon.stop())
		}
	}
	if err := b.session.start(ctx); err != nil {
		if b.daemon != nil {
			return errors.Join(err, b.daemon.stop())
		}
		return err
	}
	b.quietly(ctx, "start_session failed (continuing anonymous)", "start_session", map[string]any{"session": b.label})
	if b.session.started.Load() {
		if edge := b.config.GetInt(cuconfig.MaxImageDimension); edge > 0 {
			b.quietly(ctx, "set_config(max_image_dimension) failed", "set_config", map[string]any{"max_image_dimension": edge, "session": b.label})
		}
		if b.hideCursor() {
			b.quietly(ctx, "set_agent_cursor_enabled failed", "set_agent_cursor_enabled", map[string]any{"enabled": false, "cursor_id": b.label,
				"session": b.label})
		}
	}
	return nil
}

// prepare checks the driver binary and its runtime contract before the transport opens. Sandboxed desktop images bundle their own
// cua-driver and the user's computer has its own, so only a driver on this computer needs installation and contract checks.
func (b *Backend) prepare(ctx context.Context) error {
	if b.session.remote != nil {
		return nil
	}
	sandboxed, _, err := b.driver.Sandboxed(ctx, b.config)
	if err != nil || sandboxed != nil {
		return err
	}
	override := b.driver.Override(b.config) != ""
	if !override {
		if _, err := b.driver.packages.Ensure(ctx, b.config, cupackages.CuaDriver, packages.Ensuring{}); err != nil {
			return err
		}
	}
	c, err := b.driver.Contract(ctx, b.config, "")
	if err != nil {
		return err
	}
	if !c.Ready {
		hint := "Update it on the cua-driver page in /programs, or select Check there to reinstall it."
		if override {
			hint = "Update the binary selected by " + cuconfig.DriverCommandEnv + " or remove that override."
		}
		return fmt.Errorf("cua-driver is not ready: %s. %s", cmp.Or(c.Reason, "runtime contract is incomplete"), hint)
	}
	return nil
}

// hideCursor reports whether to turn the agent cursor overlay off for this session. The platform defaults describe this computer, so
// on the user's computer only an explicit Overlay setting applies.
func (b *Backend) hideCursor() bool {
	if b.session.remote == nil {
		return b.driver.noOverlay(b.config)
	}
	hide, _ := overlayChoice(b.config)
	return hide
}

// Stop ends the driver session, closes the client, and stops any private daemon.
func (b *Backend) Stop() error {
	if b.session.started.Load() && b.session.reachable() {
		b.quietly(context.Background(), "end_session failed (continuing teardown)", "end_session", map[string]any{"session": b.label})
	}
	b.session.stop()
	if b.daemon != nil {
		return b.daemon.stop()
	}
	return nil
}

// quietly invokes a driver tool and logs any failure at debug level.
func (b *Backend) quietly(ctx context.Context, what, name string, args map[string]any) {
	out, err := b.session.call(ctx, name, args, 30*time.Second)
	if err != nil {
		log.Debug().Msgf("cua-driver %s: %v", what, err)
	} else if out.IsError && name != "start_session" && name != "end_session" {
		log.Debug().Msgf("cua-driver %s: %s", what, out.text())
	}
}

// clear resets the active target window and element tokens to prevent misrouting input after a failed lookup.
func (b *Backend) clear() {
	b.pid, b.window, b.app = nil, nil, ""
	b.tokens = map[int]string{}
}

func (b *Backend) target(w map[string]any) {
	pid, _ := whole(w["pid"])
	window, _ := whole(w["window_id"])
	b.pid, b.window = &pid, &window
	b.tokens = map[int]string{}
}

func refuse(action, message string) *Action {
	return &Action{Action: action, Message: message, Meta: map[string]any{}}
}

func refuseCoded(action, message, code, delivery string) *Action {
	a := refuse(action, message)
	a.Code = &code
	if delivery != "" {
		a.Delivery = &delivery
	}
	return a
}

// action executes a driver tool call with the active element token and session label, returning its parsed Action verdict.
func (b *Backend) action(ctx context.Context, name string, args map[string]any, label bool) *Action {
	if index, ok := args["element_index"].(int); ok {
		// Strict token-only schemas drop element_index entirely, so sending both gets the action rejected before it runs.
		tokenOnly := b.session.takes(name, "element_token") && !b.session.takes(name, "element_index")
		token := b.tokens[index]
		switch {
		case token != "" && (b.session.takes(name, "element_token") || b.session.supports("accessibility.element_tokens", name)):
			args["element_token"] = token
			if tokenOnly {
				delete(args, "element_index")
			}
		case tokenOnly:
			// A token-only schema never accepts a bare index either, so an index without a token from the latest capture cannot succeed.
			return refuseCoded(name, fmt.Sprintf("element %d has no token from the latest capture. Call capture first.", index), "stale_element", "")
		}
	}
	if _, has := args["session"]; label && !has {
		args["session"] = b.label
	}
	out, err := b.session.call(ctx, name, args, 30*time.Second)
	if err != nil {
		log.Error().Err(err).Msgf("cua-driver %s call failed", name)
		return refuse(name, "cua-driver error: "+err.Error())
	}
	message := ""
	data, _ := out.Data.(map[string]any)
	if text, ok := out.Data.(string); ok {
		message = text
	} else if data != nil {
		message = show(cmp.Or(data["message"], any("")))
	}
	if message == "" && out.Structured != nil {
		message = show(cmp.Or(out.Structured["message"], any("")))
	}
	meta := map[string]any{}
	maps.Copy(meta, data)
	maps.Copy(meta, out.Structured)
	var delivery *string
	if mode, ok := args["delivery_mode"].(string); ok {
		delivery = &mode
	}
	return verdict(name, !out.IsError, message, meta, out.Structured, delivery)
}

// verdict builds an Action from the driver's structured reply and flattened metadata.
func verdict(name string, ok bool, message string, meta, structured map[string]any, delivery *string) *Action {
	raw := func(key string) any {
		if v, has := structured[key]; has {
			return v
		}
		return meta[key]
	}
	boolean := func(v any) *bool {
		if b, ok := v.(bool); ok {
			return &b
		}
		return nil
	}
	text := func(v any) *string {
		if s, ok := v.(string); ok {
			return &s
		}
		return nil
	}
	code := raw("code")
	if s, _ := code.(string); s == "" {
		code = raw("reason_code")
	}
	escalation, _ := raw("escalation").(map[string]any)
	return &Action{OK: ok, Action: name, Message: message, Meta: meta, Verified: boolean(raw("verified")), Effect: text(raw("effect")),
		Escalation: escalation, Path: text(raw("path")), Degraded: boolean(raw("degraded")), Delivery: delivery, Code: text(code)}
}

// BringToFront raises a window so foreground input can reach it. The tool is a native focus operation outside any session, so no
// session label is sent.
func (b *Backend) BringToFront(ctx context.Context, pid int, window *int) *Action {
	args := map[string]any{"pid": pid}
	if window != nil {
		args["window_id"] = *window
	}
	return b.action(ctx, "bring_to_front", args, false)
}

// SetCursor shows or hides the agent cursor overlay, naming the cursor when id is set.
func (b *Backend) SetCursor(ctx context.Context, enabled bool, id string) *Action {
	args := map[string]any{"enabled": enabled}
	if id != "" {
		args["cursor_id"] = id
	}
	return b.action(ctx, "set_agent_cursor_enabled", args, true)
}

// SetConfig sets cua-driver configuration keys such as max_image_dimension. The driver validates the keys.
func (b *Backend) SetConfig(ctx context.Context, values map[string]any) *Action {
	return b.action(ctx, "set_config", maps.Clone(values), true)
}

// Call invokes any cua-driver tool by name, for tools this backend does not wrap. The backend's session label is added unless args
// already names a session, and a zero timeout means 30 seconds.
func (b *Backend) Call(ctx context.Context, name string, args map[string]any, timeout time.Duration) (*Result, error) {
	payload := maps.Clone(args)
	if payload == nil {
		payload = map[string]any{}
	}
	if _, has := payload["session"]; !has {
		payload["session"] = b.label
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return b.session.call(ctx, name, payload, timeout)
}

// Aliases and patterns for full-screen capture, desktop-shell targets, and window titles.
var (
	fullScreen      = []string{"screen", "fullscreen", "full screen", "all"}
	desktopWindows  = []string{"progman", "workerw", "program manager", "shell_traywnd", "taskbar", "finder", "desktop", "dock"}
	desktopBackdrop = []string{"progman", "workerw", "program manager", "finder", "desktop"}
	// windowTitle takes the quoted title of the AXWindow line in an accessibility tree.
	windowTitle = lazyRegexp(`AXWindow[\s\p{Zs}]+"([^"]+)"`)
	// appPid takes the app name and process ID from a line written as name (pid N).
	appPid = lazyRegexp(`(.+?)[\s\p{Zs}]+\(pid[\s\p{Zs}]+([0-9]+)\)`)
)

const (
	noDesktopWindow = "<no desktop or shell window found for app=%s. cua-driver captures one window at a time and does not support " +
		"full-virtual-desktop or per-monitor capture. Call list_apps or capture(app='<AppName>') to target a specific window instead. On Windows " +
		"the taskbar is 'Shell_TrayWnd' and the desktop is 'Progman'.>"
	noAppMatch = "<no on-screen window matched app=%s. Call list_apps to see available app names or bundle IDs (macOS reports localized names, such as " +
		"'計算機' instead of 'Calculator', and some Linux or Qt apps only resolve via list_apps metadata)>"
	noDesktopImage = "<get_desktop_state did not return an image. The driver may predate desktop capture support, so try capture(app='<AppName>') for a " +
		"specific window>"
	fullScreenNote = "full-screen capture does not include interactable elements. To act on what you see, call capture(app='<AppName>') for that app's " +
		"clickable element list, or capture(app='desktop') for the desktop shell (wallpaper icons and taskbar) with elements"
	noTarget         = "No active window. Call capture() first."
	noFront          = "The connected cua-driver does not advertise the standalone bring_to_front tool."
	noForegroundMode = "The connected cua-driver action schema does not accept delivery_mode, so foreground delivery is unavailable. Use another " +
		"verified rung without assuming the reported package version describes the live schema."
)

// field returns the formatted value of w[key], or def if absent.
func field(w map[string]any, key, def string) string {
	if v, has := w[key]; has {
		return show(v)
	}
	return def
}

// selfWindow reports whether w belongs to cua-driver itself regardless of app name punctuation or spacing.
func selfWindow(w map[string]any) bool {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(field(w, "app_name", ""))) {
		if !unicode.IsSpace(r) && r != '_' && r != '-' {
			b.WriteRune(r)
		}
	}
	return b.String() == "cuadriver"
}

// pick selects the best target window from a front-to-back list, preferring on-screen non-driver windows and falling back to X11
// _NET_ACTIVE_WINDOW on Linux when z-order is flat.
func (b *Backend) pick(windows []map[string]any, requested, exact bool) map[string]any {
	var pool []map[string]any
	for _, w := range windows {
		if w["off_screen"] != true {
			pool = append(pool, w)
		}
	}
	if !exact {
		if external := slices.DeleteFunc(slices.Clone(pool), selfWindow); len(external) > 0 {
			pool = external
		}
	}
	// The Linux heuristics read this computer's X11 state, which says nothing about the user's own computer.
	if !exact && !requested && b.session.remote == nil && b.driver.Linux(b.config) {
		if real := slices.DeleteFunc(slices.Clone(pool), func(w map[string]any) bool { return !realWindow(w) }); len(real) > 0 {
			pool = real
		}
		if len(pool) > 0 && zUninformative(pool) {
			if active, ok := b.activeWindow(); ok {
				for _, w := range pool {
					if id, ok := w["window_id"].(int); ok && int64(id) == active {
						return w
					}
				}
			}
		}
	}
	if len(pool) > 0 {
		return pool[0]
	}
	return windows[0]
}

// activeWindow queries _NET_ACTIVE_WINDOW for the display targeted by the driver, running inside the sandbox if needed.
func (b *Backend) activeWindow() (int64, bool) {
	ctx := context.Background()
	argv, env := []string{"xprop", "-root", "_NET_ACTIVE_WINDOW"}, b.driver.Env(b.config)
	if b.driver.Desktop.InSandbox(b.config) {
		command, local, err := b.driver.Desktop.Command(ctx, b.config, argv, nil, "run xprop", false)
		if err != nil || command == nil {
			return 0, false
		}
		argv, env = command, local
	} else if !linux || env["DISPLAY"] == "" {
		return 0, false
	}
	out, err := run(ctx, argv, 5*time.Second, env, nil)
	if err != nil || out.code != 0 {
		return 0, false
	}
	return xpropActive(out.stdout)
}

// locked reports whether the Linux graphical session is locked according to loginctl, returning false, false if unknown.
func locked() (bool, bool) {
	if !linux {
		return false, false
	}
	out, err := run(context.Background(), []string{"loginctl", "list-sessions", "--no-legend"}, 2*time.Second, nil, nil)
	if err != nil {
		return false, false
	}
	var seats []string
	for _, line := range strings.Split(out.stdout, "\n") {
		if f := strings.Fields(line); len(f) >= 2 && strings.Contains(line, "seat") {
			seats = append(seats, f[0])
		}
	}
	if out.code != 0 || len(seats) == 0 {
		return false, false
	}
	for _, s := range seats {
		shown, err := run(context.Background(), []string{"loginctl", "show-session", s, "-p", "LockedHint"}, 2*time.Second, nil, nil)
		if err != nil {
			return false, false
		}
		if strings.Contains(shown.stdout, "LockedHint=no") {
			return false, true
		}
	}
	return true, true
}

// emptyDiscovery returns a diagnostic message explaining why no windows were found.
func (b *Backend) emptyDiscovery() string {
	if b.session.remote != nil {
		return "Window discovery did not find any windows on the user's computer. Ask the user to wake or unlock their screen."
	}
	if lock, known := locked(); known && lock {
		return "The desktop session is locked (loginctl LockedHint=yes), which hides the windows and freezes the apps. Unlock the screen."
	}
	if linux && !b.driver.Desktop.InSandbox(b.config) && b.driver.Display(b.config) == "" {
		return "No DISPLAY is set, so X11 and XWayland can't be reached from this process."
	}
	if darwin {
		return "Window discovery did not find any windows. On macOS, this usually means no display is active (for example, a headless Mac or " +
			"asleep panel). Wake the display or attach a monitor or HDMI dummy plug, then run Health in /computer."
	}
	return "Window discovery did not find any windows. Run Health in /computer to check display and accessibility status."
}

// disarm clears the active target if err is non-nil and returns err.
func (b *Backend) disarm(err error) error {
	if err != nil {
		b.clear()
	}
	return err
}

func (b *Backend) failedCapture(mode, message string) *Capture {
	b.clear()
	return &Capture{Mode: mode, Title: message}
}

// captureCall invokes a capture tool and disarms the target if the transport or driver returns an error.
func (b *Backend) captureCall(ctx context.Context, name string, args map[string]any) (*Result, error) {
	out, err := b.session.call(ctx, name, args, 30*time.Second)
	if err != nil {
		return nil, b.disarm(err)
	}
	if out.IsError {
		message := "cua-driver " + name + " failed"
		if text, ok := out.Data.(string); ok && text != "" {
			message += ": " + text
		}
		return nil, b.disarm(errors.New(message))
	}
	return out, nil
}

// refetch retries a capture tool via the CLI transport after an empty MCP response.
func (b *Backend) refetch(ctx context.Context, name string, args map[string]any, timeout time.Duration, what, warning string) *Result {
	log.Warn().Msg(warning)
	out, err := b.session.viaCLI(ctx, name, args, timeout)
	if err != nil {
		log.Error().Msgf("cua-driver CLI re-fetch for %s failed: %v", what, err)
		return nil
	}
	if !out.IsError {
		return out
	}
	if name == "list_windows" {
		log.Error().Msg("cua-driver CLI re-fetch for list_windows returned an error")
	}
	b.clear()
	return nil
}

func (b *Backend) fetch(ctx context.Context, name string, args map[string]any, timeout time.Duration, what string, empty func(*Result) bool,
	warning string) (*Result, error) {
	out, err := b.captureCall(ctx, name, args)
	if err != nil {
		return nil, err
	}
	if empty(out) {
		if again := b.refetch(ctx, name, args, timeout, what, warning); again != nil && !empty(again) {
			return again, nil
		}
	}
	return out, nil
}

// sortedWindows extracts and sorts list_windows rows front-to-back by z_index, preserving driver order on ties.
func sortedWindows(e *Result) []map[string]any {
	rows := ingest(windowsOf(e))
	slices.SortStableFunc(rows, func(a, b map[string]any) int { return cmpFloat(zValue(b["z_index"]), zValue(a["z_index"])) })
	return rows
}

func cmpFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// ListWindows returns on-screen windows front-to-back, falling back to CLI if MCP returns an empty list.
func (b *Backend) ListWindows(ctx context.Context) ([]map[string]any, error) {
	out, err := b.fetch(ctx, "list_windows", map[string]any{"on_screen_only": true, "session": b.label}, 20*time.Second, "list_windows",
		func(e *Result) bool { return len(sortedWindows(e)) == 0 }, "cua-driver list_windows returned no windows over MCP; retrying over CLI")
	if err != nil {
		return nil, err
	}
	return sortedWindows(out), nil
}

// match filters windows by exact app name, list_apps metadata (bundle ID, name, PID), partial name, or title for unnamed windows.
func (b *Backend) match(ctx context.Context, windows []map[string]any, app string) []map[string]any {
	wanted := strings.ToLower(strings.TrimSpace(app))
	name := func(w map[string]any) string { return strings.ToLower(field(w, "app_name", "")) }
	var exact []map[string]any
	for _, w := range windows {
		if wanted != "" && wanted == strings.TrimSpace(name(w)) {
			exact = append(exact, w)
		}
	}
	if wanted == "" || len(exact) > 0 {
		return exact
	}
	apps, err := b.ListApps(ctx)
	if err != nil {
		log.Debug().Msgf("computer_use list_apps fallback failed for '%s': %v", app, err)
	}
	exactPids, partialPids := map[int]bool{}, map[int]bool{}
	for _, raw := range apps {
		a, _ := raw.(map[string]any)
		pid, ok := positive(a["pid"])
		if !ok || a["running"] == false {
			continue
		}
		aliases := map[string]bool{}
		for _, k := range []string{"bundle_id", "bundleId", "name", "app_name", "display_name"} {
			if v, ok := a[k].(string); ok && strings.TrimSpace(v) != "" {
				aliases[strings.ToLower(strings.TrimSpace(v))] = true
			}
		}
		if aliases[wanted] {
			exactPids[pid] = true
			continue
		}
		for alias := range aliases {
			if strings.Contains(alias, wanted) {
				partialPids[pid] = true
				break
			}
		}
	}
	in := func(w map[string]any, set map[int]bool) bool {
		pid, ok := w["pid"].(int)
		return ok && set[pid]
	}
	for _, tier := range []func(map[string]any) bool{
		func(w map[string]any) bool { return in(w, exactPids) },
		func(w map[string]any) bool { return strings.Contains(name(w), wanted) },
		func(w map[string]any) bool { return in(w, partialPids) },
		func(w map[string]any) bool {
			return strings.TrimSpace(name(w)) == "" && strings.Contains(strings.ToLower(field(w, "title", "")), wanted)
		},
	} {
		var matched []map[string]any
		for _, w := range windows {
			if tier(w) {
				matched = append(matched, w)
			}
		}
		if len(matched) > 0 {
			return matched
		}
	}
	return nil
}

func isDesktop(w map[string]any, names []string) bool {
	hay := strings.ToLower(field(w, "app_name", "") + " " + field(w, "title", ""))
	return slices.ContainsFunc(names, func(n string) bool { return strings.Contains(hay, n) })
}

// candidates resolves candidate windows for a capture, returning a failed Capture with a diagnostic message if none match.
func (b *Backend) candidates(ctx context.Context, mode, app string, pid, window *int) ([]map[string]any, *Capture, error) {
	if pid != nil || window != nil {
		if pid == nil || window == nil {
			return nil, b.failedCapture(mode, "<capture targeting requires both pid and window_id>"), nil
		}
		if *pid <= 0 || *window <= 0 {
			return nil, b.failedCapture(mode, "<capture targeting requires positive integer pid and window_id>"), nil
		}
		return []map[string]any{{"app_name": app, "pid": *pid, "window_id": *window, "off_screen": false, "title": "", "z_index": 0.0}}, nil, nil
	}
	windows, err := b.ListWindows(ctx)
	if err != nil {
		return nil, nil, b.disarm(err)
	}
	if len(windows) == 0 {
		return nil, b.failedCapture(mode, b.emptyDiscovery()), nil
	}
	if app == "" {
		return windows, nil, nil
	}
	if strings.ToLower(strings.TrimSpace(app)) == "desktop" {
		var desktop []map[string]any
		for _, w := range windows {
			if isDesktop(w, desktopWindows) {
				desktop = append(desktop, w)
			}
		}
		slices.SortStableFunc(desktop, func(x, y map[string]any) int {
			switch xb, yb := isDesktop(x, desktopBackdrop), isDesktop(y, desktopBackdrop); {
			case xb && !yb:
				return -1
			case yb && !xb:
				return 1
			}
			return 0
		})
		if len(desktop) == 0 {
			return nil, b.failedCapture(mode, fmt.Sprintf(noDesktopWindow, "'"+app+"'")), nil
		}
		return desktop, nil, nil
	}
	if matched := b.match(ctx, windows, app); len(matched) > 0 {
		return matched, nil, nil
	}
	return nil, b.failedCapture(mode, fmt.Sprintf(noAppMatch, "'"+app+"'")), nil
}

// stateArgs builds arguments for get_window_state using the current target and configured max_elements limit. Drivers whose
// schema accepts tree_format "elements" are asked for it, since newer drivers default to compact Markdown without tokens or frames.
func (b *Backend) stateArgs() map[string]any {
	args := map[string]any{"pid": deref(b.pid), "window_id": deref(b.window), "session": b.label}
	if limit := max(b.config.GetInt(cuconfig.AXMaxElements), 0); limit != 0 {
		args["max_elements"] = limit
	}
	if b.session.accepts("get_window_state", "tree_format", "elements") {
		args["tree_format"] = "elements"
	}
	return args
}

func deref(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// treeOf extracts the accessibility tree text and window title from a get_window_state result, preferring the structured title.
func treeOf(e *Result) (string, string) {
	data, _ := e.Data.(string)
	_, tree, _ := strings.Cut(data, "\n")
	if title, ok := e.Structured["window_title"].(string); ok && title != "" {
		return tree, title
	}
	if m := windowTitle().FindStringSubmatch(tree); m != nil {
		return tree, m[1]
	}
	return tree, ""
}

// emptyState reports whether a get_window_state result carries neither a screenshot nor any element. Modern drivers put the payload in
// structuredContent with no Markdown tree, which is not empty.
func emptyState(e *Result) bool {
	tree, _ := treeOf(e)
	elements, _ := e.Structured["elements"].([]any)
	shot, _ := e.Structured["screenshot_png_b64"].(string)
	return len(e.Images) == 0 && len(elements) == 0 && shot == "" && len(treeElements(tree)) == 0
}

// vision captures a screenshot-only view, trying screenshot, then get_window_state over MCP, then CLI fallback.
func (b *Backend) vision(ctx context.Context) (string, string, string, error) {
	image, mime, title := "", "", ""
	if b.session.has("screenshot") || !b.session.discovered() {
		out, err := b.captureCall(ctx, "screenshot", map[string]any{"window_id": deref(b.window), "format": "jpeg", "quality": 85, "session": b.label})
		if err != nil {
			return "", "", "", err
		}
		image, mime = imageOf(out)
	}
	// The element tree is discarded here, so keep the driver's compact default format.
	args := b.stateArgs()
	delete(args, "tree_format")
	if image == "" {
		out, err := b.captureCall(ctx, "get_window_state", args)
		if err != nil {
			return "", "", "", err
		}
		image, mime = imageOf(out)
		_, title = treeOf(out)
	}
	if image == "" {
		if out := b.refetch(ctx, "get_window_state", args, 30*time.Second, "vision screenshot",
			fmt.Sprintf("cua-driver vision capture returned no image over MCP (window_id=%s); retrying over CLI",
				show(deref(b.window)))); out != nil &&
			len(out.Images) > 0 {
			image, mime = out.Images[0], "image/png"
		}
	}
	return image, mime, title, nil
}

// state fetches the accessibility tree and screenshot for the target, caching element tokens for subsequent input.
func (b *Backend) state(ctx context.Context) (string, string, []Element, string, error) {
	out, err := b.fetch(ctx, "get_window_state", b.stateArgs(), 30*time.Second, "get_window_state", emptyState,
		fmt.Sprintf("cua-driver get_window_state returned empty over MCP (pid=%s window_id=%s); retrying over CLI",
			show(deref(b.pid)), show(deref(b.window))))
	if err != nil {
		return "", "", nil, "", err
	}
	tree, title := treeOf(out)
	elements := []Element{}
	if listed, ok := out.Structured["elements"].([]any); ok && len(listed) > 0 {
		elements = structuredElements(listed)
	} else if tree != "" {
		elements = treeElements(tree)
	}
	// Element-only replies omit the Markdown that carries the title, so fall back to the window element's label.
	if title == "" {
		if at := slices.IndexFunc(elements, func(e Element) bool { return e.Role == "AXWindow" }); at >= 0 {
			title = elements[at].Label
		}
	}
	b.tokens = map[int]string{}
	for _, e := range elements {
		if e.Token != "" {
			b.tokens[e.Index] = e.Token
		}
	}
	image, mime := imageOf(out)
	return image, mime, elements, title, nil
}

// Capture captures the frontmost, matching app, or specified window in som, ax, or vision mode and sets it as the input target. A
// non-nil pid or window requests an exact target, which needs both as positive integers; callers drop filler values first.
func (b *Backend) Capture(ctx context.Context, mode, app string, pid, window *int) (*Capture, error) {
	exact := pid != nil || window != nil
	if !exact && slices.Contains(fullScreen, strings.ToLower(strings.TrimSpace(app))) {
		return b.fullScreen(ctx, mode)
	}
	windows, failed, err := b.candidates(ctx, mode, app, pid, window)
	if err != nil || failed != nil {
		return failed, err
	}
	target := b.pick(windows, app != "", exact)
	b.target(target)
	name, _ := target["app_name"].(string)
	if app != "" || b.app == "" {
		b.app = cmp.Or(name, app)
	}
	var image, mime, title string
	elements := []Element{}
	if mode == "vision" {
		image, mime, title, err = b.vision(ctx)
	} else {
		image, mime, elements, title, err = b.state(ctx)
	}
	if err != nil {
		return nil, err
	}
	c := &Capture{Mode: mode, Image: image, Mime: mime, Elements: elements, App: name, Title: title}
	if image != "" {
		c.Bytes, c.Width, c.Height = metrics(image, 0, 0)
	}
	if mode != "vision" {
		c.AXMax, _ = b.stateArgs()["max_elements"].(int)
	}
	return c, nil
}

// fullScreen captures the composited desktop via get_desktop_state, temporarily switching capture_scope to desktop.
func (b *Backend) fullScreen(ctx context.Context, mode string) (*Capture, error) {
	b.clear()
	previous := ""
	if out, err := b.session.call(ctx, "get_config", map[string]any{"session": b.label}, 10*time.Second); err != nil {
		log.Debug().Msgf("cua-driver get_config before full-screen capture failed: %v", err)
	} else if scope, ok := out.Structured["capture_scope"].(string); ok {
		previous = scope
	}
	scope := func(value string) error {
		_, err := b.session.call(ctx, "set_config", map[string]any{"key": "capture_scope", "value": value, "session": b.label}, 10*time.Second)
		return err
	}
	out, err := func() (*Result, error) {
		defer func() {
			if previous != "" && previous != "desktop" {
				if err := scope(previous); err != nil {
					log.Debug().Msgf("cua-driver restore capture_scope failed: %v", err)
				}
			}
		}()
		if previous != "desktop" {
			if err := scope("desktop"); err != nil {
				return nil, err
			}
		}
		return b.captureCall(ctx, "get_desktop_state", map[string]any{"session": b.label})
	}()
	if err != nil {
		return nil, err
	}
	image, mime := imageOf(out)
	if image == "" {
		return b.failedCapture(mode, noDesktopImage), nil
	}
	dim := func(keys ...string) int {
		for _, k := range keys {
			if n, ok := whole(out.Structured[k]); ok && n != 0 {
				return n
			}
		}
		return 0
	}
	c := &Capture{Mode: "vision", Image: image, Mime: mime, Elements: []Element{}, App: "screen", Title: "Full screen (composited)", Note: fullScreenNote}
	c.Bytes, c.Width, c.Height = metrics(image, dim("screenshot_width", "screen_width"), dim("screenshot_height", "screen_height"))
	return c, nil
}

// ListApps returns running applications from structured output, window metadata, or text-line fallback.
func (b *Backend) ListApps(ctx context.Context) ([]any, error) {
	out, err := b.session.call(ctx, "list_apps", map[string]any{"session": b.label}, 30*time.Second)
	if err != nil {
		return nil, err
	}
	data, _ := out.Data.(map[string]any)
	for _, candidate := range []any{out.Structured["apps"], out.Data, data["apps"], appsOf(windowsOf(out))} {
		if apps, ok := candidate.([]any); ok && len(apps) > 0 {
			return apps, nil
		}
	}
	text, _ := out.Data.(string)
	apps := []any{}
	named := appPid()
	for _, line := range strings.Split(text, "\n") {
		if m := named.FindStringSubmatch(line); m != nil {
			pid, _ := strconv.Atoi(m[2])
			apps = append(apps, map[string]any{"name": strings.TrimSpace(m[1]), "pid": pid})
		}
	}
	return apps, nil
}

// FocusApp targets an application's front window, optionally raising it with bring_to_front.
func (b *Backend) FocusApp(ctx context.Context, app string, raise bool) (*Action, error) {
	windows, err := b.ListWindows(ctx)
	if err != nil {
		return nil, b.disarm(err)
	}
	matched := b.match(ctx, windows, app)
	if len(matched) == 0 {
		b.clear()
		return refuse("focus_app", fmt.Sprintf("No on-screen window found for app '%s'.", app)), nil
	}
	b.target(matched[0])
	name, _ := matched[0]["app_name"].(string)
	b.app = cmp.Or(name, app)
	if !raise {
		return &Action{OK: true, Action: "focus_app", Meta: map[string]any{}, Message: fmt.Sprintf("Targeted %s (pid %s, window %s) without raising window.",
			name, show(deref(b.pid)), show(deref(b.window)))}, nil
	}
	if !b.session.has("bring_to_front") {
		return refuseCoded("focus_app", noFront, "bring_to_front_unsupported", ""), nil
	}
	focused := b.BringToFront(ctx, *b.pid, b.window)
	if focused.OK {
		focused.Action = "focus_app"
		focused.Meta["target_selected"] = true
	}
	return focused, nil
}

// inputArgs constructs base target arguments for an input action, or returns a refusal if no target is active.
func (b *Backend) inputArgs(action string, window bool) (*Action, map[string]any) {
	if b.pid == nil || window && b.window == nil {
		return refuse(action, noTarget), nil
	}
	args := map[string]any{"pid": *b.pid}
	if window {
		args["window_id"] = *b.window
	}
	return nil, args
}

// address applies the first matching target selector (element or coordinate) and window_id, or returns a refusal.
func (b *Backend) address(tool string, args map[string]any, forms []struct {
	what  string
	extra func() map[string]any
}, missing string) *Action {
	for _, form := range forms {
		if form.extra == nil {
			continue
		}
		if b.window == nil {
			return refuse(tool, "No active window_id for "+form.what+".")
		}
		maps.Copy(args, form.extra())
		args["window_id"] = *b.window
		return nil
	}
	if missing != "" {
		return refuse(tool, missing)
	}
	return nil
}

type form = struct {
	what  string
	extra func() map[string]any
}

func fixed(m map[string]any) func() map[string]any { return func() map[string]any { return m } }

// deliver executes an input action with background or foreground delivery, calling bring_to_front first if requested.
func (b *Backend) deliver(ctx context.Context, action string, args map[string]any, d Delivery) *Action {
	switch d.Mode {
	case "", "background":
	case "foreground":
		if !b.session.takes(action, "delivery_mode") {
			return refuseCoded(action, noForegroundMode, "foreground_unsupported", "foreground")
		}
		args["delivery_mode"] = "foreground"
	default:
		return refuseCoded(action, fmt.Sprintf("unknown delivery_mode '%s'. Use background or foreground.", d.Mode), "bad_delivery_mode", "")
	}
	if d.Front {
		switch {
		case d.Mode != "foreground":
			return refuseCoded(action, "bring_to_front requires delivery_mode='foreground'.", "bring_to_front_requires_foreground", "")
		case !b.session.has("bring_to_front"):
			return refuseCoded(action, noFront, "bring_to_front_unsupported", "foreground")
		case b.pid == nil || b.window == nil:
			return refuseCoded(action, "Capture an exact target before requesting persistent foreground focus.", "bring_to_front_target_required",
				"foreground")
		}
		if focused := b.BringToFront(ctx, *b.pid, b.window); !focused.OK {
			return focused
		}
	}
	result := b.action(ctx, action, args, true)
	if d.Front {
		result.Meta["foreground_focus"] = map[string]any{"invoked": true, "tool": "bring_to_front"}
	}
	return result
}

// Click performs a single or double mouse click on an element index or coordinate.
func (b *Backend) Click(ctx context.Context, c Click) *Action {
	refusal, args := b.inputArgs("click", false)
	if refusal != nil {
		return refusal
	}
	button := strings.ToLower(cmp.Or(c.Button, "left"))
	if button != "left" && button != "right" && button != "middle" {
		return refuse("click", fmt.Sprintf("unknown button '%s'. Use left, right or middle.", c.Button))
	}
	tool := "click"
	if c.Count == 2 {
		tool = "double_click"
	}
	args["button"] = button
	forms := []form{{what: "element_index click"}, {what: "coordinate click"}}
	if c.Element != nil {
		forms[0].extra = fixed(map[string]any{"element_index": *c.Element})
	}
	if c.X != nil && c.Y != nil {
		forms[1].extra = fixed(map[string]any{"x": *c.X, "y": *c.Y})
	}
	refusal = b.address(tool, args, forms, "click requires element= or x/y.")
	if len(c.Modifiers) > 0 {
		args["modifier"] = c.Modifiers
	}
	if refusal != nil {
		return refusal
	}
	return b.deliver(ctx, tool, args, c.Delivery)
}

// Drag drags between two element indices or two coordinate pairs.
func (b *Backend) Drag(ctx context.Context, d Drag) *Action {
	refusal, args := b.inputArgs("drag", false)
	if refusal != nil {
		return refusal
	}
	forms := []form{{what: "element-based drag"}, {what: "coordinate drag"}}
	if d.From != nil && d.To != nil {
		forms[0].extra = fixed(map[string]any{"from_element": *d.From, "to_element": *d.To})
	}
	if d.FromXY != nil && d.ToXY != nil {
		forms[1].extra = fixed(map[string]any{"from_x": d.FromXY[0], "from_y": d.FromXY[1], "to_x": d.ToXY[0], "to_y": d.ToXY[1]})
	}
	if refusal := b.address("drag", args, forms, "drag requires from_element/to_element or from_coordinate/to_coordinate."); refusal != nil {
		return refusal
	}
	return b.deliver(ctx, "drag", args, d.Delivery)
}

// Scroll scrolls by 1 to 50 wheel ticks at an element or coordinate.
func (b *Backend) Scroll(ctx context.Context, s Scroll) *Action {
	refusal, args := b.inputArgs("scroll", false)
	if refusal != nil {
		return refusal
	}
	args["direction"], args["amount"] = s.Direction, max(1, min(50, s.Amount))
	forms := []form{{what: "element scroll"}, {what: "coordinate scroll"}}
	if s.Element != nil && b.window != nil {
		forms[0].extra = fixed(map[string]any{"element_index": *s.Element})
	}
	if s.X != nil && s.Y != nil {
		x, y := *s.X, *s.Y
		forms[1].extra = func() map[string]any {
			if b.session.supports("input.scroll.coordinates", "scroll") {
				return map[string]any{"x": x, "y": y}
			}
			return map[string]any{}
		}
	}
	if refusal := b.address("scroll", args, forms, ""); refusal != nil {
		return refusal
	}
	return b.deliver(ctx, "scroll", args, s.Delivery)
}

// Type types text into the active target window.
func (b *Backend) Type(ctx context.Context, text string, d Delivery) *Action {
	refusal, args := b.inputArgs("type_text", true)
	if refusal != nil {
		return refusal
	}
	args["text"] = text
	return b.deliver(ctx, "type_text", args, d)
}

// Key presses a single key or modifier combination in the active target window.
func (b *Backend) Key(ctx context.Context, keys string, d Delivery) *Action {
	refusal, args := b.inputArgs("key", true)
	if refusal != nil {
		return refusal
	}
	key, modifiers := keyCombo(keys)
	if key == "" {
		return refuse("key", fmt.Sprintf("Could not parse key from '%s'.", keys))
	}
	if len(modifiers) > 0 {
		args["keys"] = append(modifiers, key)
		return b.deliver(ctx, "hotkey", args, d)
	}
	args["key"] = key
	return b.deliver(ctx, "press_key", args, d)
}

// SetValue sets an element's value via the accessibility API.
func (b *Backend) SetValue(ctx context.Context, value string, element *int) *Action {
	refusal, args := b.inputArgs("set_value", true)
	if refusal != nil {
		return refusal
	}
	if element == nil {
		return refuse("set_value", "set_value requires element= (element index).")
	}
	args["element_index"], args["value"] = *element, value
	return b.action(ctx, "set_value", args, true)
}

// Wait pauses for the requested duration, clamped to 0..30 seconds, and reports the time actually waited.
func (b *Backend) Wait(ctx context.Context, seconds float64) *Action {
	start := time.Now()
	timer := time.NewTimer(time.Duration(max(0, min(seconds, 30)) * float64(time.Second)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
	return &Action{OK: true, Action: "wait", Message: fmt.Sprintf("waited %.2fs", time.Since(start).Seconds()), Meta: map[string]any{}}
}
