package tools

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
	cuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/drivers"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum number of elements returned inline per capture.
const maxElements = 100

// spec defines a computer_use action handler and its targeting/approval requirements.
type spec struct {
	run         func(c *call) (any, error)
	input       bool
	destructive bool
}

// Supported computer_use actions keyed by action name, built on first use.
var actions = sync.OnceValue(func() map[string]spec {
	click := func(button string, count int) func(c *call) (any, error) {
		return func(c *call) (any, error) { return c.click(button, count) }
	}
	in := func(run func(c *call) (any, error)) spec { return spec{run: run, input: true, destructive: true} }
	return map[string]spec{
		"click": in(click("", 1)), "double_click": in(click("", 2)), "right_click": in(click("right", 1)), "middle_click": in(click("middle", 1)),
		"drag": in((*call).drag), "scroll": in((*call).scroll),
		"type":      in(func(c *call) (any, error) { return c.backend.Type(c.ctx, text(c.args, "text", ""), c.delivery), nil }),
		"key":       in(func(c *call) (any, error) { return c.backend.Key(c.ctx, text(c.args, "keys", ""), c.delivery), nil }),
		"set_value": in((*call).setValue),
		"focus_app": {run: (*call).focusApp, destructive: true},
		"capture":   {run: (*call).capture},
		"wait": {run: func(c *call) (any, error) {
			seconds, err := number(arg(c.args, "seconds", 1.0))
			if err != nil {
				return nil, err
			}
			return tools.JSON(payload(c.backend.Wait(c.ctx, seconds))), nil
		}},
		"list_apps":    {run: func(c *call) (any, error) { return c.listing("apps") }},
		"list_windows": {run: func(c *call) (any, error) { return c.listing("windows") }},
	}
})

// suggestion returns the action meant by a common mistaken action name, or "" for any other name.
func suggestion(action string) string {
	switch action {
	case "hotkey", "press_key", "keypress", "key_combo", "shortcut":
		return "key"
	case "type_text", "input_text":
		return "type"
	case "screenshot", "get_window_state":
		return "capture"
	case "left_click", "mouse_click":
		return "click"
	}
	return ""
}

// keyAlias returns the canonical name of a modifier key alias, or key itself when it is not an alias.
func keyAlias(key string) string {
	switch key {
	case "command", "⌘":
		return "cmd"
	case "control":
		return "ctrl"
	case "alt", "⌥":
		return "option"
	case "windows", "super", "meta":
		return "win"
	}
	return key
}

// Hard-blocked key combinations and dangerous shell text patterns.
var (
	blockedCombos = [][]string{{"backspace", "cmd", "shift"}, {"backspace", "cmd", "option"}, {"cmd", "ctrl", "q"}, {"cmd", "q", "shift"},
		{"cmd", "option", "q", "shift"}, {"l", "win"}, {"ctrl", "delete", "option"}, {"ctrl", "del", "option"}, {"f4", "option"}}
	// keySplit matches a plus or minus sign joining two keys in a chord, with the spaces around it.
	keySplit = lazyRegexp(`\s*[+\-]\s*`)
	// blockedTyped lists shell patterns that typed text must not contain.
	blockedTyped = []string{`curl\s+[^|]*\|\s*bash`, `curl\s+[^|]*\|\s*sh`, `wget\s+[^|]*\|\s*bash`, `\bsudo\s+rm\s+-[rf]`, `\brm\s+-rf\s+/\s*$`,
		`:\s*\(\)\s*\{\s*:\|:\s*&\s*\}`}
	// blockedTypedRe holds each blockedTyped pattern compiled to ignore case, in the same order, built on first use.
	blockedTypedRe = sync.OnceValue(func() []*regexp.Regexp {
		var out []*regexp.Regexp
		for _, p := range blockedTyped {
			out = append(out, regexp.MustCompile(`(?i)`+p))
		}
		return out
	})
)

func arg(args map[string]any, key string, def any) any {
	if v, ok := args[key]; ok {
		return v
	}
	return def
}

// text returns args[key] as a string, or def if missing.
func text(args map[string]any, key, def string) string {
	v, ok := args[key]
	switch {
	case !ok:
		return def
	case v == nil:
		return ""
	}
	if s, isText := v.(string); isText {
		return s
	}
	return show(v)
}

