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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	"github.com/nickheyer/icebath/v2/internal/packages"
	raftconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/raft/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What whoever sends a hint shows the token in
const tokenHeader = "x-raft-bridge-token"

// What the agent is told when Raft says something waits. A hint never carries what waits: the agent reads it with the raft program
const wake = "Raft wake hint received. New Raft messages may be pending. If you have not read the Raft manual in this session, run " +
	"`raft manual get raft-cli-overview` before using Raft commands."

// Names a hint may carry its id under, the first one set taken
var wakeIDs = []string{"eventId", "attemptId", "messageId", "delivery_id", "wake_id", "id"}

// What the one chat of Raft is called, the session hints belong to, as the hints and the connection name it
const chatTitle = "Raft channel"

// What the agent is told of Raft, with the profile every call of the raft program has to name
const hintOf = "You are connected to Raft via an external-agent channel. Run `raft --profile {profile} profile show` to confirm which " +
	"agent profile is active. Run `raft --profile {profile} manual get raft-cli-overview` to learn available Raft commands. Always pass " +
	"`--profile {profile}` to every raft CLI call."

// How long a closing connection waits for the raft program and what it wrote, and how many times in a row the program may end early
// before the connection is given up for the host to make anew
const (
	endLimit  = 5 * time.Second
	mostEarly = 5
)

// How the raft program is found and run
var (
	locate = program
	run    = execute
)

// The profile of the raft program the settings name
func profileOf(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(raftconfig.Profile))
}

// Whether Raft is turned on and set up for the profile of the settings
func on(cfg *config.Config) bool {
	return cfg.GetBool(gatewayconfig.Enabled(raftconfig.Name)) && profileOf(cfg) != ""
}

