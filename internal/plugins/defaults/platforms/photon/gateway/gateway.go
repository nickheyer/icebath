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

// The Node program that talks to Photon, as it is compiled into icebath
//
//go:embed sidecar/*
var sidecar embed.FS

// messageLimit is the most characters icebath puts in one iMessage. The host splits a longer reply into several messages.
const messageLimit = 8000

// Longest line of what the program writes that is kept for the log
const lineLimit = 1 << 20

// How long the program has to start, how long one call of it may take, how long its packages may take to install and the mend of
// Photon's library to run, how often it is asked how it is doing, how much longer than a check of Photon the question for one may take,
// how long it gets to end on its own before its whole tree is killed, and how long what is left of its output gets to be read once it
// ended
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

// What the program and the steps that set it up are recorded as in the ledger of the processes icebath started
const (
	purpose      = "photon-sidecar"
	setupPurpose = "photon-setup"
)

// What every call of the program carries to show it comes from icebath
const tokenHeader = "X-Icebath-Sidecar-Token"

// The code the program ends with when its connection to Photon stayed broken, which a new program mends
const degradedExit = 75

// What the agent is told of writing over iMessage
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
		// The id of a chat is a phone number or what iMessage names a group by, whole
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

// A program that talks to Photon: where it listens and the token its calls carry
type running struct {
	base, token string
	// Its process tree and the input it ends with, nil for a program the user runs themselves
	tree *terminal.HostProc
	in   *os.File
	// Closed once it ended, with the code it ended with
	done chan struct{}
	code int
	// Ends it once
	once sync.Once
}

// Starts the program for a project and waits until it answers
var launch = (*bridge).start

// A profile's connection to iMessage through Photon. Photon speaks only through its own library for Node, so a small Node program runs
// beside icebath: icebath starts it, hands it the profile's project, reads what arrives from it and has it send. A profile without a
// project signs in to Photon once, which makes the project and the line people text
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
	// Messages icebath sent, oldest first, and what each said, so an answer or a mark on one is known as being on its own and what it
	// answers is told
	sent  []string
	wrote map[string]string
	// The last message of each chat, which a mark without a message named goes on, and when a link was last sent or seen there
	last  map[string]string
	links map[string]time.Time
	// Choices offered in each chat that wait to be picked, by what each is called
	choices map[string]map[string]string
	// What a placeholder of iMessage waits on in each chat: the file it stands for
	placeholders map[string]*time.Timer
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
	// Calls of the program stay on this computer, so no proxy stands between
	b := &bridge{
		link:         link,
		packages:     manager,
		terminal:     commands,
		client:       &http.Client{Transport: &http.Transport{Proxy: nil, DialContext: httpx.Dial}},
		markdown:     cfg.GetBool(photonconfig.Markdown),
		project:      strings.TrimSpace(cfg.GetString(photonconfig.ProjectID)),
		secret:       strings.TrimSpace(cfg.GetString(photonconfig.ProjectSecret)),
		wrote:        map[string]string{},
		last:         map[string]string{},
		links:        map[string]time.Time{},
		choices:      map[string]map[string]string{},
		placeholders: map[string]*time.Timer{},
		marks:        map[string]string{},
		typing:       map[string]time.Time{},
		done:         make(chan struct{}),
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
		// The user signs in to Photon first, which is told where to do so and waited on beside the connection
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

// The account is the line people text, as far as Photon told it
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
	for _, waiting := range b.placeholders {
		waiting.Stop()
	}
	b.mu.Unlock()
	b.client.CloseIdleConnections()
	return nil
}

// Folder the program is kept in for the profile, with the packages it needs
func (b *bridge) dir() string {
	return filepath.Join(b.link.Folder(), "sidecar")
}

// Writes the program as it is compiled into icebath into the profile's folder, each file only when it changed, so the packages that
// were installed beside it stay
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

// Node and the environment the programs of it run with: the one the settings name, otherwise icebath's own, set up when it is not there
// yet. The environment is the one the profile's commands get, with what icebath's Node needs over it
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

