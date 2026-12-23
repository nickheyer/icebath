package gateway

import (
	"bufio"
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	photonconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/photon/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/lines"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// sidecar embeds the Node bridge that communicates with Photon.
//
//go:embed sidecar/*
var sidecar embed.FS

// messageLimit caps the character count per iMessage; longer replies are split by the host.
const messageLimit = 8000

// lineLimit caps logged sidecar output line length in bytes.
const lineLimit = 1 << 20

// Sidecar lifecycle, HTTP call, setup, and health check timeouts.
const (
	readyLimit   = 15 * time.Second
	callLimit    = 30 * time.Second
	installLimit = 10 * time.Minute
	patchLimit   = time.Minute
	healthEvery  = 15 * time.Second
	probeMargin  = 5 * time.Second
	grace        = 3 * time.Second
	drain        = 3 * time.Second
)

// purpose and setupPurpose identify managed sidecar and setup processes in the process registry.
const (
	purpose      = "photon-sidecar"
	setupPurpose = "photon-setup"
)

// tokenHeader authenticates HTTP requests from icebath to the local sidecar.
const tokenHeader = "X-Icebath-Sidecar-Token"

// degradedExit is returned by the sidecar when its Photon stream stays unhealthy and needs a restart.
const degradedExit = 75

// hint provides agent formatting guidance for iMessage over Photon.
const hint = "You are texting via iMessage (Photon). Write like a person texting: short and conversational, answer first, no preamble or " +
	"recap. Markdown mostly does not survive here: any message containing a link is sent as plain text with all formatting stripped, " +
	"headings flatten to bold, tables to pipe-separated lines, and backtick or code-block text turns into Unicode look-alike glyphs that " +
	"break when copied. So no headers, tables, code fences or backticks. An occasional **bold** word is fine in a message without links. " +
	"Put a command or code snippet on its own line as plain text so it copies and runs. Write links as bare URLs. A message that is only " +
	"a URL sends as a rich preview card. You can send files natively: write MEDIA:/absolute/path/to/file in your response (images and " +
	"video appear inline, audio as voice notes, other files as attachments). Recipient identifiers are E.164 phone numbers. Never expose " +
	"them in responses unless the user asked."

func Register(registry *gateway.Registry, manager *packages.Packages, commands *terminal.Terminal) {
	registry.Register(gateway.Platform{
		Name:    photonconfig.Name,
		IDFree:  true,
		Title:   "iMessage by Photon",
		About:   "iMessage through a Photon line",
		Limit:   messageLimit,
		Buttons: true,
		Hint:    hint,
		// Trim phone numbers and group identifiers for chat IDs.
		Address: func(address string) gateway.Chat { return gateway.Chat{ID: strings.TrimSpace(address)} },
		Access:  photonconfig.Shape,
		// Autostart creates a project on sign-in; manual sidecars require port and token.
		Ready: func(cfg *config.Config) bool {
			return cfg.GetBool(photonconfig.Autostart) ||
				cfg.GetInt(photonconfig.Port) != 0 && strings.TrimSpace(cfg.GetString(photonconfig.Token)) != ""
		},
		Connect: func(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
			return connect(ctx, link, manager, commands)
		},
	})
}

// running tracks an active sidecar endpoint and optional managed child process.
type running struct {
	base, token string
	// tree and in are nil for externally managed sidecars; closing in signals a managed sidecar to exit.
	tree *terminal.HostProc
	in   *os.File
	// Closed when the managed process exits, with its exit code.
	done chan struct{}
	code int
	// Ensures shutdown runs at most once.
	once sync.Once
}

// launch starts the sidecar and waits until its health endpoint responds.
var launch = (*bridge).start

// bridge manages the Photon iMessage connection via a local Node sidecar process.
type bridge struct {
	link     *gateway.Link
	packages *packages.Packages
	terminal *terminal.Terminal
	client   *http.Client
	markdown bool
	// Photon Spectrum project credentials.
	project, secret string

	mu      sync.Mutex
	program *running
	// sent and wrote track recent outbound message IDs and text for reply matching.
	sent  []string
	wrote map[string]string
	// last tracks each chat's latest message ID; links records recent link timestamps to skip preview images.
	last  map[string]string
	links map[string]time.Time
	// Pending poll/button selections per chat, keyed by option label.
	choices map[string]map[string]string
	// Per-chat timers waiting for attachments after an object-replacement placeholder.
	awaiting map[string]*time.Timer
	// Reaction IDs created by this account, keyed by chat and message ID.
	marks  map[string]string
	typing map[string]time.Time
	// Last time an inbound event arrived or a probe succeeded.
	heard time.Time
	// Whether the user has been prompted to text the assigned line first.
	invited bool
	// Assigned Photon iMessage phone number.
	line string
	// Mention patterns that name the bot in a group chat, since iMessage has no bot mention of its own.
	words     []*regexp.Regexp
	stop      context.CancelFunc
	readyOnce sync.Once
	ready     chan struct{}
	done      chan struct{}
}

// Ready returns a channel closed when linking ends, after Lost on failure.
func (b *bridge) Ready() <-chan struct{} {
	return b.ready
}

func (b *bridge) markReady() {
	b.readyOnce.Do(func() { close(b.ready) })
}

// wordsOf compiles mention patterns case-insensitively, leaving out invalid ones.
func wordsOf(patterns []string) []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, pattern := range patterns {
		if word, err := regexp.Compile("(?i)" + pattern); err == nil {
			out = append(out, word)
		}
	}
	return out
}

