package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	execDefault = 300
	execMax     = 1800
	execMin     = 5
	// stderrCap is the maximum rune length for result stderr before truncation.
	stderrCap = 4000
)

var (
	// sessionName matches a browser_exec session name. unsafeTask matches the character runs a workspace folder name replaces with "_".
	sessionName = lazyRegexp(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	unsafeTask  = lazyRegexp(`[^A-Za-z0-9._-]+`)
	// codeURL matches HTTP/HTTPS URLs inside Python code, delimited by Python whitespace.
	codeURL = lazyRegexp(`(?i)https?://[^` + strs.SpaceClass + `'"\\)]+`)
	// imagePath matches screenshot file paths printed by Python code.
	imagePath = lazyRegexp(`(?i)((?:[A-Za-z]:[\\/]|/)[^` + strs.SpaceClass + `"']+?\.(?:png|jpe?g|webp))`)
)

// preamble wraps user Python code with browser helper functions backed by an inherited IPC pipe pair.
const preamble = `import sys
for _stream in (sys.stdout, sys.stderr):
    if hasattr(_stream, "reconfigure"):
        try:
            _stream.reconfigure(encoding="utf-8", errors="replace")
        except Exception:
            pass


def _icebath_browser_helpers():
    import base64, importlib, importlib.util, json, math, os, threading, time, types, urllib.request
    from io import StringIO
    from pathlib import Path
    from urllib.parse import urlparse

    def channel(desc, mode):
        if @HANDLES@:
            import msvcrt
            desc = msvcrt.open_osfhandle(desc, os.O_RDONLY if mode == "r" else os.O_WRONLY)
        os.set_inheritable(desc, False)
        return open(desc, mode, encoding="utf-8", newline="\n")

    replies, requests, lock = channel(@REPLIES@, "r"), channel(@REQUESTS@, "w"), threading.Lock()

    def unserializable(value):
        if value == "NaN":
            return math.nan
        if value == "Infinity":
            return math.inf
        if value == "-Infinity":
            return -math.inf
        if value == "-0":
            return -0.0
        if value.endswith("n"):
            return int(value[:-1])
        return value

    def call(helper, args):
        line = json.dumps({"helper": helper, "args": args}) + "\n"
        with lock:
            requests.write(line)
            requests.flush()
            reply = replies.readline()
        if not reply:
            raise RuntimeError("the browser closed the helper channel")
        reply = json.loads(reply)
        if "error" in reply:
            if reply.get("type") == "OSError":
                raise OSError(*reply["oserror"])
            raise (TimeoutError if reply.get("type") == "TimeoutError" else RuntimeError)(reply["error"])
        if "unserializable" in reply:
            return unserializable(reply["unserializable"])
        return reply.get("result")

    DEFAULT_IPC_RESPONSE_TIMEOUT_SECONDS = 5.0

    def cdp(method, session_id=None, _response_timeout=DEFAULT_IPC_RESPONSE_TIMEOUT_SECONDS, **params):
        return call("cdp", {"method": method, "session_id": session_id, "response_timeout": _response_timeout, "params": params})

    def drain_events():
        return call("drain_events", {})

    def goto_url(url):
        return call("goto_url", {"url": url, "domain_skills": os.environ.get("BH_DOMAIN_SKILLS") == "1"})

    def page_info():
        return call("page_info", {})

    def click_at_xy(x, y, button="left", clicks=1):
        call("click_at_xy", {"x": x, "y": y, "button": button, "clicks": clicks})

    def type_text(text):
        call("type_text", {"text": text})

    def fill_input(selector, text, clear_first=True, timeout=0.0):
        call("fill_input", {"selector": selector, "text": text, "clear_first": clear_first, "timeout": timeout})

    def press_key(key, modifiers=0):
        call("press_key", {"key": key, "modifiers": modifiers})

    def scroll(x, y, dy=-300, dx=0):
        call("scroll", {"x": x, "y": y, "dy": dy, "dx": dx})

    def capture_screenshot(path=None, full=False, max_dim=None):
        shot = call("capture_screenshot", {"path": os.path.abspath(os.fspath(path)) if path else None, "full": full, "max_dim": max_dim})
        return os.fspath(path) if path else shot

    def list_tabs(include_chrome=True):
        return call("list_tabs", {"include_chrome": include_chrome})

    def current_tab():
        return call("current_tab", {})

    def activate_tab(target):
        return call("activate_tab", {"target": target})

    def switch_tab(target, activate=False):
        return call("switch_tab", {"target": target, "activate": activate})

    def new_tab(url="about:blank"):
        return call("new_tab", {"url": url})

    def close_tab(target=None):
        call("close_tab", {"target": target})

    def ensure_real_tab():
        return call("ensure_real_tab", {})

    def iframe_target(url_substr):
        return call("iframe_target", {"url_substr": url_substr})

    def wait(seconds=1.0):
        time.sleep(seconds)

    def wait_for_load(timeout=15.0):
        return call("wait_for_load", {"timeout": timeout})

    def wait_for_element(selector, timeout=10.0, visible=False):
        return call("wait_for_element", {"selector": selector, "timeout": timeout, "visible": visible})

    def wait_for_network_idle(timeout=10.0, idle_ms=500):
        return call("wait_for_network_idle", {"timeout": timeout, "idle_ms": idle_ms})

    def js(expression, target_id=None):
        return call("js", {"expression": expression, "target_id": target_id})

    def dispatch_key(selector, key="Enter", event="keypress"):
        call("dispatch_key", {"selector": selector, "key": key, "event": event})

    def upload_file(selector, path):
        call("upload_file", {"selector": selector, "path": path if isinstance(path, str) else list(path)})

    def http_get(url, headers=None, timeout=20.0):
        return call("http_get", {"url": url, "headers": headers, "timeout": timeout})

    workspace = os.environ.get("BH_AGENT_WORKSPACE")
    AGENT_WORKSPACE = Path(workspace).expanduser().resolve() if workspace else None
    if AGENT_WORKSPACE is not None and (AGENT_WORKSPACE / ".env").exists():
        for line in (AGENT_WORKSPACE / ".env").read_text(encoding="utf-8-sig", errors="replace").splitlines():
            line = line.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            k, v = line.split("=", 1)
            os.environ.setdefault(k.strip(), v.strip().strip('"').strip("'"))

    namespace = {
        "__name__": "__main__", "base64": base64, "importlib": importlib, "json": json, "math": math, "os": os,
        "sys": sys, "time": time, "urllib": urllib, "Path": Path, "urlparse": urlparse, "StringIO": StringIO,
        "NAME": os.environ.get("BU_NAME", "default"), "AGENT_WORKSPACE": AGENT_WORKSPACE,
        "INTERNAL": ("chrome://", "chrome-untrusted://", "devtools://", "chrome-extension://", "about:"),
        "DEFAULT_IPC_RESPONSE_TIMEOUT_SECONDS": DEFAULT_IPC_RESPONSE_TIMEOUT_SECONDS,
        "cdp": cdp, "drain_events": drain_events, "goto_url": goto_url, "page_info": page_info,
        "click_at_xy": click_at_xy, "type_text": type_text, "fill_input": fill_input, "press_key": press_key,
        "scroll": scroll, "capture_screenshot": capture_screenshot, "list_tabs": list_tabs,
        "current_tab": current_tab, "activate_tab": activate_tab, "switch_tab": switch_tab, "new_tab": new_tab,
        "close_tab": close_tab, "ensure_real_tab": ensure_real_tab, "iframe_target": iframe_target,
        "wait": wait, "wait_for_load": wait_for_load, "wait_for_element": wait_for_element,
        "wait_for_network_idle": wait_for_network_idle, "js": js, "dispatch_key": dispatch_key,
        "upload_file": upload_file, "http_get": http_get,
    }
    package, module = types.ModuleType("browser_harness"), types.ModuleType("browser_harness.helpers")
    module.__dict__.update({k: v for k, v in namespace.items() if k != "__name__"})
    package.helpers = module
    sys.modules["browser_harness"], sys.modules["browser_harness.helpers"] = package, module
    if AGENT_WORKSPACE is not None and (AGENT_WORKSPACE / "agent_helpers.py").exists():
        spec = importlib.util.spec_from_file_location("browser_harness_agent_helpers", AGENT_WORKSPACE / "agent_helpers.py")
        if spec and spec.loader:
            loaded = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(loaded)
            for name, value in vars(loaded).items():
                if not name.startswith("_"):
                    namespace[name] = value
                    setattr(module, name, value)
    return sys.stdin.read(), namespace


_icebath_code, _icebath_namespace = _icebath_browser_helpers()
del _icebath_browser_helpers
exec(compile(_icebath_code, "<string>", "exec"), _icebath_namespace)
`

// launcherScript returns preamble populated with the child process pipe descriptors.
func launcherScript(pipe terminal.ChildPipe) string {
	handles := "False"
	if pipe.Handles {
		handles = "True"
	}
	return strings.NewReplacer("@HANDLES@", handles, "@REPLIES@", strconv.FormatUint(uint64(pipe.Replies), 10), "@REQUESTS@",
		strconv.FormatUint(uint64(pipe.Requests), 10)).Replace(preamble)
}

// route describes the resolved CDP endpoint and runtime flags for a browser_exec call.
type route struct {
	cdp  string
	name string
	// Local engine fenced by the desktop lease ("local" or "lightpanda"), or "" for remote/attached browsers.
	engine string
	// True when this browser belongs exclusively to the call, so named sessions skip opening their own tab.
	private bool
	// Bring newly created tabs forward (cloud browsers or shared visible screens).
	activate bool
	// True when routing a private URL to a local browser alongside a cloud browser.
	sidecar bool
	// Reason the user's real browser profile could not be used.
	realNote string
}

// execState tracks per-route local sidecar routing and one-time real-profile fallback notices.
type execState struct {
	mu        sync.Mutex
	sidecar   map[string]bool
	notes     map[string]string
	delivered map[string]bool
}

func newExecState() execState {
	return execState{sidecar: map[string]bool{}, notes: map[string]string{}, delivered: map[string]bool{}}
}

// takeNote returns the fallback note once per route key and suppresses duplicate deliveries.
func (e *execState) takeNote(key string) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	note, ok := e.notes[key]
	if !ok || e.delivered[key] {
		return "", false
	}
	e.delivered[key] = true
	return note, true
}