// Whether the program came with other packages than those installed beside it: its lock was written since npm last installed them
func stale(dir string) bool {
	lock, err := os.Stat(filepath.Join(dir, "package-lock.json"))
	if err != nil {
		return false
	}
	installed, err := os.Stat(filepath.Join(dir, "node_modules", ".package-lock.json"))
	return err == nil && lock.ModTime().After(installed.ModTime())
}

// Installs the packages the program needs, Photon's library among them, the first time, whenever they are gone and whenever the program
// came with other ones: npm ci, and npm install where that fails. Those installed before stay in use when they could not be brought up
// to date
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

// Runs one step of setting the program up in a process tree of its own that dies with icebath, its whole tree killed once the limit
// passes or the context ends: what it wrote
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

// Mends Photon's library, which loses the words of a message that also carries files. The program still runs without the mend
func (b *bridge) patch(ctx context.Context, node string, env map[string]string) {
	dir := b.dir()
	if out, err := b.step(ctx, patchLimit, dir, env, node, filepath.Join(dir, "patch-spectrum-mixed-attachments.mjs"), dir); err != nil {
		b.link.Log().Warn().Err(err).Str("output", strs.Line(out)).
			Msg("Photon's library could not be patched, so the text in a message with files may be lost")
	}
}

// What the program writes once it listens, which ends in the port it took
var listening = regexp.MustCompile(`photon-sidecar: listening on \S+:(\d+)\s*$`)

// Starts the program, or reaches the one the user runs themselves, and waits until it answers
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
	// What the program is handed: the project, where it listens and the token every call carries, that it ends with its input, what it
	// shares with Photon and tells people, how long a check of Photon waits, and the largest file of a message it reads for icebath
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
	// The program ends when what it reads from ends, so it never outlives icebath. What it writes and its errors come on one pipe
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
	// Its lines go to the log, and the one that names the port it listens on is waited for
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
			// What it writes ends with it, and the pipe is closed here once it ended: only another failure leaves a program running that
			// nothing reads anymore, which is ended by closing its input, and stopped when it does not end on that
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
	// Once it ended, what it started is ended with it, and the pipes are let go of once what is left of them had its time to be read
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

// Waits until the program answers being asked how it is doing, as long as late lets it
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

// Why a program ended as it started
func ended(program *running) error {
	return fmt.Errorf("The program that talks to Photon ended as it started, with code %d. Its lines are in the log.", program.code)
}

// Ends a program icebath started: its input closed, which it ends with, and asked to shut down, then its whole tree killed once the
// grace runs out. A program the user runs themselves is left running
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

// The program said a call failed: what it said, the kind of failure it named, whether a later try may pass, and the status it answered
type refusal struct {
	said, class string
	later       bool
	status      int
}

func (r *refusal) Error() string { return r.said }

// Calls the program and reads what it answers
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

// The program that runs now
func (b *bridge) current() *running {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.program
}

// Keeps the program running until the connection ends: it is started, what arrives from it is read, it is asked how it is doing, and one
// that ended or lost Photon for good is started again after a wait. A program that could not be started five times in a row loses the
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

// Asks the program whether Photon still answers it: alive when it does, hung when the question got no answer in time, and unsure when
// it failed any other way, as it does without a network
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

// Watches the program until it has to be started again, and says why: it ended, its connection to Photon broke, or Photon stopped
// answering it. Photon is only asked whether it still answers after nothing arrived for as long as the settings say, since a line may be
// quiet for hours, and only by a program icebath started, which it can start again
func (b *bridge) watch(ctx context.Context, program *running, probeEvery time.Duration, mostHung int) string {
	health := time.NewTicker(healthEvery)
	defer health.Stop()
	// The checks of Photon come when the timer fires, which nothing hears where there are none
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

// Reads what arrives from the program, a message to a line, until the program is gone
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

// The text as iMessage shows it: bold and italic kept where the profile sends formatting and the text has no link, plain otherwise
func (b *bridge) worded(markdown string) (string, string) {
	if b.markdown && !linked.MatchString(markdown) {
		return markdown, "markdown"
	}
	return markup.Render(markdown, markup.Plain), "text"
}