// mention returns the position of the first mention pattern match in text, or nil when no pattern names the bot.
func (b *bridge) mention(text string) []int {
	var found []int
	for _, word := range b.words {
		if at := word.FindStringIndex(text); at != nil && (found == nil || at[0] < found[0]) {
			found = at
		}
	}
	return found
}

func connect(ctx context.Context, link *gateway.Link, manager *packages.Packages, commands *terminal.Terminal) (gateway.Connection, error) {
	cfg := link.Config
	// Local sidecar requests bypass proxies and reject redirects so the sidecar token never leaks.
	b := &bridge{
		link:     link,
		packages: manager,
		terminal: commands,
		client: &http.Client{Transport: &http.Transport{Proxy: nil, DialContext: httpx.Dial},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		markdown: cfg.GetBool(photonconfig.Markdown),
		words:    wordsOf(cfg.GetStringSlice(accessconfig.Of(photonconfig.Key, accessconfig.MentionWords))),
		project:  strings.TrimSpace(cfg.GetString(photonconfig.ProjectID)),
		secret:   strings.TrimSpace(cfg.GetString(photonconfig.ProjectSecret)),
		wrote:    map[string]string{},
		last:     map[string]string{},
		links:    map[string]time.Time{},
		choices:  map[string]map[string]string{},
		awaiting: map[string]*time.Timer{},
		marks:    map[string]string{},
		typing:   map[string]time.Time{},
		ready:    make(chan struct{}),
		done:     make(chan struct{}),
	}
	if (b.project == "") != (b.secret == "") {
		if b.project == "" {
			return nil, gateway.Stop(errors.New("Photon Project is missing. Fill in Project in iMessage by Photon settings, or clear Project secret to sign in."))
		}
		return nil, gateway.Stop(errors.New("Photon Project secret is missing. Fill in Project secret in iMessage by Photon settings, or clear Project to sign in."))
	}
	held := b.kept()
	if b.project == "" && b.secret == "" && held.ID != "" && held.Secret != "" {
		b.project, b.secret = held.ID, held.Secret
	}
	b.line = strs.Filled(b.enrolled().Line, held.Line)
	b.admit()
	alive, stop := context.WithCancel(link.Context())
	b.stop = stop
	var code deviceCode
	if b.project == "" && b.secret == "" {
		// Prompt device-code sign-in before starting the sidecar when project credentials are missing.
		var err error
		if code, err = b.signIn(ctx); err != nil {
			stop()
			return nil, err
		}
	} else {
		b.markReady()
	}
	// Start setup and sidecar asynchronously because initial npm install can take several minutes.
	go func() {
		defer close(b.done)
		if code.Device != "" {
			if err := b.setUp(alive, code); err != nil {
				if alive.Err() == nil {
					b.link.Tell("")
					b.link.Lost(err)
				}
				b.markReady()
				return
			}
			b.markReady()
		}
		b.run(alive)
	}()
	return b, nil
}

// Identity returns the bot identity using the assigned Photon phone line.
func (b *bridge) Identity() gateway.Person {
	b.mu.Lock()
	defer b.mu.Unlock()
	return gateway.Person{ID: b.line, Name: strs.Filled(b.line, "iMessage"), Bot: true}
}

func (b *bridge) Close() error {
	b.stop()
	select {
	case <-b.done:
	case <-time.After(10 * time.Second):
	}
	b.mu.Lock()
	for _, waiting := range b.awaiting {
		waiting.Stop()
	}
	b.mu.Unlock()
	b.client.CloseIdleConnections()
	return nil
}

// dir returns the profile directory for the extracted sidecar and its dependencies.
func (b *bridge) dir() string {
	return filepath.Join(b.link.Folder(), "sidecar")
}

// unpack extracts embedded sidecar files when changed, preserving installed node_modules.
func (b *bridge) unpack() error {
	dir := b.dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	entries, err := fs.ReadDir(sidecar, "sidecar")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		data, err := fs.ReadFile(sidecar, "sidecar/"+entry.Name())
		if err != nil {
			return err
		}
		target := filepath.Join(dir, entry.Name())
		if current, err := os.ReadFile(target); err == nil && bytes.Equal(current, data) {
			continue
		}
		if err := fsx.Write(target, data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// node resolves the configured or managed Node binary and child environment.
func (b *bridge) node(ctx context.Context) (string, map[string]string, error) {
	cfg := b.link.Config
	env := b.terminal.ChildEnv(cfg, nil)
	if named := strings.TrimSpace(cfg.GetString(photonconfig.Node)); named != "" {
		return packages.Lookup(fsx.ExpandHome(named), env), env, nil
	}
	runner, err := b.packages.Ensure(b.consenting(ctx), cfg, packages.Node, packages.Ensuring{Base: env})
	if err != nil {
		return "", nil, errors.New("Failed to set up Node for Photon iMessage: " + strs.Full(err.Error()))
	}
	found, err := b.packages.Installed(packages.Node, false)
	if err != nil || found == nil || found.Binary == "" {
		return "", nil, errors.New("Failed to set up Node for Photon iMessage. Install it with /programs install " + packages.Node +
			", or set " + photonconfig.Node + " to a Node executable.")
	}
	return found.Binary, runner.Env, nil
}

// consenting returns a context that requests installation of missing programs via the chat apps UI.
func (b *bridge) consenting(ctx context.Context) context.Context {
	return packages.WithConsent(ctx, func(_ context.Context, program, _ string) error {
		b.link.Needs(program)
		return errors.New("Install " + program + " in /chatapps " + photonconfig.Name + ".")
	})
}

// stale reports whether package-lock.json is newer than installed node_modules.
func stale(dir string) bool {
	lock, err := os.Stat(filepath.Join(dir, "package-lock.json"))
	if err != nil {
		return false
	}
	installed, err := os.Stat(filepath.Join(dir, "node_modules", ".package-lock.json"))
	return err == nil && lock.ModTime().After(installed.ModTime())
}

// install runs npm ci (falling back to npm install) when spectrum-ts is missing or outdated.
func (b *bridge) install(ctx context.Context, base map[string]string) error {
	dir := b.dir()
	present := fsx.IsDir(filepath.Join(dir, "node_modules", "spectrum-ts"))
	if present && !stale(dir) {
		return nil
	}
	runner, err := b.packages.Ensure(b.consenting(ctx), b.link.Config, packages.NPM, packages.Ensuring{Base: base})
	if err != nil {
		return errors.New("Failed to set up npm for Photon iMessage: " + strs.Full(err.Error()))
	}
	b.link.Log().Info().Msg("Installing Photon iMessage sidecar dependencies (first run may take a few minutes)")
	b.link.Tell("Setting up iMessage; the first run takes a few minutes.")
	defer b.link.Tell("")
	var last string
	for _, verb := range []string{"ci", "install"} {
		out, err := b.step(ctx, installLimit, dir, runner.Env, "npm", verb, "--no-fund", "--no-audit")
		if err == nil && fsx.IsDir(filepath.Join(dir, "node_modules", "spectrum-ts")) {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if last = strings.TrimSpace(out); last == "" && err != nil {
			last = err.Error()
		}
	}
	if present {
		b.link.Log().Warn().Str("npm", last).
			Msg("Failed to update Photon sidecar dependencies; continuing with existing install")
		return nil
	}
	return errors.New("Failed to install Photon sidecar dependencies; npm output: " + strs.Full(strs.Filled(last, "none")))
}

// step runs a setup command in a supervised process tree with a timeout.
func (b *bridge) step(ctx context.Context, limit time.Duration, dir string, env map[string]string, program string,
	args ...string) (string, error) {
	command := exec.Command(packages.Lookup(program, env), args...)
	command.Dir, command.Env = dir, proc.Environ(env)
	var out bytes.Buffer
	command.Stdout, command.Stderr = &out, &out
	command.WaitDelay = drain
	terminal.NewSession(command)
	if err := command.Start(); err != nil {
		return "", err
	}
	tree := terminal.Watch(command)
	tree.Own(b.terminal.Supervisor)
	defer tree.Release()
	terminal.RegisterChild(b.link.Config, tree.Pid(), setupPurpose)
	exited := make(chan int, 1)
	go func() {
		code, _ := tree.Wait(0)
		exited <- code
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case code := <-exited:
		if code != 0 {
			return out.String(), fmt.Errorf("%s ended with code %d.", filepath.Base(program), code)
		}
		return out.String(), nil
	case <-timer.C:
		tree.KillTree()
		<-exited
		return out.String(), fmt.Errorf("%s took longer than %s and was stopped.", filepath.Base(program), strs.Span(limit))
	case <-ctx.Done():
		tree.KillTree()
		<-exited
		return out.String(), ctx.Err()
	}
}

// patch applies a local fix to spectrum-ts so text accompanying attachments is preserved.
func (b *bridge) patch(ctx context.Context, node string, env map[string]string) {
	dir := b.dir()
	if out, err := b.step(ctx, patchLimit, dir, env, node, filepath.Join(dir, "patch-spectrum-mixed-attachments.mjs"), dir); err != nil {
		b.link.Log().Warn().Err(err).Str("output", strs.Line(out)).
			Msg("Failed to patch spectrum-ts; text in messages with attachments may be lost")
	}
}

// listening matches the sidecar log line reporting its bound port.
var listening = lazyRegexp(`photon-sidecar: listening on \S+:(\d+)\s*$`)

// start connects to an external sidecar or launches a managed sidecar process.
func (b *bridge) start(ctx context.Context) (*running, error) {
	cfg := b.link.Config
	if err := b.unpack(); err != nil {
		return nil, err
	}
	port, token := cfg.GetInt(photonconfig.Port), strings.TrimSpace(cfg.GetString(photonconfig.Token))
	if !cfg.GetBool(photonconfig.Autostart) {
		program := &running{base: "http://127.0.0.1:" + strconv.Itoa(port), token: token, done: make(chan struct{})}
		late := time.NewTimer(readyLimit)
		defer late.Stop()
		if err := b.answers(ctx, program, late.C); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("External Photon sidecar did not respond on port %d. Start it in %s with the configured project, port, "+
				"and token.", port, b.dir())
		}
		return program, nil
	}
	node, env, err := b.node(ctx)
	if err != nil {
		return nil, err
	}
	if err := b.install(ctx, env); err != nil {
		return nil, err
	}
	// Verify a non-zero configured port is available before starting.
	if port != 0 {
		listener, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			return nil, fmt.Errorf("Port %d is already in use. Choose another Port in iMessage settings, or clear it to pick "+
				"a free port.", port)
		}
		listener.Close()
	}
	b.patch(ctx, node, env)
	token = strs.Filled(token, strs.Random(48))
	// Configure project credentials, listener options, and feature flags for the sidecar.
	env = maps.Clone(env)
	env["PHOTON_PROJECT_ID"], env["PHOTON_PROJECT_SECRET"] = b.project, b.secret
	env["PHOTON_SIDECAR_PORT"], env["PHOTON_SIDECAR_BIND"], env["PHOTON_SIDECAR_TOKEN"] = strconv.Itoa(port), "127.0.0.1", token
	env["PHOTON_SIDECAR_WATCH_STDIN"] = "1"
	env["PHOTON_TELEMETRY"] = strconv.FormatBool(cfg.GetBool(photonconfig.Telemetry))
	env["PHOTON_READ_RECEIPTS"] = strconv.FormatBool(cfg.GetBool(photonconfig.ReadReceipts))
	env["PHOTON_STREAM_PROBE_TIMEOUT_MS"] = strconv.FormatInt(cfg.GetDuration(photonconfig.ProbeTimeout).Milliseconds(), 10)
	env["PHOTON_MAX_INLINE_ATTACHMENT_BYTES"] = strconv.Itoa(cfg.GetInt(gatewayconfig.MaxInbound))
	dir := b.dir()
	command := exec.Command(packages.Lookup(node, env), filepath.Join(dir, "index.mjs"))
	command.Dir, command.Env = dir, proc.Environ(env)
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		fsx.CloseAll(inR, inW)
		return nil, err
	}
	// Sidecar watches stdin to exit when icebath exits; stdout and stderr share one pipe.
	command.Stdin, command.Stdout, command.Stderr = inR, outW, outW
	terminal.NewSession(command)
	err = command.Start()
	fsx.CloseAll(inR, outW)
	if err != nil {
		fsx.CloseAll(inW, outR)
		return nil, errors.New("Failed to start Photon sidecar: " + strs.Full(err.Error()))
	}
	tree := terminal.Watch(command)
	tree.Own(b.terminal.Supervisor)
	terminal.RegisterChild(cfg, tree.Pid(), purpose)
	program := &running{token: token, tree: tree, in: inW, done: make(chan struct{})}
	late := time.NewTimer(readyLimit)
	defer late.Stop()
	// Stream sidecar output to the logger and capture its listening port.
	logger, bound := b.link.Log(), make(chan int, 1)
	go func() {
		written, listen := bufio.NewReaderSize(outR, 64<<10), listening()
		for {
			// Drain overlong lines so subsequent output is read without blocking the pipe.
			line, long, err := lines.Next(written, lineLimit)
			switch {
			case long:
				logger.Debug().Int("limit", lineLimit).Msg("Photon sidecar output line exceeded log limit")
			case err == nil || line != "":
				if found := listen.FindStringSubmatch(line); found != nil {
					if taken, err := strconv.Atoi(found[1]); err == nil {
						select {
						case bound <- taken:
						default:
						}
					}
				}
				logger.Debug().Str("line", line).Msg("Photon sidecar output")
			}
			if err == nil {
				continue
			}
			// Terminate the sidecar if reading its output fails unexpectedly.
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) {
				logger.Error().Err(err).Msg("Failed reading Photon sidecar output; terminating sidecar")
				program.in.Close()
				select {
				case <-program.done:
				case <-time.After(grace):
					tree.KillTree()
				}
			}
			return
		}
	}()
	// Reap the sidecar process tree and close pipes after draining output.
	go func() {
		program.code, _ = tree.Wait(0)
		tree.KillTree()
		tree.Release()
		close(program.done)
		time.Sleep(drain)
		fsx.CloseAll(inW, outR)
	}()
	select {
	case taken := <-bound:
		program.base = "http://127.0.0.1:" + strconv.Itoa(taken)
	case <-program.done:
		return nil, ended(program)
	case <-ctx.Done():
		b.end(program)
		return nil, ctx.Err()
	case <-late.C:
		b.end(program)
		return nil, errors.New("Photon sidecar did not start listening in time. Check the logs for details.")
	}
	if err := b.answers(ctx, program, late.C); err != nil {
		b.end(program)
		return nil, err
	}
	return program, nil
}