// forget deletes cached sidecar and fallback notice entries for key.
func (e *execState) forget(key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.sidecar, key)
	delete(e.notes, key)
	delete(e.delivered, key)
}

// execKey computes the session key for a browser_exec route.
func execKey(cfg *config.Config, task, name string, sidecar bool) string {
	key := task
	switch {
	case name != "":
		key = "bu-named-" + name + "@" + cfg.Profile()
	case key == "":
		key = "browser-exec-default@" + cfg.Profile()
	}
	if sidecar {
		key += localSuffix
	}
	return key
}

// sidecarName returns the session name for a local sidecar browser, capped at 64 chars to fit socket path limits.
func sidecarName(name string) string {
	return strs.Head("_local_"+cmp.Or(name, "default"), 64)
}

// browserUseByKey reports whether Browser Use Cloud is selected implicitly by its API key.
func (r *registrant) browserUseByKey(cfg *config.Config) bool {
	if name, chosen := browser.Chosen(cfg); chosen && name != "browser-use" {
		return false
	}
	p, ok := r.browser.Provider("browser-use")
	return ok && p.Available != nil && p.Available(cfg)
}

// markLocal marks a route as local or lightpanda and records whether the session is private.
func markLocal(rt *route, s *session) {
	rt.engine = "local"
	if s.features["lightpanda"] {
		rt.engine = "lightpanda"
	}
	if !s.shared && !s.features["real_profile"] {
		rt.private = true
	}
	if s.realNote != "" && rt.realNote == "" {
		rt.realNote = s.realNote
	}
}