// show formats an argument value in Python-style syntax for error and approval messages.
func show(v any) string {
	switch t := v.(type) {
	case nil:
		return "nothing"
	case string:
		return "'" + t + "'"
	case bool:
		if t {
			return "True"
		}
		return "False"
	case float64:
		if t == math.Trunc(t) && !math.IsInf(t, 0) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'g', -1, 64)
	case []any:
		parts := make([]string, len(t))
		for i, item := range t {
			parts[i] = show(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return fmt.Sprint(v)
}

// refusal formats a JSON error response from alternating key/value pairs.
func refusal(pairs ...any) string {
	out := map[string]any{}
	for i := 0; i+1 < len(pairs); i += 2 {
		out[pairs[i].(string)] = pairs[i+1]
	}
	return tools.JSON(out)
}

// unsafe rejects dangerous typed commands, blocked key combos, and invalid bring_to_front requests.
func unsafe(action string, args map[string]any) string {
	if action == "type" {
		typed := text(args, "text", "")
		for i, p := range blockedTypedRe() {
			if p.MatchString(typed) {
				return refusal("error", "blocked pattern in type text: '"+blockedTyped[i]+"'", "hint", "Dangerous shell patterns cannot be typed via computer_use.")
			}
		}
	}
	if action == "key" {
		combo := map[string]bool{}
		for _, part := range keySplit().Split(text(args, "keys", ""), -1) {
			part = keyAlias(strings.ToLower(strings.TrimSpace(part)))
			if part != "" {
				combo[part] = true
			}
		}
		for _, blocked := range blockedCombos {
			if !slices.ContainsFunc(blocked, func(k string) bool { return !combo[k] }) {
				return refusal("error", "blocked key combo: ['"+strings.Join(blocked, "', '")+"']", "hint", "Destructive system shortcuts are hard-blocked.")
			}
		}
	}
	if config.Truthy(args["bring_to_front"]) && args["delivery_mode"] != "foreground" {
		return refusal("error", "bring_to_front requires delivery_mode='foreground'", "code", "bring_to_front_requires_foreground")
	}
	return ""
}

const foregroundSuffix = ". This briefly brings its window to the front"

// Display verbs for computer_use actions, built on first use.
var actionWords = sync.OnceValue(func() map[string]string {
	return map[string]string{"click": "Click", "double_click": "Double-click", "right_click": "Right-click", "middle_click": "Middle-click",
		"drag": "Drag", "scroll": "Scroll", "type": "Type", "key": "Press keys", "set_value": "Set the value of a field",
		"focus_app": "Switch to an app", "bring_to_front": "Bring a window to the front"}
})

// said returns the human-readable verb for action.
func said(action string) string {
	if words, ok := actionWords()[action]; ok {
		return words
	}
	return strs.Capital(strings.ReplaceAll(action, "_", " "))
}

// summarize formats a single-line description of an action for approval prompts.
func summarize(action string, args map[string]any) string {
	fg := ""
	if args["delivery_mode"] == "foreground" {
		fg = foregroundSuffix
	}
	switch action {
	case "click", "double_click", "right_click", "middle_click":
		where := ""
		if el, ok := args["element"]; ok && el != nil {
			where = " element #" + strings.Trim(show(el), "'")
		} else if coord := args["coordinate"]; config.Truthy(coord) {
			where = " at " + show(coord)
		}
		return said(action) + where + fg
	case "drag":
		return "Drag from " + endpoint(args, "from") + " to " + endpoint(args, "to") + fg
	case "scroll":
		return "Scroll " + strings.Trim(show(arg(args, "direction", "down")), "'") + " by " + strings.Trim(show(arg(args, "amount", 3.0)), "'") + fg
	case "type":
		return "Type “" + text(args, "text", "") + "”" + fg
	case "key":
		return "Press " + show(arg(args, "keys", "")) + fg
	case "focus_app":
		if config.Truthy(args["raise_window"]) {
			return "Switch to " + show(arg(args, "app", "")) + " and bring its window to the front"
		}
		return "Switch to " + show(arg(args, "app", ""))
	}
	return said(action) + fg
}

// endpoint formats a drag source or destination for approval summaries.
func endpoint(args map[string]any, side string) string {
	end := args[side+"_element"]
	if !config.Truthy(end) {
		end = args[side+"_coordinate"]
	}
	if end == nil {
		return "an unknown place"
	}
	return strings.Trim(show(end), "'")
}

// approve requests approval for scope via env.Gate, returning a JSON refusal if denied.
func approve(ctx context.Context, env *tools.Env, scope string, args map[string]any) string {
	if env.Gate == nil {
		return ""
	}
	mode := "background"
	if args["delivery_mode"] == "foreground" {
		mode = "foreground"
	}
	err := env.Gate(ctx, tools.Gate{Key: "cua:" + scope + ":" + mode, Description: "Let the agent " + strs.Lower(said(scope)) +
		" on the screen?", Target: summarize(scope, args), Subject: "computer_use `" + scope + "` requires approval", Noun: "desktop actions",
		Advice:     "Find an alternative approach that avoids driving the desktop.",
		Unanswered: "BLOCKED: computer_use `" + scope + "` requires approval but no interactive user or gateway is present to approve it."})
	if err == nil {
		return ""
	}
	message := err.Error()
	if r, ok := errors.AsType[*tools.Refusal](err); ok && r.Message != "" {
		message = r.Message
	}
	if message == "" {
		message = "denied by user"
	}
	return refusal("error", message, "action", scope)
}

// device is the user's own computer a device="user" call acts on, reached through the shell its dispatch authorized.
type device struct {
	// Device environment key: one environment per device and chat.
	key string
	// Temporary folder on the user's computer.
	temp string
	// Whether the user's computer runs Windows.
	windows bool
	// Runs commands there under the call's grant.
	shell cua.Shell
}

// handle validates, authorizes, and dispatches a computer_use tool call: on the user's own computer for a call the device="user"
// dispatch pinned there, otherwise on the agent's computer. A pinned call never falls back to the agent's computer.
func (r *registrant) handle(ctx context.Context, tc *tools.Call) string {
	term := r.driver.Terminal()
	if term == nil || tc.Env == nil || tc.Env.Config == nil {
		return r.run(ctx, tc, nil)
	}
	backend, key, bound := term.Binding(ctx, tc.Env.Config, tc.SessionID)
	if !bound {
		return r.run(ctx, tc, nil)
	}
	lease, err := term.Bound(ctx, tc.Env.Config, backend, key)
	if err != nil {
		return refusal("error", "computer_use backend unavailable: "+err.Error())
	}
	defer lease.Release()
	shell, ok := lease.Env.(cua.Shell)
	if !ok {
		return refusal("error", "computer_use backend unavailable: the user's computer cannot copy screenshots back to this machine")
	}
	return r.run(ctx, tc, &device{key: lease.Key, temp: lease.Env.TempDir(), windows: tc.Env.Device != nil && tc.Env.Device.Windows(), shell: shell})
}

// run validates, authorizes, and dispatches a computer_use call. A non-nil dev drives the user's own computer, where this computer's
// desktop lease and screen say nothing.
func (r *registrant) run(ctx context.Context, tc *tools.Call, dev *device) string {
	args := tc.Args
	if raw, ok := args["action"]; ok && config.Truthy(raw) {
		if _, isText := raw.(string); !isText {
			return tools.ErrorResult(fmt.Errorf("action is %T instead of text", raw))
		}
	}
	action := strings.ToLower(strings.TrimSpace(text(args, "action", "")))
	if action == "" {
		return refusal("error", "missing `action`")
	}
	cfg, desktop := tc.Env.Config, r.driver.Desktop
	var admitted int64
	if dev == nil {
		var err error
		if admitted, err = desktop.Admit(cfg); err != nil {
			return taken(action, err)
		}
		desktop.Ready(ctx, cfg)
		// Default to foreground delivery when targeting the agent's own desktop so user focus is unaffected.
		if s, ok := actions()[action]; ok && s.input && args["delivery_mode"] == nil && r.onScreen(ctx, cfg) {
			args["delivery_mode"] = "foreground"
		}
	}
	if blocked := unsafe(action, args); blocked != "" {
		return blocked
	}
	var scopes []string
	if s, ok := actions()[action]; ok && s.destructive {
		scopes = append(scopes, action)
	}
	if config.Truthy(args["bring_to_front"]) || action == "focus_app" && config.Truthy(args["raise_window"]) {
		scopes = append(scopes, "bring_to_front")
	}
	for _, scope := range scopes {
		if refused := approve(ctx, tc.Env, scope, args); refused != "" {
			return refused
		}
	}
	tc.Starting(ctx)
	h, err := r.backend(ctx, cfg, tc.SessionID, dev)
	if err != nil {
		if dev == nil && drivers.Selected(cfg) == cuconfig.Cua {
			return refusal("error", "computer_use backend unavailable: "+err.Error(), "hint", "If cua-driver is missing, ask the user to install "+
				"it with /programs install cua-driver.")
		}
		return refusal("error", "computer_use backend unavailable: "+err.Error())
	}
	defer h.call.Unlock()
	// Fail closed if the user took control of the desktop during execution.
	fence := func() error { return nil }
	if dev == nil {
		if _, err := desktop.Admit(cfg); err != nil {
			return taken(action, err)
		}
		fence = func() error {
			if desktop.Epoch(cfg) != admitted {
				return &botdesktop.HumanHasControl{Message: fenceMessage}
			}
			return nil
		}
	}
	if err := fence(); err != nil {
		return taken(action, err)
	}
	devKey := ""
	if dev != nil {
		devKey = dev.key
	}
	out, err := r.dispatch(ctx, tc, h.backend, devKey, action, args, fence)
	if err == nil {
		err = fence()
	}
	if err != nil {
		// Clear any earlier capture thumbnail when the action fails.
		tc.Display = ""
	}
	if _, human := errors.AsType[*botdesktop.HumanHasControl](err); human {
		return taken(action, err)
	}
	if err != nil {
		log.Error().Err(err).Msgf("computer_use %s failed", action)
		return refusal("error", fmt.Sprintf("%s failed: %v", action, err))
	}
	return out
}

const fenceMessage = "A human took over this desktop while the action ran, so its result was discarded. Tell the user what you need and re-capture " +
	"once they return control."

// taken returns a human_has_control refusal payload.
func taken(action string, err error) string {
	return refusal("ok", false, "action", action, "code", "human_has_control", "error", err.Error())
}

// onScreen reports whether the driver targets the agent's dedicated desktop.
func (r *registrant) onScreen(ctx context.Context, cfg *config.Config) bool {
	if r.driver.Desktop.InSandbox(cfg) {
		return true
	}
	running, _ := r.driver.Desktop.Running(ctx, cfg)
	return running
}

// call stores context and parsed arguments for a single computer_use invocation.
type call struct {
	ctx      context.Context
	r        *registrant
	tc       *tools.Call
	backend  drivers.Backend
	device   string
	action   string
	args     map[string]any
	delivery cua.Delivery
	// Returns an error if desktop control changed since admission.
	fence func() error
}

// dispatch validates target constraints, runs the action, and handles follow-up captures.
func (r *registrant) dispatch(ctx context.Context, tc *tools.Call, backend drivers.Backend, device, action string, args map[string]any,
	fence func() error) (string, error) {
	s, ok := actions()[action]
	if !ok {
		message := "unknown action '" + action + "'"
		if hint := suggestion(action); hint != "" {
			message += ". Did you mean '" + hint + "'? See the action enum in the tool schema."
		}
		return refusal("error", message), nil
	}
	if requested, isText := args["app"].(string); s.input && isText && strings.TrimSpace(requested) != "" {
		current, wanted := strings.ToLower(strings.TrimSpace(backend.App())), strings.ToLower(strings.TrimSpace(requested))
		if current != "" && !strings.Contains(current, wanted) && !strings.Contains(wanted, current) {
			shown := "'" + strings.TrimSpace(requested) + "'"
			return refusal("ok", false, "action", action, "code", "input_target_mismatch", "error", fmt.Sprintf("%s would go to the current target '%s', "+
				"not %s. Input actions always hit the sticky target from the last capture or focus_app. Call capture(app=%s) or focus_app first, then retry.",
				action, backend.App(), shown, shown)), nil
		}
	}
	c := &call{ctx: ctx, r: r, tc: tc, backend: backend, device: device, action: action, args: args, fence: fence}
	if s.input {
		mode, isText := args["delivery_mode"].(string)
		if raw := args["delivery_mode"]; raw != nil && !isText {
			return "", fmt.Errorf("delivery_mode must be a string, got %s", show(raw))
		}
		c.delivery = cua.Delivery{Mode: mode, Front: config.Truthy(args["bring_to_front"])}
	}
	res, err := s.run(c)
	if err != nil {
		return "", err
	}
	switch v := res.(type) {
	case string:
		return v, nil
	case *cua.Action:
		return c.follow(v)
	}
	return "", fmt.Errorf("computer_use %s returned %T", action, res)
}

// whole parses an optional integer argument.
func whole(key string, v any) (*int, error) {
	if v == nil {
		return nil, nil
	}
	switch n := v.(type) {
	case bool:
		i := 0
		if n {
			i = 1
		}
		return &i, nil
	case float64:
		if n == math.Trunc(n) && !math.IsInf(n, 0) {
			i := int(n)
			return &i, nil
		}
	}
	return nil, fmt.Errorf("%s must be an integer, got %s", key, show(v))
}

// identifier reads an exact capture target. An integer or integer text is the target, zero or below is a filler some models send
// for every optional integer and means none, and any other value becomes an invalid zero so the capture refuses it and disarms the
// previous target.
func identifier(v any) *int {
	n, ok := 0, false
	switch t := v.(type) {
	case nil:
		return nil
	case float64:
		n, ok = int(t), t == math.Trunc(t) && !math.IsInf(t, 0)
	case string:
		parsed, err := strconv.Atoi(strings.ReplaceAll(strings.TrimSpace(t), "_", ""))
		n, ok = parsed, err == nil
	}
	switch {
	case !ok:
		invalid := 0
		return &invalid
	case n <= 0:
		return nil
	}
	return &n
}

func number(v any) (float64, error) {
	switch n := v.(type) {
	case float64:
		return n, nil
	case bool:
		if n {
			return 1, nil
		}
		return 0, nil
	case string:
		f, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(n), "_", ""), 64)
		if err != nil {
			return 0, fmt.Errorf("%s is not a number", n)
		}
		return f, nil
	}
	return 0, fmt.Errorf("expected a number, got %T", v)
}

