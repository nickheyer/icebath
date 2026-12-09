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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	"github.com/nickheyer/icebath/v2/internal/packages"
	photonconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/photon/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/lines"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// sidecar is the Node program that talks to Photon, compiled into icebath
//
//go:embed sidecar/*
var sidecar embed.FS

// messageLimit is the most characters icebath puts in one iMessage. The host splits a longer reply into several messages.
const messageLimit = 8000

// lineLimit is the length limit, in bytes, for one program output line that the log keeps
const lineLimit = 1 << 20

// The bridge time limits: readyLimit for the program to start, callLimit for one program call, installLimit for the package install,
// patchLimit for the Photon library patch, healthEvery between two health checks, probeMargin for a probe answer beyond the Photon
// check timeout, grace for the program to exit before icebath kills its process tree, and drain for reading the rest of the program
// output after the program exits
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

// purpose and setupPurpose label the program and its setup steps in the ledger for processes that icebath started
const (
	purpose      = "photon-sidecar"
	setupPurpose = "photon-setup"
)

// tokenHeader is the header that carries the program token on every program call, so the program knows the call comes from icebath
const tokenHeader = "X-Icebath-Sidecar-Token"

// degradedExit is the exit code for a program with a broken Photon connection, which a new program mends
const degradedExit = 75

// hint is the guidance the agent gets for writing over iMessage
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
		Title:   "iMessage by Photon",
		About:   "iMessage through a Photon line",
		Limit:   messageLimit,
		Buttons: true,
		Hint:    hint,
		// A chat ID is the full trimmed address: a phone number, or the group identifier from iMessage
		Address: func(address string) gateway.Chat { return gateway.Chat{ID: strings.TrimSpace(address)} },
		Access:  photonconfig.Shape,
		// A project is made by signing in once the app is turned on, and a program the user runs themselves is reached at the port and
		// with the token they set
		Ready: func(cfg *config.Config) bool {
			return cfg.GetBool(photonconfig.Autostart) ||
				cfg.GetInt(photonconfig.Port) != 0 && strings.TrimSpace(cfg.GetString(photonconfig.Token)) != ""
		},
		Connect: func(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
			return connect(ctx, link, manager, commands)
		},
	})
}

// running is a program that talks to Photon: its address and the token that its calls carry
type running struct {
	base, token string
	// tree and in are the process tree and the input pipe for a program that icebath started, and closing in ends that program. Both are
	// nil when the user runs the program and icebath only connects to it
	tree *terminal.HostProc
	in   *os.File
	// Closed once it ended, with the code it ended with
	done chan struct{}
	code int
	// Ends it once
	once sync.Once
}

// launch starts the program for a project and waits until the program answers
var launch = (*bridge).start

// bridge is a profile connection to iMessage through Photon. Photon offers only its own Node library, so a small Node program runs
// beside icebath. icebath starts the program, gives it the profile project, reads the messages that arrive from it and asks it to
// send. A profile without a project signs in to Photon once, which creates the project and the line that people text
type bridge struct {
	link     *gateway.Link
	packages *packages.Packages
	terminal *terminal.Terminal
	client   *http.Client
	markdown bool
	// The project the profile texts through
	project, secret string

	mu      sync.Mutex
	program *running
	// sent lists the IDs for messages that icebath sent, oldest first, and wrote maps each ID to the message text. With them, a reply or
	// a mark on an icebath message counts as aimed at icebath, and a reply carries the text it answers
	sent  []string
	wrote map[string]string
	// last maps each chat to the latest message in it, which a mark without a named message targets, and links maps each chat to the
	// time a link was last sent or seen there
	last  map[string]string
	links map[string]time.Time
	// Choices offered in each chat that wait to be picked, by what each is called
	choices map[string]map[string]string
	// The timer in each chat that waits for the file after iMessage wrote the object replacement character for it
	awaiting map[string]*time.Timer
	// Marks the profile put on messages, by chat and message
	marks  map[string]string
	typing map[string]time.Time
	// When Photon was last heard from: a message arrived, or it answered being asked
	heard time.Time
	// The user was told to text the line first, which stays shown until they did
	invited bool
	// The line people text, as far as Photon told it
	line string
	stop context.CancelFunc
	done chan struct{}
}