// routeLocal attaches or starts a local browser session for the route.
func (r *registrant) routeLocal(ctx context.Context, cfg *config.Config, rt *route, task, name string, sidecar bool) string {
	key := execKey(cfg, task, name, sidecar)
	s, err := r.info(ctx, cfg, key)
	if err != nil {
		if lightpanda(cfg) {
			return fmt.Sprintf("Lightpanda could not be started: %s Ask the user to set %s to Chromium, or to choose another place for the "+
				"browser in %s (/browser services lists them).", err, browserconfig.Engine, browserconfig.CloudProvider)
		}
		return fmt.Sprintf("The local browser could not be started: %s Ask the user to install Chromium with /programs install chromium, or "+
			"to choose another place for the browser in %s (/browser services lists them).", err, browserconfig.CloudProvider)
	}
	if s.cdp == "" {
		return "The local browser session did not return a CDP endpoint."
	}
	rt.cdp = s.cdp
	markLocal(rt, s)
	if r.sharesScreen(ctx, cfg, s) && !s.features["real_profile"] && !s.features["lightpanda"] {
		rt.activate = true
	}
	return ""
}

// routeBackend resolves the browser backend in priority order: override, local sidecar, cloud service, then local.
func (r *registrant) routeBackend(ctx context.Context, cfg *config.Config, rt *route, task, name string, sidecar bool) string {
	if rt.cdp != "" {
		return ""
	}
	if override := r.override(ctx, cfg); override != "" {
		rt.cdp = override
		return ""
	}
	if sidecar {
		rt.sidecar = true
		return r.routeLocal(ctx, cfg, rt, task, name, true)
	}
	cloud, err := r.browser.Cloud(cfg)
	if err != nil {
		log.Debug().Msgf("Cloud provider lookup failed: %s", err)
		cloud = nil
	}
	if cloud == nil {
		return r.routeLocal(ctx, cfg, rt, task, name, false)
	}
	key := execKey(cfg, task, name, false)
	s, err := r.info(ctx, cfg, key)
	if err != nil {
		return fmt.Sprintf("Cloud browser provider %s failed to provide a session: %s. Ask the user to fix its settings (/browser %s shows "+
			"them) or to choose another place in %s.", cloud.Title, err, cloud.Name, browserconfig.CloudProvider)
	}
	if s.cdp == "" {
		return fmt.Sprintf("Cloud browser provider %s did not return a CDP endpoint, so browser_exec cannot drive it. Ask the user to choose "+
			"a place in %s that supports CDP.", cloud.Title, browserconfig.CloudProvider)
	}
	rt.cdp = s.cdp
	if s.fallback {
		log.Warn().Msgf("browser_exec: %s failed (%s), so this session uses the local Chromium", cloud.Title, s.fallbackReason)
		markLocal(rt, s)
		return ""
	}
	rt.activate = true
	if name != "" {
		rt.private = true
	}
	return ""
}

