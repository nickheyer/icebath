package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	raftconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/raft/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// tokenHeader authenticates incoming Raft wake and activity requests.
const tokenHeader = "x-raft-bridge-token"

// wake is the synthetic prompt delivered to the agent on a wake hint.
const wake = "Raft wake hint received. New Raft messages may be pending. If you have not read the Raft manual in this session, run " +
	"`raft manual get raft-cli-overview` before using Raft commands."

// wakeIDs lists JSON fields checked in order for a wake event ID.
var wakeIDs = []string{"eventId", "attemptId", "messageId", "delivery_id", "wake_id", "id"}

// chatTitle is the display title for Raft sessions.
const chatTitle = "Raft channel"

// hintOf templates the Raft CLI instructions shown to the agent.
const hintOf = "You are connected to Raft via an external-agent channel. Run `raft --profile {profile} profile show` to confirm which " +
	"agent profile is active. Run `raft --profile {profile} manual get raft-cli-overview` to learn available Raft commands. Always pass " +
	"`--profile {profile}` to every raft CLI call."

// endLimit bounds bridge shutdown wait; mostEarly caps consecutive early exits before failing.
const (
	endLimit  = 5 * time.Second
	mostEarly = 5
)

// Test hooks for locating and running the raft CLI.
var (
	locate = program
	run    = execute
)

// profileOf returns the configured Raft profile slug.
func profileOf(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(raftconfig.Profile))
}

// on reports whether Raft is enabled and has a configured profile.
func on(cfg *config.Config) bool {
	return cfg.GetBool(gatewayconfig.Enabled(raftconfig.Name)) && profileOf(cfg) != ""
}

func Register(registry *gateway.Registry, sandboxes *terminal.Terminal) *Activity {
	kept := &Activity{queues: map[string]*queue{}, sessions: map[string]bool{}, turns: map[string]bool{}, prompted: map[string]bool{}}
	registry.Register(gateway.Platform{
		Name:  raftconfig.Name,
		Title: "Raft",
		About: "A Raft workspace your agent takes part in",
		// Raft outbound replies go through the raft CLI, not gateway Send.
		Soundless: true,
		Hint:      strings.ReplaceAll(hintOf, "{profile}", "your-agent-profile"),
		HintOf: func(cfg *config.Config) string {
			return strings.ReplaceAll(hintOf, "{profile}", strs.Filled(profileOf(cfg), "your-agent-profile"))
		},
		// Map address directly to the target Raft runtime session.
		Address: func(address string) gateway.Chat {
			return gateway.Chat{ID: strings.TrimSpace(address), Kind: gateway.Direct}
		},
		Access: raftconfig.Shape,
		Ready:  func(cfg *config.Config) bool { return profileOf(cfg) != "" },
		Connect: func(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
			return connect(ctx, link, kept, sandboxes)
		},
	})
	return kept
}

// program locates the configured raft executable or searches PATH.
func program(named string, env map[string]string) string {
	key, _ := terminal.PathKey(env)
	return packages.Which(strs.Filled(fsx.ExpandHome(strings.TrimSpace(named)), "raft"), env[key])
}

// channel runs the local Raft wake/activity HTTP listener and optional bridge subprocess.
type channel struct {
	link *gateway.Link
	// Terminal host providing child environment and process supervision.
	sandboxes *terminal.Terminal
	// Configured Raft profile, runtime session, wake path, auth token, and max body size.
	profile, session, path, token string
	limit                         int64
	queue                         *queue
	leave                         func()
	stop                          context.CancelFunc
	done                          chan struct{}
}

func connect(_ context.Context, link *gateway.Link, kept *Activity, sandboxes *terminal.Terminal) (gateway.Connection, error) {
	cfg := link.Config
	c := &channel{link: link, profile: profileOf(cfg), session: strings.TrimSpace(cfg.GetString(raftconfig.Session)),
		path: strings.TrimSpace(cfg.GetString(raftconfig.Path)), token: strings.TrimSpace(cfg.GetString(raftconfig.BridgeToken)),
		limit: int64(cfg.GetInt(raftconfig.MaxBody)), queue: &queue{limit: queueLimit}, sandboxes: sandboxes, done: make(chan struct{})}
	if c.profile == "" {
		return nil, errors.New("Raft Agent profile is not set. Configure it in /settings raft.")
	}
	if !strings.HasPrefix(c.path, "/") {
		c.path = "/" + c.path
	}
	if c.path == "/health" || c.path == "/activity" || c.path == "/activity/drain" {
		return nil, fmt.Errorf("Path %s is reserved for Raft internal endpoints. Choose another path in /settings raft.", c.path)
	}
	if c.token == "" {
		c.token = strs.Random(64)
	}
	host := strings.TrimSpace(cfg.GetString(raftconfig.Host))
	written := net.JoinHostPort(link.Written(raftconfig.Host), link.Written(raftconfig.Port))
	bound, err := link.Serve(net.JoinHostPort(host, strconv.Itoa(cfg.GetInt(raftconfig.Port))), written, c)
	if err != nil {
		return nil, err
	}
	c.leave = kept.join(link.Profile(), c.queue)
	running, stop := context.WithCancel(link.Context())
	c.stop = stop
	// Loopback endpoint used by the local raft bridge process.
	_, port, _ := net.SplitHostPort(bound)
	reach := host
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		reach = "127.0.0.1"
	}
	endpoint := "http://" + net.JoinHostPort(reach, port) + c.path
	found := locate(cfg.GetString(raftconfig.Program), c.environ())
	if found == "" {
		// Still accept wake hints from a remote or sandboxed raft bridge.
		link.Tell("Raft CLI not found locally; listening for external wake hints at " + endpoint + " using the configured token. Install raft " +
			"from https://raft.build or set Program in /settings raft.")
		close(c.done)
		return c, nil
	}
	go func() {
		defer close(c.done)
		c.bridge(running, found, endpoint)
	}()
	return c, nil
}

