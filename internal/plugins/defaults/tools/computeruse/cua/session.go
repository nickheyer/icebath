package cua

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// errDeadline indicates a driver MCP call timed out with an unknown effect.
var errDeadline = errors.New("cua-driver call timed out")

// Result is a driver tool response normalized across the MCP and CLI transports.
type Result struct {
	// Joined text parts, decoded as JSON when they hold a JSON value.
	Data any
	// Base64 images and their MIME types, index for index (empty when a part carried no type).
	Images []string
	Mimes  []string
	// structuredContent of the reply, or nil when absent.
	Structured map[string]any
	IsError    bool
}

// unknownOutcomeText returns the error message for a non-replayable failure code with unknown screen effects, with {name} standing for
// the tool, or "" for any other code.
func unknownOutcomeText(code string) string {
	switch code {
	case "transport_outcome_unknown":
		return "cua-driver transport failed during {name}. The action outcome is unknown, so icebath did not replay it. Take fresh state " +
			"before deciding whether to act again."
	case "timeout_outcome_unknown":
		return "cua-driver MCP call {name} timed out. The action outcome is unknown and may still have taken effect on the remote screen. " +
			"The session has been marked suspect and will be recreated before the next computer-use call. Take fresh state before deciding " +
			"whether to act again."
	}
	return ""
}

// unknownOutcome builds an error envelope for a call that cannot be safely replayed.
func unknownOutcome(name string, cause error, code string) *Result {
	message := strings.ReplaceAll(unknownOutcomeText(code), "{name}", name)
	return &Result{IsError: true, Data: message, Images: []string{}, Mimes: []string{}, Structured: map[string]any{"ok": false, "code": code,
		"message": message, "operation": name, "next_step": "fresh_state", "detail": cause.Error()}}
}

// extract converts a raw MCP tools/call result into an envelope.
func extract(result map[string]any) *Result {
	out := &Result{Images: []string{}, Mimes: []string{}, IsError: result["isError"] == true}
	var chunks []string
	content, _ := result["content"].([]any)
	for _, raw := range content {
		part, _ := raw.(map[string]any)
		switch part["type"] {
		case "text":
			if text, _ := part["text"].(string); text != "" {
				chunks = append(chunks, text)
			} else {
				chunks = append(chunks, "")
			}
		case "image":
			if data, _ := part["data"].(string); data != "" {
				mime, _ := part["mimeType"].(string)
				out.Images, out.Mimes = append(out.Images, data), append(out.Mimes, mime)
			}
		}
	}
	if len(chunks) > 0 {
		var kept []string
		for _, c := range chunks {
			if c != "" {
				kept = append(kept, c)
			}
		}
		joined := strings.Join(kept, "\n")
		out.Data = joined
		if s := strings.TrimSpace(joined); strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") {
			var parsed any
			if json.Unmarshal([]byte(joined), &parsed) == nil {
				out.Data = parsed
			}
		}
	}
	if structured, ok := result["structuredContent"].(map[string]any); ok && len(structured) > 0 {
		out.Structured = structured
	}
	return out
}

// text concatenates envelope data and structured content for error classification.
func (e *Result) text() string {
	var chunks []string
	for _, value := range []any{e.Data, e.Structured} {
		switch v := value.(type) {
		case nil:
		case string:
			chunks = append(chunks, v)
		case map[string]any:
			if len(v) > 0 {
				text, _ := json.Marshal(v)
				chunks = append(chunks, string(text))
			}
		default:
			text, _ := json.Marshal(v)
			chunks = append(chunks, string(text))
		}
	}
	return strings.Join(chunks, "\n")
}

// endedSession reports whether the driver rejected a call because the declared session ended.
func (e *Result) endedSession() bool {
	if e == nil || !e.IsError {
		return false
	}
	message := strings.ToLower(e.text())
	return strings.Contains(message, "session") && strings.Contains(message, "start_session") &&
		(strings.Contains(message, "has ended") || strings.Contains(message, "session ended"))
}

// Session lifecycle tools exempt from automatic reconnect-before-call logic.
var lifecycleCalls = []string{"start_session", "end_session"}

// Read-only tools safe to retry after a transport failure.
var replaySafe = []string{"get_cursor_position", "get_displays", "get_screen_size", "get_window_state", "list_apps", "list_windows"}