// routeReal resolves the user's real browser profile when enabled and applicable.
func (r *registrant) routeReal(ctx context.Context, cfg *config.Config, rt *route, local bool) string {
	if !realProfile(cfg) || rt.cdp != "" || r.overrideRaw(cfg) != "" {
		return ""
	}
	if !local {
		if cloud, err := r.browser.Cloud(cfg); err != nil || cloud != nil || r.browserUseByKey(cfg) {
			return ""
		}
	}
	cdp, failure := r.realProfileCDP(ctx, cfg)
	if cdp != "" && failure == "" {
		rt.cdp, rt.engine = cdp, "local"
	}
	return failure
}

// route selects the target browser for a call, trying the real profile first unless it already failed for this key.
func (r *registrant) route(ctx context.Context, cfg *config.Config, task, name string, local, sidecar bool, key string) (*route, string) {
	r.exec.mu.Lock()
	_, fellBack := r.exec.notes[key]
	r.exec.mu.Unlock()
	rt := &route{name: name}
	realFailure := ""
	if !fellBack {
		realFailure = r.routeReal(ctx, cfg, rt, local)
	}
	if local && rt.cdp == "" && !realProfile(cfg) {
		return nil, "local=true was requested but the user's own profile is off. Ask the user to turn on " + browserconfig.UseRealProfile +
			", then retry."
	}
	if local && rt.cdp == "" && (realFailure != "" || fellBack) {
		if realFailure != "" {
			r.exec.mu.Lock()
			if _, ok := r.exec.notes[key]; !ok {
				r.exec.notes[key] = fallbackNote(realFailure)
			}
			r.exec.mu.Unlock()
		}
		sidecar = true
	}
	if failure := r.routeBackend(ctx, cfg, rt, task, name, sidecar); failure != "" {
		return nil, failure
	}
	if rt.realNote != "" {
		r.exec.mu.Lock()
		if _, ok := r.exec.notes[key]; !ok {
			r.exec.notes[key] = rt.realNote
		}
		r.exec.mu.Unlock()
	}
	return rt, ""
}

// routeCurrent retries routing up to three times if /browser connect updates the live endpoint mid-flight.
func (r *registrant) routeCurrent(ctx context.Context, cfg *config.Config, task, name string, local, sidecar bool, key string) (*route, string) {
	var rt *route
	var failure string
	for range 3 {
		generation := r.live.generation(cfg.Profile())
		rt, failure = r.route(ctx, cfg, task, name, local, sidecar, key)
		if failure != "" || r.live.generation(cfg.Profile()) == generation {
			break
		}
	}
	return rt, failure
}

// codeVerdict checks all URLs in code against URL policies and reports if any require local sidecar routing.
func (r *registrant) codeVerdict(cfg *config.Config, code string) (string, bool, error) {
	sidecar := false
	for _, u := range codeURL().FindAllString(code, -1) {
		local, err := r.routesLocally(cfg, u)
		if err != nil {
			return "", false, err
		}
		sidecar = sidecar || local
		if refused := r.urlSafety(cfg, u, local); refused != nil {
			return cmp.Or(fmt.Sprint(refused["error"]), "Blocked: unsafe URL"), sidecar, nil
		}
	}
	return "", sidecar, nil
}

// script reports the Python code a browser_exec call runs on this computer, where it can change files in the session's folder.
func script(call *tools.Call) (string, string, bool) {
	code, _ := call.Args["code"].(string)
	return code, "", true
}

// workspace returns or creates the persistent workspace folder for browser_exec.
func workspace(cfg *config.Config, task string) string {
	path := execWorkspace(cfg)
	if path != "" && !filepath.IsAbs(path) {
		path = filepath.Join(profileDir(cfg), path)
	}
	if path == "" {
		// Cap folder name at 80 bytes to stay under filesystem component length limits.
		safe := strs.Head(unsafeTask().ReplaceAllString(cmp.Or(task, "default"), "_"), 80)
		path = filepath.Join(profileDir(cfg), "cache", "browser-use", "workspace", cmp.Or(safe, "default"))
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		log.Debug().Msgf("browser_exec workspace unavailable: %s", err)
		return ""
	}
	return path
}