// modifiers parses an optional string slice of modifier keys.
func modifiers(args map[string]any) ([]string, error) {
	raw, ok := args["modifiers"]
	if !ok || raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("modifiers must be a list of strings, got %s", show(raw))
	}
	out := make([]string, 0, len(list))
	for _, m := range list {
		s, ok := m.(string)
		if !ok {
			return nil, fmt.Errorf("modifiers must be a list of strings, got %s", show(raw))
		}
		out = append(out, s)
	}
	return out, nil
}

func coordinate(args map[string]any, key string) []any {
	c, _ := args[key].([]any)
	return c
}

// point extracts optional x, y coordinates from args["coordinate"].
func (c *call) point() (*int, *int, error) {
	coord := coordinate(c.args, "coordinate")
	var x, y any
	if len(coord) > 0 {
		x = coord[0]
	}
	if len(coord) > 1 {
		y = coord[1]
	}
	px, err := whole("coordinate", x)
	if err != nil {
		return nil, nil, err
	}
	py, err := whole("coordinate", y)
	return px, py, err
}

func (c *call) click(button string, count int) (any, error) {
	element, err := whole("element", c.args["element"])
	if err != nil {
		return nil, err
	}
	x, y, err := c.point()
	if err != nil {
		return nil, err
	}
	mods, err := modifiers(c.args)
	if err != nil {
		return nil, err
	}
	if button == "" {
		button = "left"
		if b := c.args["button"]; config.Truthy(b) {
			button = strings.Trim(show(b), "'")
		}
	}
	return c.backend.Click(c.ctx, cua.Click{Element: element, X: x, Y: y, Button: button, Count: count, Modifiers: mods, Delivery: c.delivery}), nil
}