// Maximum duration allowed for initial MCP server startup.
const readyTimeout = 30 * time.Second

// session manages the cua-driver MCP connection, with automatic reconnects and CLI fallback for reads.
type session struct {
	driver *Driver
	config *config.Config
	daemon *daemon

	mu      sync.Mutex
	started atomic.Bool

	state        sync.Mutex
	client       *client
	capabilities map[string]map[string]bool
	schemas      map[string]map[string]any
	// Cached accepts verdicts keyed by tool, property, and JSON value, cleared whenever the schemas change.
	fits map[string]bool

	suspect    atomic.Bool
	declared   string
	generation int
	// Driver on the user's own computer reached through its shell, or nil for a driver on this computer.
	remote *device
	// Invoked when the transport reconnects to clear cached element tokens and targets.
	reset func()
}

func newSession(d *Driver, cfg *config.Config, daemon *daemon) *session {
	return &session{driver: d, config: cfg, daemon: daemon, capabilities: map[string]map[string]bool{}, schemas: map[string]map[string]any{},
		fits: map[string]bool{}}
}

// open connects and initializes the MCP server within readyTimeout.
func (s *session) open(ctx context.Context) error {
	phase := "binary-check"
	type opened struct {
		c   *client
		err error
	}
	done := make(chan opened, 1)
	var mu sync.Mutex
	set := func(p string) {
		mu.Lock()
		phase = p
		mu.Unlock()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readyTimeout)
	defer cancel()
	go func() {
		c, err := s.connect(ctx, set)
		done <- opened{c, err}
	}()
	var got opened
	select {
	case got = <-done:
	case <-ctx.Done():
		go func() {
			if late := <-done; late.c != nil {
				late.c.close()
			}
		}()
		mu.Lock()
		stuck := phase
		mu.Unlock()
		return fmt.Errorf("cua-driver session was not ready after %ds (stuck at %s). Run Health in /computer and check "+
			"the icebath log for phase timings.", int(readyTimeout.Seconds()), cmp.Or(stuck, "unknown"))
	}
	if got.err != nil {
		return fmt.Errorf("cua-driver session setup failed: %w", got.err)
	}
	s.state.Lock()
	s.client = got.c
	s.state.Unlock()
	s.generation++
	if s.generation > 1 {
		s.transportReset()
	}
	return nil
}

// connect launches the MCP server (via daemon proxy, sandbox, or local binary) and completes initialization.
func (s *session) connect(ctx context.Context, phase func(string)) (*client, error) {
	start := time.Now()
	binary, err := s.driver.Command(s.config, "")
	if err != nil {
		return nil, err
	}
	// Sandboxed desktops run cua-driver inside the container, so no host binary is required.
	var sandboxed []string
	var sandboxEnv map[string]string
	if s.daemon == nil || binary == "" {
		if sandboxed, sandboxEnv, err = s.driver.Sandboxed(ctx, s.config); err != nil {
			return nil, err
		}
	}
	if binary == "" && sandboxed == nil {
		return nil, errors.New(InstallHint)
	}
	phase("manifest-discovery")
	var command string
	var args []string
	var env map[string]string
	switch {
	case s.daemon != nil:
		if command, args, err = s.daemon.proxy(); err != nil {
			return nil, err
		}
		env = s.daemon.env()
	case sandboxed != nil:
		command, args, env = sandboxed[0], sandboxed[1:], sandboxEnv
	default:
		command, args = s.driver.launch(ctx, s.config, binary)
		env = s.driver.Env(s.config)
	}
	manifested := time.Now()
	c, err := open(command, args, env, s.driver.host.Supervisor)
	if err != nil {
		return nil, err
	}
	phase("mcp-initialize")
	if _, err := c.initialize(ctx); err != nil {
		c.close()
		return nil, err
	}
	initialized := time.Now()
	phase("capability-discovery")
	s.discover(ctx, c)
	log.Info().Msgf("cua-driver session ready in %.1fs (manifest=%.1fs, mcp_init=%.1fs)", time.Since(start).Seconds(),
		manifested.Sub(start).Seconds(), initialized.Sub(manifested).Seconds())
	return c, nil
}