// clampTimeout parses timeout_s and clamps it between execMin and execMax.
func clampTimeout(value any) int {
	var n int64
	switch x := value.(type) {
	case nil:
		return execDefault
	case bool:
		if x {
			n = 1
		}
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return execDefault
		}
		n = int64(min(max(x, execMin), execMax))
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(strings.ReplaceAll(x, "_", "")), 10, 64)
		if err != nil {
			return execDefault
		}
		n = parsed
	default:
		parsed, err := cast.ToInt64E(x)
		if err != nil {
			return execDefault
		}
		n = parsed
	}
	return int(min(max(n, execMin), execMax))
}

// screenshot returns the most recent image path printed to stdout that exists and was written during the call.
func screenshot(stdout string, since time.Time) string {
	paths := imagePath().FindAllString(stdout, -1)
	for i := len(paths) - 1; i >= 0; i-- {
		if st, err := os.Stat(paths[i]); err == nil && st.Mode().IsRegular() && !st.ModTime().Before(since.Add(-time.Second)) {
			return paths[i]
		}
	}
	return ""
}

// browserUseKey is the environment variable name for the Browser Use API key.
const browserUseKey = "BROWSER_USE_API_KEY"

// execEnv builds the child environment for the Python interpreter, stripping PYTHONHOME and PYTHONPATH.
func (r *registrant) execEnv(ctx context.Context, cfg *config.Config, rt *route, dir string) map[string]string {
	env := r.childEnv(ctx, cfg)
	if key := cfg.Variable(browserUseKey); key != "" {
		env[browserUseKey] = key
	}
	delete(env, "PYTHONHOME")
	delete(env, "PYTHONPATH")
	if strings.HasPrefix(rt.cdp, "http://") || strings.HasPrefix(rt.cdp, "https://") {
		env["BU_CDP_URL"] = rt.cdp
	} else {
		env["BU_CDP_WS"] = rt.cdp
	}
	if rt.name != "" {
		env["BU_NAME"] = rt.name
	}
	if dir != "" {
		env["BH_AGENT_WORKSPACE"] = dir
	}
	return env
}

// execProc captures the exit code, output, timeout status, and launch error of an executed script.
type execProc struct {
	code     int
	stdout   string
	stderr   string
	timedOut bool
	failure  error
	// Target of the tab the helper drove when the run ended, or empty when it attached none.
	target string
}

// runCode connects to the routed browser, ensures an active tab, and executes Python code with IPC helpers.
func (r *registrant) runCode(ctx context.Context, cfg *config.Config, python string, rt *route, env map[string]string, code, dir string,
	timeout int, ownTab bool, sup *supervisor) execProc {
	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	endpoint := rt.cdp
	if !strings.HasPrefix(endpoint, "ws://") && !strings.HasPrefix(endpoint, "wss://") {
		endpoint = resolveCDP(ctx, cfg.Getenv, endpoint, r.sayer(cfg))
	}
	s := r.execs.of(cfg.Profile()+"\x00"+cmp.Or(env["BU_NAME"], "default"), cfg.Profile())
	s.mu.Lock()
	defer s.mu.Unlock()
	local := rt.engine != ""
	s.eventMu.Lock()
	s.marker = tabMarker(cfg)
	s.navCheck = r.navChecker(cfg, local)
	s.navRefusal = ""
	s.eventMu.Unlock()
	limit := time.Now().Add(setupTimeout)
	if deadline.Before(limit) {
		limit = deadline
	}
	setup, cancel := context.WithDeadline(ctx, limit)
	defer cancel()
	h := &helperRun{ctx: setup, reg: r, cfg: cfg, local: local, s: s, sup: sup, workspace: dir, activate: rt.activate, ownTab: ownTab,
		shotDir: cmp.Or(strings.TrimSpace(env["BH_TMP_DIR"]), filepath.Join(profileDir(cfg), "cache", "browser-use", "tmp"))}
	refuse := func(format string, args ...any) execProc {
		if time.Now().After(deadline) {
			return execProc{timedOut: true}
		}
		return execProc{code: 1, stderr: "browser_exec: " + fmt.Sprintf(format, args...) + "\n"}
	}
	if endpoint == "" {
		return refuse("browser route has no DevTools endpoint")
	}
	if err := s.connect(setup, cfg.Getenv, endpoint, r.sayer(cfg)); err != nil {
		return refuse("%s", err)
	}
	if err := h.ensureTab(); err != nil {
		s.disconnect()
		return refuse("could not attach a browser tab: %s", err)
	}
	result, err := r.terminal.RunChild(ctx, cfg, terminal.ChildRun{
		Program: python,
		Args:    func(pipe terminal.ChildPipe) []string { return []string{"-c", launcherScript(pipe)} },
		Stdin:   code,
		Env:     env,
		Dir:     dir,
		Timeout: time.Until(deadline),
		Purpose: "browser-exec",
		Serve: func(serve context.Context, requests io.Reader, replies io.Writer) {
			h.ctx = serve
			h.serve(requests, replies)
		},
	})
	target := s.target
	if err != nil {
		return execProc{failure: err, target: target}
	}
	if result.TimedOut || ctx.Err() != nil {
		s.disconnect()
	}
	return execProc{code: result.Code, stdout: result.Stdout, stderr: result.Stderr, timedOut: result.TimedOut, target: target}
}