func (c *channel) Identity() gateway.Person {
	return gateway.Person{ID: c.profile, Name: c.profile, Bot: true}
}

// Describe returns direct chat metadata for a Raft runtime session.
func (c *channel) Describe(_ context.Context, id string) (gateway.Chat, error) {
	return gateway.Chat{ID: strings.TrimSpace(id), Kind: gateway.Direct, Title: chatTitle}, nil
}

func (c *channel) Close() error {
	c.stop()
	select {
	case <-c.done:
	case <-time.After(endLimit + 2*time.Second):
	}
	c.leave()
	return nil
}

// Send is a no-op because the agent responds via raft CLI commands.
func (c *channel) Send(context.Context, gateway.Chat, gateway.Outgoing) (gateway.Sent, error) {
	return gateway.Sent{}, nil
}

// bridge supervises `raft agent bridge` and restarts it with backoff up to mostEarly failures.
func (c *channel) bridge(ctx context.Context, found, endpoint string) {
	args := []string{"--profile", c.profile, "agent", "bridge", "--wake-adapter", "wake-channel", "--wake-channel-endpoint", endpoint}
	for early := 0; ; {
		began := time.Now()
		var last string
		err := run(ctx, c.sandboxes.Supervisor, found, args, proc.Environ(c.environ()), func(line string) {
			last = line
			c.link.Log().Debug().Str("line", line).Msg("Raft")
		})
		if ctx.Err() != nil {
			return
		}
		if time.Since(began) > time.Minute {
			early = 0
		}
		early++
		why := strs.Line(last)
		if why == "" && err != nil {
			why = err.Error()
		}
		why = strings.TrimSuffix(strs.Filled(why, "no output"), ".")
		if early >= mostEarly {
			c.link.Lost(fmt.Errorf("Raft bridge exited repeatedly: %s. Verify profile %s is logged in with raft agent login.", why, c.profile))
			return
		}
		wait := wire.Backoff(early, 2*time.Minute)
		c.link.Log().Warn().Str("why", why).Str("again", strs.Span(wait)).Msg("Raft bridge exited; restarting")
		if !wire.Sleep(ctx, wait) {
			return
		}
	}
}

// environ builds the bridge environment with real HOME, RAFT_PROFILE, and RAFT_CHANNEL_TOKEN.
func (c *channel) environ() map[string]string {
	env := c.sandboxes.ChildEnv(c.link.Config, nil)
	if home := env["ICEBATH_REAL_HOME"]; home != "" {
		env["HOME"] = home
	}
	env["RAFT_PROFILE"], env["RAFT_CHANNEL_TOKEN"] = c.profile, c.token
	return env
}

// execute runs a supervised child process tree and streams its combined output.
func execute(ctx context.Context, owner *terminal.Supervisor, found string, args, env []string, line func(string)) error {
	said, says, err := os.Pipe()
	if err != nil {
		return err
	}
	command := exec.Command(found, args...)
	command.Env, command.Stdout, command.Stderr = env, says, says
	terminal.NewSession(command)
	err = command.Start()
	says.Close()
	if err != nil {
		said.Close()
		return err
	}
	tree := terminal.Watch(command)
	if owner != nil {
		tree.Own(owner)
	}
	read := make(chan struct{})
	go func() {
		defer close(read)
		lines := bufio.NewScanner(said)
		lines.Buffer(make([]byte, 64<<10), 1<<20)
		for lines.Scan() {
			line(lines.Text())
		}
		io.Copy(io.Discard, said)
	}()
	stop := context.AfterFunc(ctx, tree.KillTree)
	code, _ := tree.Wait(0)
	stop()
	tree.KillTree()
	tree.Release()
	// Bound pipe drain in case a detached descendant keeps stdout/stderr open.
	select {
	case <-read:
	case <-time.After(endLimit):
	}
	said.Close()
	<-read
	if code != 0 {
		return fmt.Errorf("exited with code %d", code)
	}
	return nil
}