// answers polls /healthz until the sidecar responds or late fires.
func (b *bridge) answers(ctx context.Context, program *running, late <-chan time.Time) error {
	for {
		asking, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := b.call(asking, program, "/healthz", nil, nil)
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-program.done:
			return ended(program)
		case <-ctx.Done():
			return ctx.Err()
		case <-late:
			return errors.New("Photon sidecar did not respond in time: " + strs.Full(err.Error()))
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// ended returns the error for a program that exited during startup.
func ended(program *running) error {
	return fmt.Errorf("Photon sidecar exited during startup with code %d. Check the logs for details.", program.code)
}

// end gracefully stops a managed sidecar and kills its process tree after grace expires.
func (b *bridge) end(program *running) {
	if program.tree == nil {
		return
	}
	program.once.Do(func() {
		program.in.Close()
		if program.base != "" {
			asking, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			b.call(asking, program, "/shutdown", nil, nil)
			cancel()
		}
		select {
		case <-program.done:
			return
		case <-time.After(grace):
		}
		program.tree.KillTree()
		<-program.done
	})
}

// refusal represents a failed HTTP call to the Photon sidecar.
type refusal struct {
	said, class string
	later       bool
	status      int
}

func (r *refusal) Error() string { return r.said }

// call sends an authenticated POST request to the sidecar and decodes out.
func (b *bridge) call(ctx context.Context, program *running, path string, body, out any) error {
	if program == nil {
		return gateway.ErrOffline
	}
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, program.base+path, payload)
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(tokenHeader, program.token)
	response, err := b.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	var told struct {
		OK        bool   `json:"ok"`
		Error     string `json:"error"`
		Class     string `json:"error_class"`
		Retryable bool   `json:"retryable"`
	}
	json.Unmarshal(raw, &told)
	if response.StatusCode != http.StatusOK || !told.OK {
		said := strs.Full(strs.Filled(told.Error, string(raw), "No reason given by sidecar"))
		failed := &refusal{said: said, class: told.Class, later: told.Retryable, status: response.StatusCode}
		if told.Class == "target_not_allowed" {
			failed.said, failed.later = "A shared Photon line cannot initiate a conversation; the recipient must text the line first, or "+
				"the project needs a dedicated line.", false
		}
		return failed
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// current returns the active sidecar instance, or nil if stopped.
func (b *bridge) current() *running {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.program
}

// run supervises the sidecar lifecycle, restarting on failure until 5 consecutive startup failures.
func (b *bridge) run(ctx context.Context) {
	cfg := b.link.Config
	probeEvery, mostHung := cfg.GetDuration(photonconfig.ProbeInterval), cfg.GetInt(photonconfig.ProbeFailures)
	var enrolled sync.Once
	for tries := 0; ; {
		program, err := launch(b, ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			tries++
			wait := wire.Backoff(tries, 2*time.Minute)
			b.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("Failed to start Photon sidecar")
			if tries >= 5 {
				b.link.Lost(err)
				return
			}
			if !wire.Sleep(ctx, wait) {
				return
			}
			continue
		}
		b.mu.Lock()
		b.program = program
		b.mu.Unlock()
		// Enroll the configured user phone number once the sidecar is running.
		enrolled.Do(func() { go b.enrol(ctx) })
		began := time.Now()
		serving, stop := context.WithCancel(ctx)
		go b.read(serving, program)
		why := b.watch(serving, program, probeEvery, mostHung)
		stop()
		b.mu.Lock()
		b.program = nil
		b.mu.Unlock()
		b.end(program)
		if ctx.Err() != nil {
			return
		}
		if time.Since(began) > 5*time.Minute {
			tries = 0
		}
		tries++
		wait := wire.Backoff(tries, time.Minute)
		b.link.Log().Warn().Str("why", why).Str("again", strs.Span(wait)).Msg("Restarting Photon sidecar")
		if !wire.Sleep(ctx, wait) {
			return
		}
	}
}

// probe queries /probe and returns "alive", "hung", or "unsure".
func (b *bridge) probe(ctx context.Context, program *running) string {
	asking, cancel := context.WithTimeout(ctx, b.link.Config.GetDuration(photonconfig.ProbeTimeout)+probeMargin)
	defer cancel()
	request, err := http.NewRequestWithContext(asking, http.MethodPost, program.base+"/probe", nil)
	if err != nil {
		return "unsure"
	}
	request.Header.Set(tokenHeader, program.token)
	response, err := b.client.Do(request)
	if err != nil {
		if asking.Err() != nil && ctx.Err() == nil {
			return "hung"
		}
		return "unsure"
	}
	defer response.Body.Close()
	var told struct {
		Alive   bool   `json:"alive"`
		Outcome string `json:"outcome"`
	}
	json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&told)
	switch {
	case response.StatusCode == http.StatusOK && told.Alive:
		return "alive"
	case told.Outcome == "hung":
		return "hung"
	}
	return "unsure"
}

// watch monitors sidecar exit, stream health, and inactivity probes, returning the restart reason.
func (b *bridge) watch(ctx context.Context, program *running, probeEvery time.Duration, mostHung int) string {
	health := time.NewTicker(healthEvery)
	defer health.Stop()
	// Leave probing nil when inactivity probes are disabled.
	probe := time.NewTimer(max(probeEvery, time.Second))
	defer probe.Stop()
	var probing <-chan time.Time
	if probeEvery > 0 && program.tree != nil {
		probing = probe.C
	}
	b.mu.Lock()
	b.heard = time.Now()
	b.mu.Unlock()
	hung := 0
	for {
		select {
		case <-ctx.Done():
			return "connection closed"
		case <-program.done:
			if program.code == degradedExit {
				return "Photon connection remained degraded"
			}
			return fmt.Sprintf("exited with code %d", program.code)
		case <-health.C:
			var told struct {
				Stream struct {
					OK        *bool  `json:"ok"`
					State     string `json:"state"`
					Degraded  int64  `json:"degradedForMs"`
					Issue     string `json:"lastIssue"`
					Staleness struct {
						Zombie  bool   `json:"zombieSuspected"`
						Silent  int64  `json:"silentForMs"`
						Outcome string `json:"lastProbeOutcome"`
					} `json:"staleness"`
				} `json:"stream"`
			}
			asking, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := b.call(asking, program, "/healthz", nil, &told)
			cancel()
			if err != nil {
				b.link.Log().Debug().Err(err).Msg("Photon sidecar health check failed")
				continue
			}
			stream := told.Stream
			if stream.Staleness.Zombie {
				b.link.Log().Warn().Str("silent", strs.Span(time.Duration(stream.Staleness.Silent)*time.Millisecond)).
					Str("check", stream.Staleness.Outcome).Msg("Photon stream has been silent and may be stale")
			}
			if stream.OK != nil && !*stream.OK {
				return fmt.Sprintf("Photon stream degraded %s ago: %s", strs.Span(time.Duration(stream.Degraded)*time.Millisecond),
					strs.Filled(stream.Issue, stream.State, "no reason given"))
			}
		case <-probing:
			b.mu.Lock()
			quiet := time.Since(b.heard)
			b.mu.Unlock()
			if quiet < probeEvery {
				probe.Reset(probeEvery - quiet)
				continue
			}
			switch b.probe(ctx, program) {
			case "alive":
				hung = 0
				b.mu.Lock()
				b.heard = time.Now()
				b.mu.Unlock()
			case "hung":
				b.link.Log().Warn().Int("hung", hung+1).Int("most", mostHung).Msg("Photon probe timed out")
				if hung++; hung >= mostHung {
					return "Photon stopped responding"
				}
			}
			probe.Reset(probeEvery)
		}
	}
}

// read consumes NDJSON events from the sidecar /inbound stream.
func (b *bridge) read(ctx context.Context, program *running) {
	for tries := 1; ctx.Err() == nil; tries++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, program.base+"/inbound", nil)
		if err != nil {
			return
		}
		request.Header.Set(tokenHeader, program.token)
		response, err := b.client.Do(request)
		if err == nil && response.StatusCode == http.StatusOK {
			tries = 0
			stream := bufio.NewReaderSize(response.Body, 64<<10)
			for {
				line, err := stream.ReadBytes('\n')
				if text := bytes.TrimSpace(line); len(text) > 0 {
					b.mu.Lock()
					b.heard = time.Now()
					b.mu.Unlock()
					var event event
					if json.Unmarshal(text, &event) == nil {
						b.arrived(event)
					}
				}
				if err != nil {
					break
				}
			}
		}
		if response != nil {
			response.Body.Close()
		}
		select {
		case <-program.done:
			return
		default:
		}
		if !wire.Sleep(ctx, wire.Backoff(max(tries, 1), 30*time.Second)) {
			return
		}
	}
}

// worded formats outbound text as markdown when enabled and link-free, or plain text otherwise.
func (b *bridge) worded(markdown string) (string, string) {
	if b.markdown && !linked().MatchString(markdown) {
		return markdown, "markdown"
	}
	return markup.Render(markdown, markup.Plain), "text"
}