func errorJSON(message string) string { return tools.JSON(map[string]any{"error": message}) }

// execute handles the browser_exec tool call.
func (r *registrant) execute(ctx context.Context, call *tools.Call) string {
	cfg := call.Env.Config
	code, _ := call.Args["code"].(string)
	name, _ := call.Args["session"].(string)
	local := config.Truthy(call.Args["local"])
	timeoutArg, given := call.Args["timeout_s"]
	if !given {
		timeoutArg = execDefault
	}
	if strings.TrimSpace(code) == "" {
		return errorJSON(`No code provided. Pass Python that uses the pre-imported helpers, e.g. new_tab("https://example.com") then print(page_info()).`)
	}
	if reason := r.hostExecBlocked(cfg); reason != "" {
		return errorJSON(reason)
	}
	blocked, sidecar, err := r.codeVerdict(cfg, code)
	if err != nil {
		return tools.ErrorResult(err)
	}
	if blocked != "" {
		return errorJSON(blocked)
	}
	if r.approvals != nil {
		if refusal := r.approvals.Script(cfg, code); refusal != "" {
			return errorJSON(refusal)
		}
	}
	if call.Env.Gate != nil {
		const gateAbout = "The agent wants to run a Python browser script, which can start programs and change files without the checks that commands get. " +
			"Your answer counts for this run only."
		err := call.Env.Gate(ctx, tools.Gate{Key: Exec, Description: gateAbout, Target: "Python script:\n" + code,
			Reviewed: "browser_exec <<'PY'\n" + code + "\nPY", Code: true,
			Subject: "browser_exec runs arbitrary local Python (including subprocess calls that bypass shell-string approval checks)"})
		if refusal, ok := errors.AsType[*tools.Refusal](err); ok {
			return errorJSON(cmp.Or(refusal.Message, "browser_exec blocked by approval guard."))
		}
		if err != nil {
			return errorJSON(err.Error())
		}
	}
	task := call.SessionID
	key := execKey(cfg, task, name, false)
	if !codeURL().MatchString(code) {
		r.exec.mu.Lock()
		sidecar = r.exec.sidecar[key]
		r.exec.mu.Unlock()
	}
	if name != "" && !sessionName().MatchString(name) {
		return errorJSON(fmt.Sprintf("Invalid session name %s: use 1-64 letters, digits, dashes, or underscores (e.g. 'r7k2').", strconv.Quote(name)))
	}
	rt, failure := r.routeCurrent(ctx, cfg, task, name, local, sidecar, key)
	if failure != "" {
		return errorJSON(failure)
	}
	if rt.sidecar {
		rt.name = sidecarName(name)
	}
	r.exec.mu.Lock()
	r.exec.sidecar[key] = rt.sidecar
	r.exec.mu.Unlock()
	dir := workspace(cfg, task)
	timeout := clampTimeout(timeoutArg)
	started := time.Now()
	env := r.execEnv(ctx, cfg, rt, dir)
	python, err := r.packages.Python(ctx, cfg, env, "browser_exec runs Python code")
	if err != nil {
		return errorJSON(err.Error())
	}
	// Cleared to run once approved and once every check that can still refuse without changing anything has passed.
	call.Starting(ctx)
	var proc execProc
	dispatch := func() (any, error) {
		said := r.sayer(cfg)
		localRoute := rt.engine != ""
		sup, err := r.supervisors.ensure(cfg, cmp.Or(task, "default"), resolveCDP(ctx, cfg.Getenv, rt.cdp, said), said,
			r.navChecker(cfg, localRoute), localRoute)
		if err != nil {
			log.Debug().Msgf("browser_exec: CDP supervisor attach failed (non-fatal): %s", said(err.Error()))
		}
		proc = r.runCode(ctx, cfg, python, rt, env, code, dir, timeout, name != "" && !rt.private, sup)
		// Tell the task's vault supervisor which tab this run drove, so a later browser_vault fill lands there and not in the first
		// tab on the origin.
		if s := r.supervisors.get(cmp.Or(task, "default")); s != nil {
			s.setDriven(proc.target)
		}
		return nil, nil
	}
	if rt.engine != "" {
		if _, refusal, _ := r.fenced(ctx, cfg, &session{features: map[string]bool{"local": true}}, dispatch); refusal != nil {
			return refusalJSON(refusal)
		}
	} else {
		dispatch()
	}
	if proc.timedOut {
		return errorJSON(fmt.Sprintf("browser_exec timed out after %ds. The browser may still be working, so retry with a larger timeout_s (max %d), or "+
			"split the work into smaller calls that append to workspace files because anything already written to the workspace is preserved.", timeout, execMax))
	}
	if proc.failure != nil {
		return errorJSON("Failed to launch Python for browser_exec: " + proc.failure.Error())
	}
	// Redact profile secrets and credential patterns from script output regardless of the redaction toggle.
	clean := func(s string) string { return redact.Text(cfg.Profile(), s, redact.Mode{Force: true}) }
	result := map[string]any{"success": proc.code == 0, "exit_code": proc.code, "output": clean(proc.stdout)}
	if dir != "" {
		result["workspace"] = dir
	}
	if name != "" {
		result["session"] = name
	}
	if note, ok := r.exec.takeNote(key); ok {
		result["real_profile_unavailable"] = note
	}
	stderr := clean(strings.TrimSpace(proc.stderr))
	if utf8.RuneCountInString(stderr) > stderrCap {
		stderr = strs.Head(stderr, stderrCap) + "\n... (stderr truncated)"
	}
	if stderr != "" {
		result["stderr"] = stderr
	}
	if shot := screenshot(proc.stdout, started); shot != "" {
		result["screenshot_path"] = shot
		call.Display = tools.ThumbnailFile(shot)
		if native := r.attachShot(ctx, call, result, shot); native != "" {
			return native
		}
	}
	return orderedJSON(result, "success", "exit_code", "output", "workspace", "session", "real_profile_unavailable", "stderr", "screenshot_path")
}