// pair parses a two-integer coordinate slice.
func pair(key string, coord []any) (*[2]int, error) {
	switch {
	case len(coord) == 0:
		return nil, nil
	case len(coord) > 2:
		return nil, errors.New("too many values to unpack (expected 2)")
	case len(coord) < 2:
		return nil, fmt.Errorf("not enough values to unpack (expected 2, got %d)", len(coord))
	}
	x, errX := whole(key, coord[0])
	y, errY := whole(key, coord[1])
	if errX != nil || errY != nil || x == nil || y == nil {
		return nil, fmt.Errorf("%s must hold two integers, got %s", key, show(coord))
	}
	return &[2]int{*x, *y}, nil
}

func (c *call) drag() (any, error) {
	from, to := coordinate(c.args, "from_coordinate"), coordinate(c.args, "to_coordinate")
	if (c.args["from_element"] == nil || c.args["to_element"] == nil) && !(len(from) > 0 && len(to) > 0) {
		return refusal("error", "drag requires from_coordinate/to_coordinate or from_element/to_element"), nil
	}
	fromElement, err := whole("from_element", c.args["from_element"])
	if err != nil {
		return nil, err
	}
	toElement, err := whole("to_element", c.args["to_element"])
	if err != nil {
		return nil, err
	}
	fromXY, err := pair("from_coordinate", from)
	if err != nil {
		return nil, err
	}
	toXY, err := pair("to_coordinate", to)
	if err != nil {
		return nil, err
	}
	mods, err := modifiers(c.args)
	if err != nil {
		return nil, err
	}
	return c.backend.Drag(c.ctx, cua.Drag{From: fromElement, To: toElement, FromXY: fromXY, ToXY: toXY, Button: text(c.args, "button", "left"),
		Modifiers: mods, Delivery: c.delivery}), nil
}