func connect(ctx context.Context, link *gateway.Link, manager *packages.Packages, commands *terminal.Terminal) (gateway.Connection, error) {
	cfg := link.Config
	// Program calls stay on this computer, so the client connects without a proxy. A program call never needs a redirect, so the client
	// refuses every redirect and returns the redirect answer to the caller, and the program token never follows a redirect to any address
	b := &bridge{
		link:     link,
		packages: manager,
		terminal: commands,
		client: &http.Client{Transport: &http.Transport{Proxy: nil, DialContext: httpx.Dial},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		markdown: cfg.GetBool(photonconfig.Markdown),
		project:  strings.TrimSpace(cfg.GetString(photonconfig.ProjectID)),
		secret:   strings.TrimSpace(cfg.GetString(photonconfig.ProjectSecret)),
		wrote:    map[string]string{},
		last:     map[string]string{},
		links:    map[string]time.Time{},
		choices:  map[string]map[string]string{},
		awaiting: map[string]*time.Timer{},
		marks:    map[string]string{},
		typing:   map[string]time.Time{},
		done:     make(chan struct{}),
	}
	held := b.kept()
	if b.project == "" || b.secret == "" {
		b.project, b.secret = held.ID, held.Secret
	}
	b.line = strs.Filled(b.enrolled().Line, held.Line)
	b.admit()
	alive, stop := context.WithCancel(link.Context())
	b.stop = stop
	var code deviceCode
	if b.project == "" || b.secret == "" {
		// The user signs in to Photon first. signIn shows the user where to sign in, and setUp waits for the sign-in beside the connection
		var err error
		if code, err = b.signIn(ctx); err != nil {
			stop()
			return nil, err
		}
	}
	// The program is started beside the connection, as setting it up the first time takes minutes
	go func() {
		defer close(b.done)
		if code.Device != "" {
			if err := b.setUp(alive, code); err != nil {
				if alive.Err() == nil {
					b.link.Tell("")
					b.link.Lost(err)
				}
				return
			}
		}
		b.run(alive)
	}()
	return b, nil
}

// Identity returns the account: the line that people text, from the latest Photon report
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

// dir returns the profile folder for the program and the packages it needs
func (b *bridge) dir() string {
	return filepath.Join(b.link.Folder(), "sidecar")
}

// unpack writes the embedded program into the profile folder. It writes each file only when the file changed, so the packages installed
// beside the program stay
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

// node returns the Node program and the environment for Node programs. It uses the program that the settings set, otherwise the copy
// that icebath installs, which it sets up when the copy is missing. The environment is the profile command environment plus the
// variables that the icebath copy needs
func (b *bridge) node(ctx context.Context) (string, map[string]string, error) {
	cfg := b.link.Config
	env := b.terminal.ChildEnv(cfg, nil)
	if named := strings.TrimSpace(cfg.GetString(photonconfig.Node)); named != "" {
		return packages.Lookup(fsx.ExpandHome(named), env), env, nil
	}
	runner, err := b.packages.Ensure(b.consenting(ctx), cfg, packages.Node, packages.Ensuring{Base: env})
	if err != nil {
		return "", nil, errors.New("Node could not be set up, which iMessage through Photon needs. " + strs.Full(err.Error()))
	}
	found, err := b.packages.Installed(packages.Node, false)
	if err != nil || found == nil || found.Binary == "" {
		return "", nil, errors.New("Node could not be set up, which iMessage through Photon needs. Install it in /programs, or name " +
			"your own under Node program.")
	}
	return found.Binary, runner.Env, nil
}

// consenting returns ctx with a consent that gives a missing program to the chat apps page and refuses.
func (b *bridge) consenting(ctx context.Context) context.Context {
	return packages.WithConsent(ctx, func(_ context.Context, program, _ string) error {
		b.link.Needs(program)
		return errors.New("Install " + program + " in /chatapps " + photonconfig.Name + ".")
	})
}

// stale reports whether the program came with other packages than the installed packages: its lock changed after npm last installed
// them
func stale(dir string) bool {
	lock, err := os.Stat(filepath.Join(dir, "package-lock.json"))
	if err != nil {
		return false
	}
	installed, err := os.Stat(filepath.Join(dir, "node_modules", ".package-lock.json"))
	return err == nil && lock.ModTime().After(installed.ModTime())
}

// install sets up the packages that the program needs, the Photon library among them, the first time, whenever they are gone and
// whenever the program came with other packages. It runs npm ci, then npm install when npm ci fails. The packages installed before stay
// in use when the update fails
func (b *bridge) install(ctx context.Context, base map[string]string) error {
	dir := b.dir()
	present := fsx.IsDir(filepath.Join(dir, "node_modules", "spectrum-ts"))
	if present && !stale(dir) {
		return nil
	}
	runner, err := b.packages.Ensure(b.consenting(ctx), b.link.Config, packages.NPM, packages.Ensuring{Base: base})
	if err != nil {
		return errors.New("npm could not be set up, which installs what iMessage through Photon needs. " + strs.Full(err.Error()))
	}
	b.link.Log().Info().Msg("Installing what iMessage through Photon needs, which takes a few minutes the first time")
	b.link.Tell("Setting up iMessage, which takes a few minutes the first time.")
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
			Msg("What iMessage through Photon needs could not be brought up to date, so what was installed before is used")
		return nil
	}
	return errors.New("What iMessage through Photon needs could not be installed. npm said: " + strs.Full(strs.Filled(last, "nothing")))
}

