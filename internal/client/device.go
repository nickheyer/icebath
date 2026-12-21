package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	devicev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/device/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/device/v1/devicev1connect"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Device modes: ask the user before every action, allow every action at once, or offer nothing.
const (
	DeviceAsk    = "ask"
	DeviceAlways = "always"
	DeviceOff    = "off"
)

// DeviceDriver is the program whose presence the device declares as computer_use: the driver a remote agent's computer use runs on
// this computer.
const DeviceDriver = "cua-driver"

// DeviceBridge is the feature a server names in capability negotiation when it takes a declared device and serves its requests. A client
// declares its computer only to a server that names it.
const DeviceBridge = "device_bridge"

// Device limits.
const (
	// Output a client keeps per exec: past it the tail is kept and the result says the head was cut.
	deviceOutputMost = 1 << 20
	// A session grant lasts this long unless the user changes the mode first.
	deviceSessionLife = 12 * time.Hour
	// A once grant covers one tool call; one its call never released expires on its own after this long.
	deviceOnceLife = 2 * time.Minute
	// Most grants kept at once: past it the grant closest to expiring is forgotten, so a server cannot grow the table without bound.
	deviceGrantsMost = 1024
	// Longest text a declaration field carries, in characters.
	deviceTextMost = 512
	// After the shell exits, how long output is still collected before the answer goes back. A backgrounded job inherits the output
	// pipe, so waiting for the pipe to close would wait for that job to end.
	deviceDrain = 250 * time.Millisecond
	// Exit codes of an exec stopped by its timeout and of one cancelled.
	deviceTimedOut  = 124
	deviceCancelled = 130
)

// DeviceConsent is one action a server asks to take on this computer, shown to the user in ask mode.
type DeviceConsent struct {
	Profile, Session string
	// The model tool, a one-line summary and the full command, path or input.
	Tool, Summary, Detail string
}

// DeviceDecision is the user's answer to a DeviceConsent.
type DeviceDecision int

const (
	DeviceDeny DeviceDecision = iota
	// Allow this one tool call.
	DeviceAllowOnce
	// Allow this and later calls of the same session until the grant expires or the mode changes.
	DeviceAllowSession
)

// deviceGrant is one grant this client minted, bound to the profile and session it was asked for.
type deviceGrant struct {
	profile, chat string
	until         time.Time
}

// deviceRun is one exec running on this computer, with the session whose grant started it: only that session may cancel it.
type deviceRun struct {
	cmd           *exec.Cmd
	profile, chat string
	stop          chan struct{}
	once          sync.Once
}

// cancel stops the exec, reporting it cancelled.
func (r *deviceRun) cancel() {
	r.once.Do(func() { close(r.stop) })
}

// Device offers the computer this client runs on to the agent of a server on another machine. The client is the authority: it mints a
// grant for every action the user allows, checks the grant on every exec and refuses anything else, so nothing the server or its model
// sends can act on this computer without the user. Commands get this computer's environment without anything named like a credential
// and without this app's own settings. Declare it with Declare, then keep Serve running while the connection lasts.
type Device struct {
	facts *serverv1.Device
	// bash runs every command, or "" when this computer has none.
	bash string
	// driver is the cua-driver commands run with, or "" when this computer has none.
	driver string
	// consent asks the user about one action in ask mode. Nil denies every action there.
	consent func(ctx context.Context, ask DeviceConsent) DeviceDecision

	mu      sync.Mutex
	mode    string
	grants  map[string]deviceGrant
	running map[string]*deviceRun
	// Closed and replaced on every mode change, which withdraws every consent still asked.
	changed chan struct{}
}