// discover caches tool capabilities and input schemas from tools/list.
func (s *session) discover(ctx context.Context, c *client) {
	list, err := c.tools(ctx)
	if err != nil {
		log.Debug().Err(err).Msg("cua-driver tools/list capability discovery failed")
		s.record(nil)
		return
	}
	tools, _ := list["tools"].([]any)
	s.record(tools)
}

// record replaces the cached capability tokens and input schemas with those of the listed tools.
func (s *session) record(tools []any) {
	capabilities, schemas := map[string]map[string]bool{}, map[string]map[string]any{}
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		name, ok := tool["name"].(string)
		if !ok {
			continue
		}
		set := map[string]bool{}
		listed, _ := tool["capabilities"].([]any)
		for _, c := range listed {
			if text, ok := c.(string); ok {
				set[text] = true
			}
		}
		capabilities[name] = set
		schema, _ := tool["inputSchema"].(map[string]any)
		if schema == nil {
			schema, _ = tool["input_schema"].(map[string]any)
		}
		if schema == nil {
			schema = map[string]any{}
		}
		schemas[name] = schema
	}
	s.state.Lock()
	s.capabilities, s.schemas, s.fits = capabilities, schemas, map[string]bool{}
	s.state.Unlock()
}

// start ensures the MCP or remote device session is open.
func (s *session) start(ctx context.Context) error {
	_, err := s.ensureStarted(ctx)
	return err
}

// ensureStarted opens the MCP or remote device session if not already started and reports whether this call opened it.
func (s *session) ensureStarted(ctx context.Context) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started.Load() {
		return false, nil
	}
	if s.remote != nil {
		if err := s.remote.start(ctx, s); err != nil {
			return false, err
		}
		s.generation++
		if s.generation > 1 {
			// A restarted daemon voids every element token the previous one issued.
			s.transportReset()
		}
		s.started.Store(true)
		return true, nil
	}
	if err := s.open(ctx); err != nil {
		return false, err
	}
	s.started.Store(true)
	return true, nil
}

// stop closes the active MCP client.
func (s *session) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started.Swap(false) {
		if s.remote != nil {
			s.remote.stop()
			return
		}
		s.closeClient()
	}
}

// reachable reports whether a driver call can run now without asking the user for permission.
func (s *session) reachable() bool {
	if s.remote == nil {
		return true
	}
	asker, ok := s.remote.shell.(Asker)
	return !ok || asker.Unasked(context.Background())
}

func (s *session) closeClient() {
	s.state.Lock()
	c := s.client
	s.client = nil
	s.state.Unlock()
	if c != nil {
		if err := c.close(); err != nil {
			log.Warn().Err(err).Msg("cua-driver shutdown error")
		}
	}
}

func (s *session) transportReset() {
	if s.reset != nil {
		s.reset()
	}
}

// supports reports whether capability is advertised for tool (or any tool if empty).
func (s *session) supports(capability, tool string) bool {
	s.state.Lock()
	defer s.state.Unlock()
	if tool != "" {
		return s.capabilities[tool][capability]
	}
	for _, set := range s.capabilities {
		if set[capability] {
			return true
		}
	}
	return false
}

// has reports whether the driver advertised tool.
func (s *session) has(tool string) bool {
	s.state.Lock()
	defer s.state.Unlock()
	_, ok := s.capabilities[tool]
	return ok
}

// takes reports whether tool's input schema includes property.
func (s *session) takes(tool, property string) bool {
	s.state.Lock()
	defer s.state.Unlock()
	props, _ := s.schemas[tool]["properties"].(map[string]any)
	_, ok := props[property]
	return ok
}

// accepts reports whether value is valid for property in tool's live input schema. Presence alone is not enough for enums such as
// get_window_state.tree_format. A missing or invalid schema, or one that refers outside itself, fails closed.
func (s *session) accepts(tool, property string, value any) bool {
	encoded, err := json.Marshal(value)
	if err != nil {
		return false
	}
	key := tool + "\x00" + property + "\x00" + string(encoded)
	s.state.Lock()
	schema := s.schemas[tool]
	known, cached := s.fits[key]
	s.state.Unlock()
	if cached {
		return known
	}
	props, _ := schema["properties"].(map[string]any)
	valid := false
	if _, ok := props[property]; ok {
		if valid, err = valueFits(schema, property, value); err != nil {
			log.Debug().Err(err).Msgf("cua-driver input value schema validation failed for %s.%s", tool, property)
			valid = false
		}
	}
	s.state.Lock()
	if s.fits != nil {
		s.fits[key] = valid
	}
	s.state.Unlock()
	return valid
}