// step runs one setup step for the program in its own process tree, which dies with icebath. It kills the whole tree once the limit
// passes or the context ends, and returns the step output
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

// patch mends the Photon library, which loses the text in a message that also carries files. The program still runs without the mend
func (b *bridge) patch(ctx context.Context, node string, env map[string]string) {
	dir := b.dir()
	if out, err := b.step(ctx, patchLimit, dir, env, node, filepath.Join(dir, "patch-spectrum-mixed-attachments.mjs"), dir); err != nil {
		b.link.Log().Warn().Err(err).Str("output", strs.Line(out)).
			Msg("Photon's library could not be patched, so the text in a message with files may be lost")
	}
}

// listening matches the line that the program writes once it listens, which ends with the port it took
var listening = regexp.MustCompile(`photon-sidecar: listening on \S+:(\d+)\s*$`)

// start launches the program, or connects to the program that the user runs, and waits until the program answers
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
			return nil, fmt.Errorf("The program you run for iMessage did not answer on port %d. Start it in %s with the project, the "+
				"port and the token set here.", port, b.dir())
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
	// The program takes the port the settings name, which has to be free, or one the system picks for it
	if port != 0 {
		listener, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			return nil, fmt.Errorf("Port %d is taken by another program. Set another one for iMessage under Port, or clear it to have "+
				"a free one picked.", port)
		}
		listener.Close()
	}
	b.patch(ctx, node, env)
	token = strs.Filled(token, strs.Random(48))
	// The program gets the project, its listen address, the token that every call carries, the order to exit when its input ends,
	// whether it sends telemetry to Photon and read receipts to people, the Photon check timeout, and the byte limit for an inline file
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
	// The program ends when its input ends, so it never outlives icebath. Its output and its errors share one pipe
	command.Stdin, command.Stdout, command.Stderr = inR, outW, outW
	terminal.NewSession(command)
	err = command.Start()
	fsx.CloseAll(inR, outW)
	if err != nil {
		fsx.CloseAll(inW, outR)
		return nil, errors.New("The program that talks to Photon could not be started. " + strs.Full(err.Error()))
	}
	tree := terminal.Watch(command)
	tree.Own(b.terminal.Supervisor)
	terminal.RegisterChild(cfg, tree.Pid(), purpose)
	program := &running{token: token, tree: tree, in: inW, done: make(chan struct{})}
	late := time.NewTimer(readyLimit)
	defer late.Stop()
	// Each program line goes to the log, and start waits for the line that reports the program port
	logger, bound := b.link.Log(), make(chan int, 1)
	go func() {
		written := bufio.NewReaderSize(outR, 64<<10)
		for {
			// A line longer than is kept is read past, so the lines after it are still read and the program never waits on a full pipe
			line, long, err := lines.Next(written, lineLimit)
			switch {
			case long:
				logger.Debug().Int("limit", lineLimit).Msg("The program that talks to Photon wrote a line too long to keep")
			case err == nil || line != "":
				if found := listening.FindStringSubmatch(line); found != nil {
					if taken, err := strconv.Atoi(found[1]); err == nil {
						select {
						case bound <- taken:
						default:
						}
					}
				}
				logger.Debug().Str("line", line).Msg("The program that talks to Photon wrote a line")
			}
			if err == nil {
				continue
			}
			// The output ends with the program, and the pipe closes after the program exits. Any other failure leaves a running program
			// with unread output, so the reader closes the program input to end it and kills its tree when it keeps running
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) {
				logger.Error().Err(err).Msg("The Photon program's output could not be read, so the program was ended")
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
	// After the program exits, its whole tree ends too, and the pipes close once the rest of the output had time to be read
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
		return nil, errors.New("The program that talks to Photon did not start listening in time. Its lines are in the log.")
	}
	if err := b.answers(ctx, program, late.C); err != nil {
		b.end(program)
		return nil, err
	}
	return program, nil
}