// NewDevice returns this computer as a device with id, a stable per-install ID of 8-64 characters of A-Z, a-z, 0-9, "_" or "-", in mode.
// version names the client app. driver is the cua-driver this client manages, or "" to use one on PATH. consent asks the user in ask
// mode.
func NewDevice(id, version, mode, driver string, consent func(ctx context.Context, ask DeviceConsent) DeviceDecision) *Device {
	facts, bash, found := describe(id, version, driver)
	return &Device{facts: facts, bash: bash, driver: found, consent: consent, mode: deviceMode(mode), grants: map[string]deviceGrant{},
		running: map[string]*deviceRun{}, changed: make(chan struct{})}
}

// deviceFile is the file in this computer's settings folder that keeps the device's ID and mode.
const deviceFile = "device.json"

// DeviceSettings is what this computer keeps about offering itself to a remote agent: its stable ID and the mode the user chose. They
// live on this computer alone, so no server ever sets or widens them.
type DeviceSettings struct {
	ID   string `json:"device_id"`
	Mode string `json:"mode"`
}

// deviceID matches a device ID a server accepts.
var deviceID = lazyRegexp(`^[A-Za-z0-9_-]{8,64}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// LoadDevice reads the device settings kept in dir. A missing or malformed file reads as a fresh install with execution off, and an ID
// is created and kept the first time one is missing.
func LoadDevice(dir string) (DeviceSettings, error) {
	var settings DeviceSettings
	if data, err := os.ReadFile(filepath.Join(dir, deviceFile)); err == nil {
		json.Unmarshal(data, &settings)
	}
	settings.Mode = deviceMode(settings.Mode)
	if deviceID().MatchString(settings.ID) {
		return settings, nil
	}
	id := make([]byte, 16)
	rand.Read(id)
	settings.ID = hex.EncodeToString(id)
	if err := SaveDevice(dir, settings); err != nil {
		return DeviceSettings{}, err
	}
	return settings, nil
}

// SaveDevice keeps settings in dir, readable by this computer's account alone.
func SaveDevice(dir string, settings DeviceSettings) error {
	settings.Mode = deviceMode(settings.Mode)
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	if err := fsx.Write(filepath.Join(dir, deviceFile), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("This computer's settings for offering it to a remote agent could not be saved in %s: %w", dir, err)
	}
	return nil
}

// deviceMode returns mode, or off for anything but ask and always.
func deviceMode(mode string) string {
	if mode == DeviceAsk || mode == DeviceAlways {
		return mode
	}
	return DeviceOff
}

// Bridged reports whether a server that answered with features takes a declared device.
func Bridged(features []string) bool {
	return slices.Contains(features, DeviceBridge)
}

// Mode returns the device's mode.
func (d *Device) Mode() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.mode
}

// Declaration returns the device as a window declares it. Off carries only the ID, so a server learns the device was turned off and
// nothing about this computer.
func (d *Device) Declaration() *serverv1.Device {
	mode := d.Mode()
	if mode == DeviceOff {
		return &serverv1.Device{DeviceId: d.facts.GetDeviceId(), Mode: DeviceOff}
	}
	facts := proto.CloneOf(d.facts)
	facts.Mode = mode
	return facts
}

// Declare sends the device's declaration for conn's window.
func (d *Device) Declare(ctx context.Context, conn *connect.Client) error {
	_, err := serverv1connect.NewServerServiceClient(conn).Declare(ctx, &serverv1.DeclareRequest{Device: d.Declaration()})
	return err
}

// SetMode switches between ask, always and off and declares the device again on conn, unless conn is nil. A change forgets every grant
// and withdraws every consent still asked, as a setting change must; off also stops every command still running and ends Serve.
func (d *Device) SetMode(ctx context.Context, conn *connect.Client, mode string) error {
	mode = deviceMode(mode)
	d.mu.Lock()
	if mode == d.mode {
		d.mu.Unlock()
		return nil
	}
	d.mode = mode
	clear(d.grants)
	close(d.changed)
	d.changed = make(chan struct{})
	d.mu.Unlock()
	if mode == DeviceOff {
		d.stopAll()
	}
	if conn == nil {
		return nil
	}
	return d.Declare(ctx, conn)
}

// Serve keeps conn's Serve stream open and answers each request until ctx ends or the stream fails. Every command still running when
// it returns is stopped, since nothing can read its output any more.
func (d *Device) Serve(ctx context.Context, conn *connect.Client) error {
	ctx, cancel := context.WithCancel(ctx)
	stream, err := devicev1connect.NewDeviceServiceClient(conn).Serve(ctx)
	if err != nil {
		cancel()
		return err
	}
	var work sync.WaitGroup
	defer func() {
		// Stop first: every answer still being worked on ends at once, then nothing writes to the stream any more.
		cancel()
		d.stopAll()
		work.Wait()
		stream.Close()
	}()
	// Turning the device off ends the stream: nothing may run on this computer until it is turned on again.
	work.Go(func() {
		for {
			d.mu.Lock()
			changed := d.changed
			d.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-changed:
				if d.Mode() == DeviceOff {
					cancel()
					return
				}
			}
		}
	})
	// A send reports io.EOF when the call failed before the send finished, and only Receive carries that failure.
	if err := stream.Send(&devicev1.ServeRequest{Kind: &devicev1.ServeRequest_Open{Open: &devicev1.Open{DeviceId: d.facts.GetDeviceId()}}}); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	if first.GetReady() == nil {
		return errors.New("The server did not accept this computer's Serve stream.")
	}
	var sending sync.Mutex
	send := func(answer *devicev1.Answer) {
		sending.Lock()
		defer sending.Unlock()
		if err := stream.Send(&devicev1.ServeRequest{Kind: &devicev1.ServeRequest_Answer{Answer: answer}}); err != nil {
			// The stream is gone: Receive fails next and Serve returns.
			cancel()
		}
	}
	var asking sync.Mutex
	asks := map[uint64]context.CancelFunc{}
	for {
		msg, err := stream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return err
		}
		if withdrawn := msg.GetWithdrawn(); withdrawn != nil {
			asking.Lock()
			if stop := asks[withdrawn.GetId()]; stop != nil {
				stop()
			}
			asking.Unlock()
			continue
		}
		ask := msg.GetAsk()
		if ask == nil {
			continue
		}
		askCtx, stop := context.WithCancel(ctx)
		asking.Lock()
		asks[ask.GetId()] = stop
		asking.Unlock()
		work.Go(func() {
			defer func() {
				asking.Lock()
				delete(asks, ask.GetId())
				asking.Unlock()
				stop()
			}()
			answer := d.answer(askCtx, ask)
			answer.Id = ask.GetId()
			send(answer)
		})
	}
}

// failed is a refusal answer.
func failed(code devicev1.Refusal, message string) *devicev1.Answer {
	return &devicev1.Answer{Result: &devicev1.Answer_Failed{Failed: &devicev1.Failed{Code: code, Message: message}}}
}

// answer answers one ask.
func (d *Device) answer(ctx context.Context, ask *devicev1.Ask) *devicev1.Answer {
	if ask.GetDeviceId() != d.facts.GetDeviceId() {
		return failed(devicev1.Refusal_REFUSAL_OTHER_DEVICE, "this window serves another computer")
	}
	off := d.Mode() == DeviceOff
	switch request := ask.GetRequest().(type) {
	case *devicev1.Ask_Authorize:
		if off {
			return deviceDenied("off")
		}
		return d.authorize(ctx, ask, request.Authorize)
	case *devicev1.Ask_Exec:
		if off {
			return failed(devicev1.Refusal_REFUSAL_DENIED, "execution on this computer is turned off")
		}
		return d.exec(ctx, ask, request.Exec)
	case *devicev1.Ask_Cancel:
		return &devicev1.Answer{Result: &devicev1.Answer_Cancel{Cancel: &devicev1.CancelResult{Cancelled: d.cancel(ask, request.Cancel.GetExecId())}}}
	case *devicev1.Ask_Release:
		return &devicev1.Answer{Result: &devicev1.Answer_Release{Release: &devicev1.ReleaseResult{Released: d.release(ask, request.Release.GetGrant())}}}
	}
	return failed(devicev1.Refusal_REFUSAL_FAILED, "this client does not know that request")
}

// deviceDenied is an authorization answer that refuses, with reason.
func deviceDenied(reason string) *devicev1.Answer {
	return &devicev1.Answer{Result: &devicev1.Answer_Authorize{Authorize: &devicev1.AuthorizeResult{Denied: true, Reason: reason}}}
}

// authorize mints a grant for one action: at once in always mode, after the user's answer in ask mode. A mode change while the user is
// asked withdraws the question, and a grant is never minted under a mode other than the one it was asked under.
func (d *Device) authorize(ctx context.Context, ask *devicev1.Ask, request *devicev1.AuthorizeRequest) *devicev1.Answer {
	d.mu.Lock()
	mode, changed := d.mode, d.changed
	d.mu.Unlock()
	decision := DeviceAllowSession
	if mode == DeviceAsk {
		decision = DeviceDeny
		if d.consent != nil {
			asked, stop := context.WithCancel(ctx)
			go func() {
				select {
				case <-changed:
					stop()
				case <-asked.Done():
				}
			}()
			decision = d.consent(asked, DeviceConsent{Profile: ask.GetProfile(), Session: ask.GetSessionId(), Tool: request.GetTool(),
				Summary: request.GetSummary(), Detail: request.GetDetail()})
			stop()
		}
	}
	if decision != DeviceAllowOnce && decision != DeviceAllowSession || ctx.Err() != nil {
		return deviceDenied("user")
	}
	id := make([]byte, 24)
	rand.Read(id)
	token := hex.EncodeToString(id)
	life, scope := deviceOnceLife, devicev1.Scope_SCOPE_ONCE
	if decision == DeviceAllowSession {
		life, scope = deviceSessionLife, devicev1.Scope_SCOPE_SESSION
	}
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	select {
	case <-changed:
		// The mode changed while the user was asked: the answer was for a setting that no longer holds.
		if d.mode == DeviceOff {
			return deviceDenied("off")
		}
		return deviceDenied("the setting changed while you were asked")
	default:
	}
	d.pruneLocked(now)
	d.grants[token] = deviceGrant{profile: ask.GetProfile(), chat: ask.GetSessionId(), until: now.Add(life)}
	result := &devicev1.AuthorizeResult{Grant: token, Scope: scope}
	if scope == devicev1.Scope_SCOPE_SESSION {
		result.ExpiresInSeconds = int64(life / time.Second)
	}
	return &devicev1.Answer{Result: &devicev1.Answer_Authorize{Authorize: result}}
}

// pruneLocked forgets expired grants and, past deviceGrantsMost, the grant closest to expiring. Caller holds d.mu.
func (d *Device) pruneLocked(now time.Time) {
	for token, grant := range d.grants {
		if !now.Before(grant.until) {
			delete(d.grants, token)
		}
	}
	for len(d.grants) >= deviceGrantsMost {
		soonest := ""
		for token, grant := range d.grants {
			if soonest == "" || grant.until.Before(d.grants[soonest].until) {
				soonest = token
			}
		}
		delete(d.grants, soonest)
	}
}

// granted says why grant does not let the ask's session run a command, or returns "".
func (d *Device) granted(ask *devicev1.Ask, grant string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	minted, ok := d.grants[grant]
	switch {
	case !ok:
		return "unknown grant: the user has not allowed this action"
	case !time.Now().Before(minted.until):
		delete(d.grants, grant)
		return "the grant has expired"
	case minted.profile != ask.GetProfile() || minted.chat != ask.GetSessionId():
		return "the grant belongs to another chat"
	}
	return ""
}

// release drops grant when the ask's session holds it, reporting whether it did.
func (d *Device) release(ask *devicev1.Ask, grant string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	minted, ok := d.grants[grant]
	if !ok || minted.profile != ask.GetProfile() || minted.chat != ask.GetSessionId() {
		return false
	}
	delete(d.grants, grant)
	return true
}

// exec runs one script with this computer's bash under a grant this client minted.
func (d *Device) exec(ctx context.Context, ask *devicev1.Ask, request *devicev1.ExecRequest) *devicev1.Answer {
	id := request.GetExecId()
	if problem := d.granted(ask, request.GetGrant()); problem != "" {
		return failed(devicev1.Refusal_REFUSAL_DENIED, problem)
	}
	switch {
	case d.bash == "" && runtime.GOOS == "windows":
		return failed(devicev1.Refusal_REFUSAL_FAILED, "Git for Windows is needed to run commands on this computer. Install it from "+
			"https://git-scm.com/download/win, then restart icebath.")
	case d.bash == "":
		return failed(devicev1.Refusal_REFUSAL_FAILED, "Bash is needed to run commands on this computer. Install it, then restart icebath.")
	case id == "" || utf8.RuneCountInString(id) > 64:
		return failed(devicev1.Refusal_REFUSAL_FAILED, "an exec needs an ID of 1-64 characters")
	}
	seconds := min(max(request.GetTimeoutSeconds(), 1), 86_400)
	script := request.GetCommand()
	if cwd := request.GetCwd(); cwd != "" {
		// A missing folder fails the command instead of running it somewhere else.
		script = "cd -- " + strs.Quote(cwd) + " || exit 126\n" + script
	}
	flag := "-c"
	if request.GetLogin() {
		flag = "-lc"
	}
	cmd := exec.Command(d.bash, flag, script)
	cmd.Dir = d.home()
	cmd.Env = deviceEnviron(os.Environ(), runtime.GOOS == "windows", d.driver)
	if stdin := request.Stdin; stdin != nil {
		cmd.Stdin = strings.NewReader(*stdin)
	}
	// The command writes to a pipe of its own, read here, so its exit is seen even while a job it backgrounded holds the pipe open.
	read, write, err := os.Pipe()
	if err != nil {
		return failed(devicev1.Refusal_REFUSAL_FAILED, "the command could not start: "+err.Error())
	}
	cmd.Stdout, cmd.Stderr = write, write
	group(cmd)
	proc.HideWindow(cmd)
	run := &deviceRun{cmd: cmd, profile: ask.GetProfile(), chat: ask.GetSessionId(), stop: make(chan struct{})}
	d.mu.Lock()
	if d.running[id] != nil {
		d.mu.Unlock()
		read.Close()
		write.Close()
		// A reused live ID would orphan the first command from cancel and from off.
		return failed(devicev1.Refusal_REFUSAL_DENIED, "a command with this exec ID is already running")
	}
	d.running[id] = run
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.running, id)
		d.mu.Unlock()
	}()
	if err := cmd.Start(); err != nil {
		read.Close()
		write.Close()
		return failed(devicev1.Refusal_REFUSAL_FAILED, "the command could not start: "+err.Error())
	}
	write.Close()
	out := &tail{}
	drained := make(chan struct{})
	// Reads until every holder of the pipe is gone, which a backgrounded job may delay past the answer: what it writes then is dropped,
	// and it never blocks on a full pipe.
	go func() {
		defer close(drained)
		defer read.Close()
		io.Copy(out, read)
	}()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	timer := time.NewTimer(time.Duration(seconds) * time.Second)
	defer timer.Stop()
	var waited error
	stopped := 0
	select {
	case waited = <-exited:
	case <-timer.C:
		stopped = deviceTimedOut
	case <-run.stop:
		stopped = deviceCancelled
	case <-ctx.Done():
		stopped = deviceCancelled
	}
	if stopped != 0 {
		killGroup(cmd)
		waited = <-exited
	}
	drain := time.NewTimer(deviceDrain)
	select {
	case <-drained:
	case <-drain.C:
	}
	drain.Stop()
	output, truncated := out.settle()
	code := 0
	if exit, ok := errors.AsType[*exec.ExitError](waited); ok {
		code = exit.ExitCode()
	} else if waited != nil {
		code = 1
	}
	if code < 0 {
		code = 1
	}
	switch stopped {
	case deviceTimedOut:
		code = deviceTimedOut
		output += "\n[the command timed out after " + strconv.Itoa(int(seconds)) + " seconds]"
	case deviceCancelled:
		code = deviceCancelled
		output += "\n[the command was cancelled]"
	}
	return &devicev1.Answer{Result: &devicev1.Answer_Exec{Exec: &devicev1.ExecResult{Output: output, ExitCode: int32(code), Truncated: truncated}}}
}

// cancel stops exec id and its process tree when the ask's session started it, reporting whether it did.
func (d *Device) cancel(ask *devicev1.Ask, id string) bool {
	d.mu.Lock()
	run := d.running[id]
	d.mu.Unlock()
	if run == nil || run.profile != ask.GetProfile() || run.chat != ask.GetSessionId() {
		return false
	}
	run.cancel()
	return true
}

// stopAll stops every running exec.
func (d *Device) stopAll() {
	d.mu.Lock()
	running := make([]*deviceRun, 0, len(d.running))
	for _, run := range d.running {
		running = append(running, run)
	}
	d.mu.Unlock()
	for _, run := range running {
		run.cancel()
	}
}

// home is the folder commands start in.
func (d *Device) home() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}

// deviceWithheld matches the environment variables a command for a remote agent never gets: anything named like a credential, this
// app's own settings, which carry the connection's own secrets, and a package manager's launch state.
var deviceWithheld = lazyRegexp(`(?i)TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL|_KEY$|^ICEBATH_|^npm_config_|^npm_package_|^pnpm_config_`)

// deviceEnviron returns base without the variables deviceWithheld matches, with the cua-driver's folder first on PATH so a command naming
// cua-driver runs that one, and on Windows with Git Bash told not to rewrite slash-prefixed arguments into paths.
func deviceEnviron(base []string, windows bool, driver string) []string {
	out := make([]string, 0, len(base)+2)
	pathAt := -1
	present := map[string]bool{}
	withheld := deviceWithheld()
	for _, entry := range base {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" || withheld.MatchString(name) {
			continue
		}
		if strings.EqualFold(name, "PATH") && (windows || name == "PATH") {
			pathAt = len(out)
			if driver != "" {
				entry = name + "=" + strings.Join(slices.DeleteFunc([]string{filepath.Dir(driver), value}, func(s string) bool { return s == "" }),
					string(os.PathListSeparator))
			}
		}
		present[strings.ToUpper(name)] = true
		out = append(out, entry)
	}
	if pathAt < 0 && driver != "" {
		out = append(out, "PATH="+filepath.Dir(driver))
	}
	if windows {
		if !present["MSYS_NO_PATHCONV"] {
			out = append(out, "MSYS_NO_PATHCONV=1")
		}
		if !present["MSYS2_ARG_CONV_EXCL"] {
			out = append(out, "MSYS2_ARG_CONV_EXCL=*")
		}
	}
	return out
}

// tail keeps the last deviceOutputMost bytes written to it until settled, then drops what is written.
type tail struct {
	mu      sync.Mutex
	buf     []byte
	cut     bool
	settled bool
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.settled {
		return len(p), nil
	}
	if len(p) >= deviceOutputMost {
		t.cut = t.cut || len(t.buf) > 0 || len(p) > deviceOutputMost
		t.buf = append(t.buf[:0], p[len(p)-deviceOutputMost:]...)
		return len(p), nil
	}
	t.buf = append(t.buf, p...)
	// The buffer grows to twice the limit before the tail moves down, so each byte is copied a bounded number of times.
	if len(t.buf) > 2*deviceOutputMost {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-deviceOutputMost:]...)
		t.cut = true
	}
	return len(p), nil
}

// settle stops collecting and returns the kept output as valid UTF-8, starting on a whole character, and whether its head was cut.
func (t *tail) settle() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.settled = true
	kept, cut := t.buf, t.cut
	if len(kept) > deviceOutputMost {
		kept, cut = kept[len(kept)-deviceOutputMost:], true
	}
	if cut {
		for i := 0; i < utf8.UTFMax && len(kept) > 0 && !utf8.RuneStart(kept[0]); i++ {
			kept = kept[1:]
		}
	}
	return strings.ToValidUTF8(string(bytes.Clone(kept)), "�"), cut
}

// drivePath matches a Windows drive path.
var drivePath = lazyRegexp(`^([A-Za-z]):[\\/]?`)

// gitBashPath returns a Windows path in the /c/Users form Git Bash takes.
func gitBashPath(path string) string {
	if m := drivePath().FindStringSubmatch(path); m != nil {
		path = "/" + strings.ToLower(m[1]) + "/" + path[len(m[0]):]
	}
	return strings.TrimSuffix(strings.ReplaceAll(path, `\`, "/"), "/")
}

// describe returns this computer's declaration facts, the bash its commands run with and the cua-driver they run, taking driver when it
// names a file and else one on PATH.
func describe(id, version, driver string) (*serverv1.Device, string, string) {
	host := proc.ReadHost()
	facts := &serverv1.Device{DeviceId: id, Arch: host.NativeArch, AppVersion: deviceText(version, 64), OsVersion: osVersion()}
	switch runtime.GOOS {
	case "windows":
		facts.Os = "windows"
	case "darwin":
		facts.Os = "macos"
	default:
		facts.Os = "linux"
	}
	facts.Hostname, _ = os.Hostname()
	if account, err := user.Current(); err == nil {
		facts.Username = account.Username
	}
	facts.Home, _ = os.UserHomeDir()
	bash := findBash()
	facts.ShellAvailable = bash != ""
	facts.Cwd, facts.TempDir = facts.Home, os.TempDir()
	switch {
	case runtime.GOOS == "windows":
		facts.Cwd, facts.TempDir = gitBashPath(facts.Cwd), gitBashPath(facts.TempDir)
		facts.Shell = "Git Bash (not installed)"
		if bash != "" {
			facts.Shell = "Git Bash (" + bash + ")"
		}
	case bash != "":
		facts.Shell = "bash (" + bash + ")"
	default:
		facts.Shell = "bash (not installed)"
	}
	found := ""
	if info, err := os.Stat(driver); driver != "" && err == nil && !info.IsDir() {
		found = filepath.Clean(driver)
	} else if path, err := exec.LookPath(DeviceDriver); err == nil {
		found = path
	}
	facts.ComputerUse = found != ""
	facts.OsVersion, facts.Hostname, facts.Username = deviceText(facts.OsVersion, deviceTextMost), deviceText(facts.Hostname, deviceTextMost),
		deviceText(facts.Username, deviceTextMost)
	facts.Home, facts.Shell = deviceText(facts.Home, deviceTextMost), deviceText(facts.Shell, deviceTextMost)
	facts.Cwd, facts.TempDir, facts.Arch = deviceText(facts.Cwd, deviceTextMost), deviceText(facts.TempDir, deviceTextMost), deviceText(facts.Arch, 32)
	return facts, bash, found
}

// findBash returns the bash this computer runs commands with: Git Bash on Windows, PATH first elsewhere, or "". A bare sh is never taken:
// the server's scripts use bash's builtins and arrays.
func findBash() string {
	onPath := packages.Which("bash", os.Getenv("PATH"))
	candidates := packages.PosixBashCandidates(os.Getenv)
	if runtime.GOOS == "windows" {
		candidates = packages.WindowsBashCandidates("", onPath, os.Getenv)
	} else if onPath != "" {
		candidates = append([]string{onPath}, candidates...)
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return filepath.Clean(candidate)
		}
	}
	return ""
}

// deviceText cuts text to at most limit characters.
func deviceText(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit])
}