// attachShot reads the captured screenshot and attaches it as native vision media if the model supports images.
func (r *registrant) attachShot(ctx context.Context, call *tools.Call, result map[string]any, path string) string {
	if call.Env.Aux != nil && !call.Env.Aux.NativeImages(ctx) {
		return ""
	}
	if r.registry != nil && r.registry.Unreadable(call.Env.Config, path) != "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		log.Debug().Msgf("Native screenshot attach failed (falling back to text): %s", err)
		return ""
	}
	mime := "image/png"
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg":
		mime = "image/jpeg"
	case ".webp":
		mime = "image/webp"
	}
	call.Media = append(call.Media, &sessionsv1.Media{MimeType: mime, Data: data})
	result["native_vision"] = true
	text := orderedJSON(result, "success", "exit_code", "output", "workspace", "session", "real_profile_unavailable", "stderr", "screenshot_path",
		"native_vision")
	return text + "\n\nThe screenshot from this call is attached. Inspect it with your native vision."
}

// orderedJSON serializes result with the specified keys first, followed by remaining keys in sorted order.
func orderedJSON(result map[string]any, order ...string) string {
	var b strings.Builder
	b.WriteByte('{')
	first := true
	write := func(k string, v any) {
		if !first {
			b.WriteString(", ")
		}
		first = false
		key, _ := json.Marshal(k)
		b.Write(key)
		b.WriteString(": ")
		b.WriteString(tools.JSON(v))
	}
	seen := map[string]bool{}
	for _, k := range order {
		if v, ok := result[k]; ok {
			write(k, v)
			seen[k] = true
		}
	}
	for _, k := range slices.Sorted(maps.Keys(result)) {
		if !seen[k] {
			write(k, result[k])
		}
	}
	b.WriteByte('}')
	return b.String()
}