func (s *session) discovered() bool {
	s.state.Lock()
	defer s.state.Unlock()
	return len(s.capabilities) > 0
}

// closedErr reports whether err indicates a broken stdio stream that reconnecting can recover.
func closedErr(err error) bool {
	return errors.Is(err, errClosed) || errors.Is(err, syscall.EPIPE) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe)
}

// transientErr reports whether err is a transient daemon proxy error.
func transientErr(err error) bool {
	msg := err.Error()
	for _, needle := range []string{"Resource temporarily unavailable", "os error 35", "daemon transport error", "daemon proxy"} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// once sends a single MCP tools/call request with the specified timeout.
func (s *session) once(ctx context.Context, name string, args map[string]any, timeout time.Duration) (*Result, error) {
	s.state.Lock()
	c := s.client
	s.state.Unlock()
	if c == nil {
		return nil, errors.New("cua-driver session has no active MCP client")
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	raw, err := c.call(ctx, name, args)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, errDeadline
	}
	if err != nil {
		return nil, err
	}
	return extract(raw), nil
}

// redeclare re-registers the public session label via start_session.
func (s *session) redeclare(ctx context.Context, timeout time.Duration, failure string) (bool, error) {
	args := map[string]any{"session": nil}
	if s.declared != "" {
		args["session"] = s.declared
	}
	var (
		result *Result
		err    error
	)
	if s.remote != nil {
		result, err = s.remote.call(ctx, s, "start_session", args, timeout)
	} else {
		result, err = s.once(ctx, "start_session", args, timeout)
	}
	if err != nil {
		return false, err
	}
	if result.IsError {
		log.Warn().Msgf(failure, s.declared, result.text())
	}
	return !result.IsError, nil
}

// recreate starts or restarts the MCP session and redeclares the session label.
func (s *session) recreate(ctx context.Context, name string, timeout time.Duration, message string, restart, clearSuspect bool) error {
	log.Warn().Msgf(message, name)
	if !restart {
		if err := s.start(ctx); err != nil {
			return err
		}
	} else {
		err := func() error {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.started.Swap(false) {
				s.closeClient()
			}
			s.state.Lock()
			s.capabilities, s.schemas, s.fits = map[string]map[string]bool{}, map[string]map[string]any{}, map[string]bool{}
			s.state.Unlock()
			if err := s.open(ctx); err != nil {
				return err
			}
			s.started.Store(true)
			return nil
		}()
		if err != nil {
			return err
		}
		if clearSuspect {
			s.suspect.Store(false)
		}
	}
	if s.declared != "" {
		if _, err := s.redeclare(ctx, timeout, "failed to restore cua-driver session label %s: %s"); err != nil {
			return err
		}
	}
	return nil
}

// call executes a driver tool call with session recovery, fail-closed timeouts, and read-only CLI fallback.
func (s *session) call(ctx context.Context, name string, args map[string]any, timeout time.Duration) (*Result, error) {
	if s.remote != nil {
		return s.remoteCall(ctx, name, args, timeout)
	}
	if !slices.Contains(lifecycleCalls, name) {
		if s.suspect.Load() {
			if err := s.recreate(ctx, name, timeout, "cua-driver session marked suspect after prior timeout, recreating before %s", true,
				true); err != nil {
				return nil, err
			}
		}
		if !s.started.Load() {
			if err := s.recreate(ctx, name, timeout, "cua-driver session inactive on %s, restarting before call", false, false); err != nil {
				return nil, err
			}
		}
	}
	if !s.started.Load() {
		return nil, errors.New("cua-driver session not started")
	}
	result, err := s.once(ctx, name, args, timeout)
	if err != nil {
		switch {
		case errors.Is(err, errDeadline):
			s.suspect.Store(true)
			log.Warn().Msgf("cua-driver MCP timed out on %s; marking session suspect for recreation", name)
			return unknownOutcome(name, err, "timeout_outcome_unknown"), nil
		case transientErr(err):
			if !slices.Contains(replaySafe, name) {
				s.transportReset()
				return unknownOutcome(name, err, "transport_outcome_unknown"), nil
			}
			log.Warn().Msgf("cua-driver MCP transport failed on %s (%v); falling back to CLI", name, err)
			return s.viaCLI(ctx, name, args, timeout)
		case !closedErr(err):
			return nil, err
		}
		if rerr := s.recreate(ctx, name, timeout, "cua-driver MCP session closed during %s, reconnecting", true, false); rerr != nil {
			return nil, rerr
		}
		if !slices.Contains(replaySafe, name) {
			return unknownOutcome(name, err, "transport_outcome_unknown"), nil
		}
		if result, err = s.once(ctx, name, args, timeout); err != nil {
			return nil, err
		}
	}
	declared, _ := args["session"].(string)
	switch {
	case name == "start_session" && !result.IsError && declared != "":
		s.declared = declared
	case result.endedSession():
		if s.declared != "" && !slices.Contains(lifecycleCalls, name) {
			log.Warn().Msgf("cua-driver session %s ended during %s, restarting session and retrying", s.declared, name)
			revived, err := s.redeclare(ctx, timeout, "failed to restart cua-driver session %s: %s")
			if err != nil {
				return nil, err
			}
			if revived {
				if result, err = s.once(ctx, name, args, timeout); err != nil {
					return nil, err
				}
			}
		}
	case name == "end_session" && !result.IsError && s.declared != "" && declared == s.declared:
		s.declared = ""
	}
	return result, nil
}

// Maximum CLI fallback retry attempts with exponential backoff starting at 500ms.
const cliAttempts = 4

// errDaemonDown reports that cua-driver call found no daemon socket to talk to.
var errDaemonDown = errors.New("daemon is not running")

// parseCLI returns the JSON value a cua-driver call printed, false when it printed none yet (a congestion warning or empty output),
// or errDaemonDown when the CLI found no daemon.
func parseCLI(stdout, stderr string) (any, bool, error) {
	if strings.Contains(stdout, "daemon is not running") || strings.Contains(stderr, "daemon is not running") {
		return nil, false, errDaemonDown
	}
	text := strings.TrimSpace(stdout)
	start := -1
	for _, i := range []int{strings.Index(text, "{"), strings.Index(text, "[")} {
		if i != -1 && (start == -1 || i < start) {
			start = i
		}
	}
	if start != -1 {
		var parsed any
		if json.Unmarshal([]byte(text[start:]), &parsed) == nil {
			return parsed, true, nil
		}
	}
	return nil, false, nil
}

// cliJSON runs cua-driver call with retries until valid JSON is returned, aborting immediately if the daemon is down.
func cliJSON(ctx context.Context, argv []string, env map[string]string, name string, timeout time.Duration) (any, error) {
	backoff, last := 500*time.Millisecond, ""
	for attempt := range cliAttempts {
		out, err := run(ctx, argv, max(15*time.Second, timeout), env, nil)
		if err != nil {
			return nil, fmt.Errorf("cua-driver CLI fallback for %s failed to spawn: %v", name, err)
		}
		last = cmp.Or(strings.TrimSpace(out.stdout), strings.TrimSpace(out.stderr))
		parsed, found, err := parseCLI(out.stdout, out.stderr)
		if errors.Is(err, errDaemonDown) {
			return nil, fmt.Errorf("cua-driver CLI fallback for %s unavailable: the system cua-driver daemon is not running "+
				"(required by CLI transport, not MCP).", name)
		}
		if found {
			return parsed, nil
		}
		if attempt < cliAttempts-1 {
			log.Warn().Msgf("cua-driver CLI fallback for %s returned non-JSON (attempt %d/%d), retrying in %.1fs", name, attempt+1,
				cliAttempts, backoff.Seconds())
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
			backoff *= 2
		}
	}
	return nil, fmt.Errorf("cua-driver CLI fallback for %s did not return JSON after %d attempts: %s", name, cliAttempts, last)
}

// cliEnvelope converts parsed CLI JSON output into an envelope, loading any external screenshot file.
func cliEnvelope(parsed any, shot string) *Result {
	obj, ok := parsed.(map[string]any)
	if !ok {
		return &Result{Images: []string{}}
	}
	out := &Result{Images: []string{}, Structured: obj, IsError: obj["isError"] == true || obj["is_error"] == true}
	image, _ := obj["screenshot_png_b64"].(string)
	path, _ := obj["screenshot_file_path"].(string)
	if path = cmp.Or(path, shot); image == "" && path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			image = base64.StdEncoding.EncodeToString(raw)
		} else if !errors.Is(err, os.ErrNotExist) {
			log.Debug().Msgf("cua-driver CLI fallback: failed reading %s: %v", path, err)
		}
	}
	if tree, ok := obj["tree_markdown"]; ok {
		out.Data = tree
		if count, ok := obj["element_count"]; ok && count != nil && tree != nil {
			out.Data = fmt.Sprintf("%v elements\n%v", number(count), tree)
		}
	}
	if image != "" {
		out.Images = []string{image}
	}
	return out
}