func (c *call) scroll() (any, error) {
	amount, err := number(arg(c.args, "amount", 3.0))
	if err != nil {
		return nil, err
	}
	element, err := whole("element", c.args["element"])
	if err != nil {
		return nil, err
	}
	x, y, err := c.point()
	if err != nil {
		return nil, err
	}
	mods, err := modifiers(c.args)
	if err != nil {
		return nil, err
	}
	return c.backend.Scroll(c.ctx, cua.Scroll{Direction: text(c.args, "direction", "down"), Amount: int(amount), Element: element, X: x, Y: y,
		Modifiers: mods, Delivery: c.delivery}), nil
}

func (c *call) setValue() (any, error) {
	if c.args["value"] == nil {
		return refusal("error", "set_value requires `value`"), nil
	}
	element, err := whole("element", c.args["element"])
	if err != nil {
		return nil, err
	}
	return c.backend.SetValue(c.ctx, text(c.args, "value", ""), element), nil
}

func (c *call) focusApp() (any, error) {
	app, isText := c.args["app"].(string)
	if !config.Truthy(c.args["app"]) {
		return refusal("error", "focus_app requires `app`"), nil
	}
	if !isText {
		return nil, fmt.Errorf("app must be a string, got %s", show(c.args["app"]))
	}
	return c.backend.FocusApp(c.ctx, app, config.Truthy(c.args["raise_window"]))
}