// answers waits until the program answers a health check, or until late fires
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
			return errors.New("The program that talks to Photon did not answer in time. " + strs.Full(err.Error()))
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// ended returns the error for a program that exited during startup
func ended(program *running) error {
	return fmt.Errorf("The program that talks to Photon ended as it started, with code %d. Its lines are in the log.", program.code)
}

// end stops a program that icebath started. It closes the program input, which ends the program, asks the program to shut down, and
// kills the whole tree once the grace period runs out. A program that the user runs keeps running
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

// refusal is a failed program call: the program message, the failure class, whether a later try may pass, and the HTTP status
type refusal struct {
	said, class string
	later       bool
	status      int
}

func (r *refusal) Error() string { return r.said }

// call posts the body to a program path and reads the answer into out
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
		said := strs.Full(strs.Filled(told.Error, string(raw), "The program did not give a reason"))
		failed := &refusal{said: said, class: told.Class, later: told.Retryable, status: response.StatusCode}
		if told.Class == "target_not_allowed" {
			failed.said, failed.later = "A shared Photon line can't be the first to write to someone. They have to text the line first, or "+
				"the project needs its own line.", false
		}
		return failed
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// current returns the running program, or nil when no program runs
func (b *bridge) current() *running {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.program
}

// run keeps the program running until the connection ends. It starts the program, reads the messages that arrive from it, checks its
// health, and starts a new program after a wait when the program exits or loses Photon for good. Five failed starts in a row lose the
// connection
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
			b.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("The program that talks to Photon could not be started")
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
		// The user's number is named to the project once the program runs, so Photon lets it text the agent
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
		b.link.Log().Warn().Str("why", why).Str("again", strs.Span(wait)).Msg("The program that talks to Photon is started again")
		if !wire.Sleep(ctx, wait) {
			return
		}
	}
}

// probe asks the program whether Photon still answers. It returns alive when Photon answers, hung when the check times out, and unsure
// on any other failure, such as a missing network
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

// watch follows the program until it needs a restart and returns the reason: the program exited, its Photon connection broke, or
// Photon stopped answering it. A Photon check runs only after a quiet period as long as the probe interval setting, because a line may
// stay quiet for hours, and only for a program that icebath started and can start again
func (b *bridge) watch(ctx context.Context, program *running, probeEvery time.Duration, mostHung int) string {
	health := time.NewTicker(healthEvery)
	defer health.Stop()
	// The Photon checks run when the timer fires. Without checks, probing stays nil and the loop never reads the timer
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
			return "the connection ended"
		case <-program.done:
			if program.code == degradedExit {
				return "its connection to Photon stayed broken"
			}
			return fmt.Sprintf("it ended with code %d", program.code)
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
				b.link.Log().Debug().Err(err).Msg("The program that talks to Photon did not say how it is doing")
				continue
			}
			stream := told.Stream
			if stream.Staleness.Zombie {
				b.link.Log().Warn().Str("silent", strs.Span(time.Duration(stream.Staleness.Silent)*time.Millisecond)).
					Str("check", stream.Staleness.Outcome).Msg("Photon has sent nothing for long enough that its connection may be dead")
			}
			if stream.OK != nil && !*stream.OK {
				return fmt.Sprintf("its connection to Photon broke %s ago: %s", strs.Span(time.Duration(stream.Degraded)*time.Millisecond),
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
				b.link.Log().Warn().Int("hung", hung+1).Int("most", mostHung).Msg("Photon did not answer a check")
				if hung++; hung >= mostHung {
					return "Photon stopped answering"
				}
			}
			probe.Reset(probeEvery)
		}
	}
}

// read follows the inbound program stream, one message on each line, until the program is gone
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

// worded returns the text for iMessage and its format: markdown with bold and italic when the profile sends formatting and the text has
// no link, plain text otherwise
func (b *bridge) worded(markdown string) (string, string) {
	if b.markdown && !linked.MatchString(markdown) {
		return markdown, "markdown"
	}
	return markup.Render(markdown, markup.Plain), "text"
}