// number formats whole float64 values as int64 for Python-compatible display.
func number(v any) any {
	if f, ok := v.(float64); ok && f == float64(int64(f)) {
		return int64(f)
	}
	return v
}

// viaCLI executes a driver tool via `cua-driver call`, staging get_window_state screenshots through a scratch file.
func (s *session) viaCLI(ctx context.Context, name string, args map[string]any, timeout time.Duration) (*Result, error) {
	if s.remote != nil {
		// The user's computer is only reached through cua-driver call, so the fallback is the same transport.
		return s.remoteCall(ctx, name, args, timeout)
	}
	call := map[string]any{}
	for k, v := range args {
		call[k] = v
	}
	shot := ""
	if _, given := call["screenshot_out_file"]; name == "get_window_state" && !given {
		f, err := os.CreateTemp(terminal.Scratch(s.config.ProfileDir(s.config.Profile())), "cua_shot_*.png")
		if err != nil {
			return nil, err
		}
		shot = f.Name()
		f.Close()
		call["screenshot_out_file"] = shot
		defer os.Remove(shot)
	}
	binary, err := s.driver.Command(s.config, "")
	if err != nil {
		return nil, err
	}
	if binary == "" {
		return nil, errors.New(InstallHint)
	}
	env, socket := s.driver.Env(s.config), []string{}
	if s.daemon != nil {
		command, _, err := s.daemon.proxy()
		if err != nil {
			return nil, err
		}
		binary, env, socket = command, s.daemon.env(), []string{"--socket", s.daemon.socket}
	}
	encoded, err := json.Marshal(call)
	if err != nil {
		return nil, err
	}
	parsed, err := cliJSON(ctx, append([]string{binary, "call", name, string(encoded)}, socket...), env, name, timeout)
	if err != nil {
		return nil, err
	}
	return cliEnvelope(parsed, shot), nil
}