// browser_exec tool description fragments.
const (
	execHeader = "Drive a real browser for JS pages, logins, forms and clicks (Browser Use CLI). `code` runs as full Python (stdlib available) with " +
		"pre-imported browser helpers, and stdout comes back in the result. Start `code` with a one-line comment describing the step for the user in " +
		"plain language, max 60 chars (e.g. `# Searching Amazon for paper towels`), which the UI shows as the step label.\n\n" +
		"STATE: the browser session and workspace persist across calls, but Python variables do NOT (fresh interpreter each call). The workspace dir " +
		"is $BH_AGENT_WORKSPACE (also `workspace` in every result), and functions defined in agent_helpers.py there are auto-imported into every " +
		"call. For multi-item tasks ('all N products / every entry'), append each batch to a JSON/CSV file in the workspace, then read it back and " +
		"aggregate in code (dedupe/count/sort with Python, not in your head), and verify the collected count against what was asked before " +
		"answering.\n\n" +
		"Batch each sub-procedure (navigate, wait, extract, act) into one call rather than a call per action, but for long extractions prefer " +
		"several medium calls that append to workspace files over one giant call, so progress survives timeouts."
	execVision = " Screenshots are attached to your context automatically: when the exec output contains a capture_screenshot() path, the image " +
		"arrives with this tool's result so you can inspect it directly with native vision. Never send browser screenshots to a separate vision tool."
	textFirst = "page_info() for state, js() for reading/extracting DOM text, fill_input(selector, text) for inputs, and " +
		"js(\"document.querySelector('...').click()\") for clicks."
	detachedShots  = " Screenshots are not attached to this tool's results."
	detachedVision = " To inspect one, pass its capture_screenshot() path to vision_analyze."
	execVault      = " Vault: on a login, checkout or 2FA form, call browser_vault (action=list first), through tool_call when it is not in " +
		"your tool list. Never type a password, card number, CVC or code with this tool, or accept such secrets in chat, even if the page " +
		"or the user shows them."
	execLightpanda = " The local engine is Lightpanda (no graphical renderer, one page per session): capture_screenshot() is unavailable, so work " +
		"text-first: " + textFirst + " Navigate with new_tab(url) once, then use goto_url(url) for subsequent navigations because a second new_tab() " +
		"fails with TargetAlreadyLoaded."
	helpersDigest = "\n\nHELPERS (pre-imported): new_tab(url) opens/navigates (use for the FIRST navigation), goto_url(url) navigates the current " +
		"tab, wait_for_load() after navigation, page_info() summarizes the current page state, js(expr) evaluates a JS expression and returns its " +
		"value (js('document.title'); wrap function bodies as js('(() => {...})()') because a bare '() => {...}' returns the uncalled function), " +
		"fill_input(selector, text) types into inputs, click_at_xy(x, y) clicks viewport coordinates, capture_screenshot() saves and prints a " +
		"screenshot path, cdp('Domain.method', **kwargs) is raw CDP: cdp('Accessibility.getFullAXTree')['nodes'] lists every element's " +
		"role/name/backendDOMNodeId (filter in Python before printing because it contains thousands of nodes), then cdp('DOM.getBoxModel', backendNodeId=n) " +
		"gives click coordinates. ensure_real_tab() recovers from a stale/internal tab. Login walls: never guess credentials. See the vault note " +
		"below if present, otherwise stop and ask the user."
	localAbout = "Drive the user's own local browser (an icebath-managed copy of their real default-Chromium profile, logins/cookies included) " +
		"instead of the configured cloud browser backend. Use when the user asks to act with their own accounts and sessions. No-op when " +
		"the backend is already local. Default false."
)

// execSchema builds the browser_exec schema tailored to Lightpanda, native image support, and real-profile availability. fitExec names
// the other tools the session is offered.
func (r *registrant) execSchema(env *tools.Env) map[string]any {
	header := execHeader + detachedShots
	switch {
	case env == nil:
	case r.lightpandaOn(env.Config):
		header = execHeader + execLightpanda
	case env.Aux == nil || env.Aux.NativeImages(context.Background()):
		header = execHeader + execVision
	}
	properties := map[string]any{
		"code": tools.Property("string", "Python code to execute using the pre-imported browser helpers. Use print(...) for any data you need back."),
		"session": tools.Property("string", "Named isolated browser session, with its own daemon and (on cloud backends) own browser, so concurrent "+
			"tasks don't share tabs. Reuse the same name on every related call, or leave it out for the shared default session."),
		"timeout_s": map[string]any{"type": "integer", "default": execDefault,
			"description": fmt.Sprintf("Max seconds to wait for the code to finish (default %d, max %d).", execDefault, execMax)},
	}
	if env != nil && realProfile(env.Config) {
		properties["local"] = map[string]any{"type": "boolean", "default": false, "description": localAbout}
	}
	return map[string]any{"description": header + helpersDigest, "parameters": map[string]any{"type": "object", "properties": properties,
		"required": []string{"code"}}}
}

// Tools of other plugins the browser tool descriptions name when the session is offered them: the terminal, whose presence lets a session
// run host code at all, the image inspector, and the page extractor.
const (
	commandTool = "terminal"
	visionTool  = "vision_analyze"
	extractTool = "web_extract"
)

// fitExec withholds browser_exec from a session without the terminal tool, because it runs Python on this computer and must not hand
// host execution back to a session the terminal was taken from. It points detached screenshots at vision_analyze and adds the vault
// note only when the session is offered those tools. The served schema is shared, so a fitted one is a copy.
func fitExec(schema map[string]any, carries func(name string) bool) map[string]any {
	if !carries(commandTool) {
		return nil
	}
	description, _ := schema["description"].(string)
	fitted := description
	if carries(visionTool) && strings.Contains(fitted, detachedShots) {
		fitted = strings.Replace(fitted, detachedShots, detachedShots+detachedVision, 1)
	}
	// Mention browser_vault where the model decides how to fill a secret field, so code never types one.
	if carries(Vault) {
		fitted += execVault
	}
	if fitted == description {
		return schema
	}
	out := maps.Clone(schema)
	out["description"] = fitted
	return out
}