func Register(registry *gateway.Registry, sandboxes *terminal.Terminal) *Activity {
	kept := &Activity{queues: map[string]*queue{}, sessions: map[string]bool{}, turns: map[string]bool{}, prompted: map[string]bool{}}
	registry.Register(gateway.Platform{
		Name:  raftconfig.Name,
		Title: "Raft",
		About: "A Raft workspace your agent takes part in",
		// Nothing is posted there by icebath itself, so nothing is read aloud into a file for it either
		Soundless: true,
		Hint:      strings.ReplaceAll(hintOf, "{profile}", "your-agent-profile"),
		HintOf: func(cfg *config.Config) string {
			return strings.ReplaceAll(hintOf, "{profile}", strs.Filled(profileOf(cfg), "your-agent-profile"))
		},
		// The one chat there is: the session hints belong to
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

// The raft program: the one the settings name, by its path or by a name looked for, else raft, looked for on the search path of the
// environment it runs in; empty when there is none
func program(named string, env map[string]string) string {
	key, _ := terminal.PathKey(env)
	return packages.Which(strs.Filled(fsx.ExpandHome(strings.TrimSpace(named)), "raft"), env[key])
}

// A profile's connection to Raft. Raft never hands icebath a message: the raft program tells it that something waits, and the agent
// reads and answers with the raft program itself. So the connection is a listener for those hints, with the raft program run beside it
// to pass them on, and what the agent does kept for Raft to ask for
type channel struct {
	link *gateway.Link
	// Where the profile's commands run, whose environment and supervisor the raft program is run with
	sandboxes *terminal.Terminal
	// The profile of the raft program, the session hints belong to, the path they are sent to, the token they show and the most one
	// may weigh
	profile, session, path, token string
	limit                         int64
	queue                         *queue
	leave                         func()
	stop                          context.CancelFunc
	done                          chan struct{}
}

func connect(_ context.Context, link *gateway.Link, kept *Activity, sandboxes *terminal.Terminal) (gateway.Connection, error) {
	cfg := link.Config
	c := &channel{link: link, profile: profileOf(cfg), session: strs.Filled(strings.TrimSpace(cfg.GetString(raftconfig.Session)), raftconfig.DefaultSession),
		path: strs.Filled(strings.TrimSpace(cfg.GetString(raftconfig.Path)), raftconfig.DefaultPath), token: strings.TrimSpace(cfg.GetString(raftconfig.BridgeToken)),
		limit: int64(max(cfg.GetInt(raftconfig.MaxBody), 256)), queue: &queue{limit: queueLimit}, sandboxes: sandboxes, done: make(chan struct{})}
	if c.profile == "" {
		return nil, errors.New("Raft has no profile to take part as. Enter the profile of the raft program in the settings of Raft.")
	}
	if !strings.HasPrefix(c.path, "/") {
		c.path = "/" + c.path
	}
	if c.path == "/health" || c.path == "/activity" || c.path == "/activity/drain" {
		return nil, fmt.Errorf("The path %s is one Raft's own questions go to. Pick another path for hints in the settings of Raft.", c.path)
	}
	if c.token == "" {
		c.token = strs.Random(64)
	}
	host := strs.Filled(strings.TrimSpace(cfg.GetString(raftconfig.Host)), raftconfig.DefaultHost)
	written := net.JoinHostPort(strs.Filled(link.Written(raftconfig.Host), raftconfig.DefaultHost), link.Written(raftconfig.Port))
	bound, err := link.Serve(net.JoinHostPort(host, strconv.Itoa(cfg.GetInt(raftconfig.Port))), written, c)
	if err != nil {
		return nil, err
	}
	c.leave = kept.join(link.Profile(), c.queue)
	running, stop := context.WithCancel(link.Context())
	c.stop = stop
	// The raft program reaches the listener on this computer, whatever other addresses it also listens at
	_, port, _ := net.SplitHostPort(bound)
	reach := host
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		reach = "127.0.0.1"
	}
	endpoint := "http://" + net.JoinHostPort(reach, port) + c.path
	found := locate(cfg.GetString(raftconfig.Program), c.environ())
	if found == "" {
		// Hints still arrive from a raft program someone runs elsewhere, such as beside the agent's commands in a sandbox
		link.Tell("There is no raft program on this computer, so Raft hears only from one run elsewhere that sends its hints to " + endpoint +
			" with the token of the settings of Raft. Install it from https://raft.build and connect Raft again, or set where it is in the " +
			"settings of Raft.")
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

// What a chat of Raft is: the session of the id that hints belong to, a chat of one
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

// Nothing is posted: the agent writes to Raft with the raft program, and what it says besides is for nobody there
func (c *channel) Send(context.Context, gateway.Chat, gateway.Outgoing) (gateway.Sent, error) {
	return gateway.Sent{}, nil
}

// Keeps the raft program passing hints on until the connection ends: one that ends is started anew after a wait, and one that keeps
// ending early gives the connection up, so how it stands says why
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
		why := strs.Clip(strs.Line(last), 300)
		if why == "" && err != nil {
			why = err.Error()
		}
		why = strings.TrimSuffix(strs.Filled(why, "it said nothing"), ".")
		if early >= mostEarly {
			c.link.Lost(fmt.Errorf("The raft program keeps ending: %s. Check that the profile %s is signed in, with raft agent login.", why, c.profile))
			return
		}
		wait := wire.Backoff(early, 2*time.Minute)
		c.link.Log().Warn().Str("why", why).Str("again", strs.Span(wait)).Msg("The raft program ended and is started anew")
		if !wire.Sleep(ctx, wait) {
			return
		}
	}
}

// What the raft program is run with: the environment of the profile's commands, which holds none of the credentials icebath keeps, with
// the person's own home, where the raft program keeps the profiles signed in, and the profile it takes part as and the token it shows
// with each hint on top
func (c *channel) environ() map[string]string {
	env := c.sandboxes.ChildEnv(c.link.Config, nil)
	if home := env["ICEBATH_REAL_HOME"]; home != "" {
		env["HOME"] = home
	}
	env["RAFT_PROFILE"], env["RAFT_CHANNEL_TOKEN"] = c.profile, c.token
	return env
}

// Runs the raft program until it ends or the context does, each line it writes handed on. It leads a tree of processes of its own: the
// owner ends that tree with icebath however icebath ends, the context ends it whole, and what of it lives on once the program ended is
// ended too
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
	// A process that left the tree and still holds the pipe is waited for no longer than the program is
	select {
	case <-read:
	case <-time.After(endLimit):
	}
	said.Close()
	<-read
	if code != 0 {
		return fmt.Errorf("it ended with code %d", code)
	}
	return nil
}

// Writes the body as a JSON document under the status
func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func refuse(w http.ResponseWriter, status int, reason string) {
	answer(w, status, map[string]any{"ok": false, "error": reason})
}

// Whether the request shows the token, compared without telling how much of it was right
func (c *channel) authorized(r *http.Request) bool {
	shown := r.Header.Get(tokenHeader)
	return shown != "" && subtle.ConstantTimeCompare([]byte(shown), []byte(c.token)) == 1
}

// What an authorized request carries, no more than a hint may weigh; false once the request was answered instead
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

// Whether a value read from JSON holds something under a name that carries what a message says, at any depth: a hint says only that
// something waits, and one that says more is refused whole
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

// Takes a hint that something waits in Raft and hands the agent word of it, which waits its turn behind whatever the session does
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

// Takes one thing an agent did, as the raft program reports it, into what Raft asks for later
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