// remoteCall runs a driver tool on the user's computer, starting its daemon and redeclaring any active session label first when
// needed, and reviving an ended session identically to the local transport.
func (s *session) remoteCall(ctx context.Context, name string, args map[string]any, timeout time.Duration) (*Result, error) {
	if !s.started.Load() {
		if name == "end_session" {
			return nil, errors.New("cua-driver session not started")
		}
		opened, err := s.ensureStarted(ctx)
		if err != nil {
			return nil, err
		}
		if opened && s.declared != "" && !slices.Contains(lifecycleCalls, name) {
			if _, err := s.redeclare(ctx, timeout, "failed to restore cua-driver session label %s: %s"); err != nil {
				return nil, err
			}
		}
	}
	result, err := s.remote.call(ctx, s, name, args, timeout)
	if err != nil {
		return nil, err
	}
	declared, _ := args["session"].(string)
	switch {
	case name == "start_session" && !result.IsError && declared != "":
		s.declared = declared
	case result.endedSession():
		if s.declared != "" && !slices.Contains(lifecycleCalls, name) {
			log.Warn().Msgf("cua-driver session %s ended during %s, restarting session and retrying", s.declared, name)
			revived, err := s.redeclare(ctx, timeout, "failed to restart cua-driver session %s: %s")
			if err != nil {
				return nil, err
			}
			if revived {
				if result, err = s.remote.call(ctx, s, name, args, timeout); err != nil {
					return nil, err
				}
			}
		}
	case name == "end_session" && !result.IsError && s.declared != "" && declared == s.declared:
		s.declared = ""
	}
	return result, nil
}