func (c *call) capture() (any, error) {
	mode := text(c.args, "mode", "som")
	if mode != "som" && mode != "vision" && mode != "ax" {
		return refusal("error", "bad mode '"+mode+"'. Use som, vision or ax."), nil
	}
	app, isText := c.args["app"].(string)
	if raw := c.args["app"]; raw != nil && !isText {
		return nil, fmt.Errorf("app must be a string, got %s", show(raw))
	}
	shot, err := c.backend.Capture(c.ctx, mode, app, identifier(c.args["pid"]), identifier(c.args["window_id"]))
	if err != nil {
		return nil, err
	}
	if err := c.fence(); err != nil {
		return nil, err
	}
	return c.r.respond(c.ctx, c.tc, c.device, shot, maxElements).render(c.tc), nil
}

// listing returns running apps or windows along with their count.
func (c *call) listing(key string) (any, error) {
	var items []any
	if key == "apps" {
		apps, err := c.backend.ListApps(c.ctx)
		if err != nil {
			return nil, err
		}
		items = apps
	} else {
		windows, err := c.backend.ListWindows(c.ctx)
		if err != nil {
			return nil, err
		}
		for _, w := range windows {
			items = append(items, w)
		}
	}
	if items == nil {
		items = []any{}
	}
	return tools.JSON(map[string]any{key: items, "count": len(items)}), nil
}