// answer writes a JSON response with status.
func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func refuse(w http.ResponseWriter, status int, reason string) {
	answer(w, status, map[string]any{"ok": false, "error": reason})
}

// authorized verifies the request bridge token in constant time.
func (c *channel) authorized(r *http.Request) bool {
	shown := r.Header.Get(tokenHeader)
	return shown != "" && subtle.ConstantTimeCompare([]byte(shown), []byte(c.token)) == 1
}

// body authenticates the request and reads up to c.limit bytes.
func (c *channel) body(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if !c.authorized(r) {
		refuse(w, http.StatusUnauthorized, "unauthorized")
		return nil, false
	}
	if r.ContentLength > c.limit {
		refuse(w, http.StatusRequestEntityTooLarge, "payload_too_large")
		return nil, false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, c.limit))
	if err != nil {
		if _, large := errors.AsType[*http.MaxBytesError](err); large {
			refuse(w, http.StatusRequestEntityTooLarge, "payload_too_large")
		} else {
			refuse(w, http.StatusBadRequest, "bad_request")
		}
		return nil, false
	}
	return raw, true
}

func (c *channel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/health" && r.Method == http.MethodGet:
		answer(w, http.StatusOK, map[string]any{"status": "ok", "platform": raftconfig.Name, "runtimeSession": c.session,
			"activity": map[string]any{"queueSize": c.queue.size(), "endpoint": "/activity", "drainEndpoint": "/activity/drain"}})
	case r.URL.Path == c.path && r.Method == http.MethodPost:
		c.woken(w, r)
	case r.URL.Path == "/activity" && r.Method == http.MethodPost:
		c.reported(w, r)
	case r.URL.Path == "/activity/drain" && r.Method == http.MethodGet:
		if !c.authorized(r) {
			refuse(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		most, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("max")))
		if err != nil {
			most = drainMost
		}
		answer(w, http.StatusOK, c.queue.drain(most))
	case r.URL.Path == "/health" || r.URL.Path == c.path || r.URL.Path == "/activity" || r.URL.Path == "/activity/drain":
		w.WriteHeader(http.StatusMethodNotAllowed)
	default:
		http.NotFound(w, r)
	}
}

// carriesContent rejects wake payloads containing message content fields at any depth.
func carriesContent(value any) bool {
	switch held := value.(type) {
	case map[string]any:
		for name, item := range held {
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "body", "content", "message", "messages", "preview", "snippet", "text":
				return true
			}
			if carriesContent(item) {
				return true
			}
		}
	case []any:
		for _, item := range held {
			if carriesContent(item) {
				return true
			}
		}
	}
	return false
}

// woken handles POST wake hints and queues a wake prompt for the runtime session.
func (c *channel) woken(w http.ResponseWriter, r *http.Request) {
	raw, ok := c.body(w, r)
	if !ok {
		return
	}
	var payload any = map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &payload); err != nil {
			refuse(w, http.StatusBadRequest, "invalid_json")
			return
		}
	}
	fields, object := payload.(map[string]any)
	if !object {
		refuse(w, http.StatusBadRequest, "invalid_payload")
		return
	}
	if carriesContent(fields) {
		refuse(w, http.StatusBadRequest, "content_not_allowed")
		return
	}
	if c.link.Context().Err() != nil {
		answer(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "not_ready", "runtimeSession": c.session})
		return
	}
	id := ""
	for _, name := range wakeIDs {
		switch held := fields[name].(type) {
		case string:
			id = strings.TrimSpace(held)
		case float64:
			if held != 0 {
				id = strconv.FormatFloat(held, 'f', -1, 64)
			}
		}
		if id != "" {
			break
		}
	}
	if id == "" {
		id = "raft-wake-" + strconv.FormatInt(time.Now().UnixMilli(), 10)
	}
	c.link.Receive(gateway.Message{ID: id, Chat: gateway.Chat{ID: c.session, Kind: gateway.Direct, Title: chatTitle},
		From: gateway.Person{ID: "raft-bridge", Name: "Raft Bridge"}, Text: wake, Mentioned: true, Waits: true, Time: time.Now()})
	answer(w, http.StatusAccepted, map[string]any{"ok": true, "runtimeSession": c.session})
}

// reported validates and enqueues an external activity event from the raft bridge.
func (c *channel) reported(w http.ResponseWriter, r *http.Request) {
	raw, ok := c.body(w, r)
	if !ok {
		return
	}
	if !utf8.Valid(raw) {
		refuse(w, http.StatusBadRequest, "invalid_encoding")
		return
	}
	var event any
	if err := json.Unmarshal(raw, &event); err != nil {
		refuse(w, http.StatusBadRequest, "invalid_json")
		return
	}
	if err := c.queue.push(event); err != nil {
		refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	answer(w, http.StatusAccepted, map[string]any{"ok": true})
}