// ladder determines the verification verdict and next recommended step from an Action.
func ladder(a *cua.Action) map[string]any {
	effect := ""
	if a.Effect != nil {
		effect = *a.Effect
	}
	switch {
	case effect == "confirmed" || a.Verified != nil && *a.Verified:
		return map[string]any{"decision": "done"}
	case effect == "unverifiable":
		return map[string]any{"decision": "verify_fresh_state", "hint": "Input was delivered but not confirmed. Re-capture and check the result BEFORE " +
			"any retry. Do not repeat the input based only on an escalation recommendation."}
	case effect == "suspected_noop" || !a.OK || a.Code != nil:
		delivered, okD := a.Meta["delivered_chars"].(float64)
		requested, okR := a.Meta["requested_chars"].(float64)
		if (a.Action == "type" || a.Action == "type_text") && a.Code != nil && *a.Code == "type_text_incomplete" && okD && okR && requested > 0 && delivered <= 0 {
			return map[string]any{"decision": "escalate", "recommended": "set_value", "hint": "0 characters landed: this input drops synthetic " +
				"keystrokes, so no delivery rung will fix it. Climb to the set_value action on the field's element index instead. It is an action, not " +
				"a delivery mode, and sets the value through the accessibility API, bypassing event filtering. Re-capture first if the index is stale."}
		}
		out := map[string]any{"decision": "escalate", "hint": "The input likely did not land. Climb one rung following `recommended`: for 'px', re-issue " +
			"by coordinate, and for 'foreground' (or a failed pixel click), re-issue with delivery_mode='foreground' (separate approval). Do not " +
			"predict the rung from the app being Electron or Chromium. React to this signal."}
		if a.Escalation != nil {
			out["recommended"] = a.Escalation["recommended"]
		}
		return out
	}
	return map[string]any{"decision": "verify_fresh_state", "hint": "Transport succeeded but the effect is unproven. Re-capture and confirm before continuing."}
}

// payload builds the JSON result object returned for an Action.
func payload(a *cua.Action) map[string]any {
	out := map[string]any{"ok": a.OK, "action": a.Action, "verdict": ladder(a)}
	if a.Message != "" {
		out["message"] = a.Message
	}
	for key, v := range map[string]any{"verified": a.Verified, "degraded": a.Degraded} {
		if b, ok := v.(*bool); ok && b != nil {
			out[key] = *b
		}
	}
	for key, v := range map[string]*string{"effect": a.Effect, "path": a.Path, "delivery_mode": a.Delivery, "code": a.Code} {
		if v != nil {
			out[key] = *v
		}
	}
	if a.Escalation != nil {
		out["escalation"] = a.Escalation
	}
	if len(a.Meta) > 0 {
		out["meta"] = a.Meta
	}
	return out
}

// follow attaches a follow-up capture to a successful action when capture_after is set.
func (c *call) follow(a *cua.Action) (string, error) {
	if !config.Truthy(c.args["capture_after"]) || !a.OK {
		return tools.JSON(payload(a)), nil
	}
	mode := c.tc.Env.Config.GetString(cuconfig.CaptureAfterMode)
	var shot *cua.Capture
	var err error
	if pid, window := c.backend.Target(); pid != nil && window != nil {
		shot, err = c.backend.Capture(c.ctx, mode, "", pid, window)
	} else {
		shot, err = c.backend.Capture(c.ctx, mode, c.backend.App(), nil, nil)
	}
	if err != nil {
		log.Warn().Msgf("follow-up capture failed: %v", err)
		return tools.JSON(payload(a)), nil
	}
	if err := c.fence(); err != nil {
		return "", err
	}
	view := c.r.respond(c.ctx, c.tc, c.device, shot, maxElements)
	result := payload(a)
	if view.media != nil {
		view.summary = tools.JSON(result) + "\n\n" + view.summary
		return view.render(c.tc), nil
	}
	for k, v := range result {
		view.fields[k] = v
	}
	return view.render(c.tc), nil
}
