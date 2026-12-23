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
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	devicev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/device/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/device/v1/devicev1connect"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Device modes: ask the user before every action, allow every action at once, or offer nothing.
const (
	DeviceAsk    = "ask"
	DeviceAlways = "always"
	DeviceOff    = "off"
)

// DeviceDriver is the driver a remote agent's computer use runs with on this computer. A device declares computer_use when it finds
// it.
const DeviceDriver = "cua-driver"

// DeviceBridge is the feature a server names in capability negotiation when it takes a declared device and serves its requests. A client
// declares its computer only to a server that names it.
const DeviceBridge = server.DeviceBridge

// Device limits.
const (
	// The output a client keeps per exec, in bytes: past it the tail is kept and the result says the head was cut.
	deviceOutputMost = 1 << 20
	// A session grant lasts this long unless the user changes the mode first.
	deviceSessionLife = 12 * time.Hour
	// A once grant covers one tool call. A once grant its call never released expires on its own after this long.
	deviceOnceLife = 2 * time.Minute
	// Most grants kept at once: past it the grant closest to expiring is forgotten, so a server cannot grow the table without bound.
	deviceGrantsMost = 1024
	// Longest text a declaration field carries, in characters.
	deviceTextMost = 512
	// After the shell exits, how long output is still collected before the answer goes back. A backgrounded job inherits the output
	// pipe, so waiting for the pipe to close would wait for that job to end.
	deviceDrain = 250 * time.Millisecond
	// Exit codes an exec answers with when its timeout stops it and when it is cancelled.
	deviceTimedOut  = 124
	deviceCancelled = 130
	// Longest wait for another program on this computer that keeps the device's settings at the same moment.
	deviceLockWait = 10 * time.Second
)

// DeviceConsent is one action a server asks to take on this computer, shown to the user in ask mode. Allowing it runs exactly what the
// server sends, and every field comes from the server and its model, so each one shows its hidden and control characters as visible
// escapes (safetext.Reveal) and Profile, Session, Tool and Summary are each one line.
type DeviceConsent struct {
	Profile, Session string
	// The model tool, a one-line summary and the full command, path or input.
	Tool, Summary, Detail string
	// Set when the server or this client found hidden or control characters in any field, which a prompt tells the user before they
	// answer.
	Hidden bool
}

// DeviceDecision is the user's answer to a DeviceConsent.
type DeviceDecision int

const (
	DeviceDeny DeviceDecision = iota
	// Allow this one tool call.
	DeviceAllowOnce
	// Allow this call and the later calls in the same session until the grant expires or the mode changes.
	DeviceAllowSession
)

// deviceGrant is one grant this client minted, bound to the profile and session it was asked for.
type deviceGrant struct {
	profile, chat string
	until         time.Time
}

// deviceRun is one exec running on this computer and the session that started it under its grant: only that session may cancel it.
type deviceRun struct {
	profile, chat string
	stop          chan struct{}
	once          sync.Once
}

// cancel stops the exec, reporting it cancelled.
func (r *deviceRun) cancel() {
	r.once.Do(func() { close(r.stop) })
}

// runKey is one exec: its ID on the Serve stream that asked for it. Two servers may pick the same ID, and neither reaches the other's
// command.
type runKey struct {
	stream uint64
	id     string
}

// Device offers this computer to the agent a server on another machine runs. The client is the authority: it mints a
// grant for every action the user allows, checks the grant on every exec and refuses anything else, so nothing the server or its model
// sends can act on this computer without the user. Commands get this computer's environment without anything named like a credential
// and without icebath's own settings. Declare it with Declare, then keep Serve running while the connection lasts. One Device may serve
// several connections at once: grants are shared, and each Serve stream's commands are its own.
type Device struct {
	id, version string
	// Returns the cua-driver this client manages, or "" to look for it on PATH. Nil looks on PATH only.
	driver func() string
	// Asks the user about one action in ask mode. Nil denies every action there.
	consent func(ctx context.Context, ask DeviceConsent) DeviceDecision
	// The one-slot turn consent questions take, so the user is asked about one action at a time.
	asking chan struct{}

	mu sync.Mutex
	// The bash every command runs with and the cua-driver commands find first on PATH, as last found. Empty when this computer lacks
	// them.
	bash, found string
	mode        string
	grants      map[string]deviceGrant
	running     map[runKey]*deviceRun
	// Serve streams opened so far, which numbers each one.
	streams uint64
	// Closed and replaced on every mode change, which withdraws every consent still asked.
	changed chan struct{}
}

// NewDevice returns this computer as a device with id, a stable per-install ID of 8-64 characters of A-Z, a-z, 0-9, "_" or "-", in mode.
// version is the client program's version. driver returns the cua-driver this client manages, or "" to look for it on PATH, and is
// asked again on every declaration, so a driver installed later counts. consent asks the user in ask mode and answers DeviceDeny when
// its ctx ends, which happens when the server stops waiting or the mode changes. It is asked about one action at a time.
func NewDevice(id, version, mode string, driver func() string, consent func(ctx context.Context, ask DeviceConsent) DeviceDecision) *Device {
	d := &Device{id: id, version: version, driver: driver, consent: consent, asking: make(chan struct{}, 1), mode: deviceMode(mode),
		grants: map[string]deviceGrant{}, running: map[runKey]*deviceRun{}, changed: make(chan struct{})}
	d.describe()
	return d
}

// deviceFile is the file in this computer's settings folder that keeps the device's ID and mode.
const deviceFile = "device.json"

// deviceLock is the lock file that keeps two programs on this computer from making two IDs for one device.
const deviceLock = "device.lock"

// DeviceSettings is what this computer keeps about offering itself to a remote agent: its stable ID and the mode the user chose. They
// live only on this computer, so no server ever sets or widens them.
type DeviceSettings struct {
	ID   string `json:"device_id"`
	Mode string `json:"mode"`
}

// deviceID matches a device ID a server accepts.
var deviceID = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`) })

// readDevice reads the device settings kept in dir. found is false when no settings file is there, and err is set when one is there
// but cannot be read. A file that does not parse reads as empty, a mode other than ask and always reads as off, and the ID is returned
// as written, valid or not.
func readDevice(dir string) (settings DeviceSettings, found bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, deviceFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return DeviceSettings{Mode: DeviceOff}, false, nil
	case err != nil:
		return DeviceSettings{}, true, err
	}
	if json.Unmarshal(data, &settings) != nil {
		settings = DeviceSettings{}
	}
	settings.Mode = deviceMode(settings.Mode)
	return settings, true, nil
}

// LoadDevice reads the device settings kept in dir. A missing or malformed file reads as a fresh install with execution off, and an ID
// is created and kept the first time one is missing. A file that is there but cannot be read is an error, so its settings are never
// replaced.
func LoadDevice(dir string) (DeviceSettings, error) {
	settings, _, err := readDevice(dir)
	if err != nil {
		return DeviceSettings{}, fmt.Errorf("This computer's settings for offering it to a remote agent could not be read in %s: %w. "+
			"Check that this account can read the folder.", dir, err)
	}
	if deviceID().MatchString(settings.ID) {
		return settings, nil
	}
	// Two programs that start at once on a fresh install agree on one ID: the second takes the ID the first kept.
	release, err := fsx.Lock(context.Background(), filepath.Join(dir, deviceLock), deviceLockWait)
	if err != nil {
		return DeviceSettings{}, fmt.Errorf("This computer's settings for offering it to a remote agent could not be kept in %s: %w. "+
			"Check that this account can write the folder.", dir, err)
	}
	defer release()
	if settings, _, err = readDevice(dir); err != nil {
		return DeviceSettings{}, fmt.Errorf("This computer's settings for offering it to a remote agent could not be read in %s: %w. "+
			"Check that this account can read the folder.", dir, err)
	}
	if deviceID().MatchString(settings.ID) {
		return settings, nil
	}
	settings.ID = strs.Random(16)
	if err := SaveDevice(dir, settings); err != nil {
		return DeviceSettings{}, err
	}
	return settings, nil
}

// SaveDevice keeps settings in dir, where only this computer's account can read them.
func SaveDevice(dir string, settings DeviceSettings) error {
	settings.Mode = deviceMode(settings.Mode)
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	if err := fsx.Write(filepath.Join(dir, deviceFile), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("This computer's settings for offering it to a remote agent could not be saved in %s: %w. Check that this "+
			"account can write the folder.", dir, err)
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

// Declaration returns the declaration a client sends for the device, with this computer's facts read again, so a shell or a cua-driver
// installed since the last declaration counts. An off device declares just its ID, so a server learns the device was turned off and
// nothing about this computer.
func (d *Device) Declaration() *serverv1.Device {
	if d.Mode() == DeviceOff {
		return &serverv1.Device{DeviceId: d.id, Mode: DeviceOff}
	}
	facts := d.describe()
	if facts.Mode = d.Mode(); facts.Mode == DeviceOff {
		return &serverv1.Device{DeviceId: d.id, Mode: DeviceOff}
	}
	return facts
}

// Declare sends the device's declaration for conn's window.
func (d *Device) Declare(ctx context.Context, conn *connect.Client) error {
	_, err := serverv1connect.NewServerServiceClient(conn).Declare(ctx, &serverv1.DeclareRequest{Device: d.Declaration()})
	return err
}

// SetMode switches between ask, always and off and declares the device again on conn, unless conn is nil. A change forgets every grant
// and withdraws every consent still asked, as a setting change must. Off also stops every command still running and ends Serve.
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

// Serve keeps conn's Serve stream open and answers each request until ctx ends, the device is turned off or the stream fails. Every
// command the stream started that still runs when it returns is stopped, since nothing can read its output any more.
func (d *Device) Serve(ctx context.Context, conn *connect.Client) error {
	ctx, cancel := context.WithCancel(ctx)
	d.mu.Lock()
	d.streams++
	lane := d.streams
	d.mu.Unlock()
	stream, err := devicev1connect.NewDeviceServiceClient(conn).Serve(ctx)
	if err != nil {
		cancel()
		return err
	}
	var work sync.WaitGroup
	defer func() {
		// Stop first: every answer still being worked on ends at once and the stream closes, then nothing writes to it any more.
		cancel()
		d.stopStream(lane)
		work.Wait()
	}()
	// The stream ends with ctx, and turning the device off ends ctx: nothing may run on this computer until it is turned on again. Over
	// HTTP/2 a stream whose request side is still open does not end when its context does, so a Receive waiting for the server would wait
	// on, and the stream is closed here, which ends that Receive at once.
	work.Go(func() {
		defer stream.Close()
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
	// A send reports io.EOF when the call failed before the send finished, and only Receive carries that failure. A stream that ended
	// with ctx ended as asked.
	if err := stream.Send(&devicev1.ServeRequest{Kind: &devicev1.ServeRequest_Open{Open: &devicev1.Open{DeviceId: d.id}}}); err != nil &&
		!errors.Is(err, io.EOF) {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	first, err := stream.Receive()
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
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
		id := ask.GetId()
		askCtx, stop := context.WithCancel(ctx)
		asking.Lock()
		taken := asks[id] != nil
		if !taken {
			asks[id] = stop
		}
		asking.Unlock()
		if taken {
			// The ask being answered under this ID keeps it, so its withdrawal still reaches it.
			stop()
			answer := deviceRefused(devicev1.Refusal_REFUSAL_FAILED, "an ask with this ID is already being answered")
			answer.Id = id
			send(answer)
			continue
		}
		work.Go(func() {
			defer func() {
				asking.Lock()
				delete(asks, id)
				asking.Unlock()
				stop()
			}()
			answer := d.answer(askCtx, lane, ask)
			answer.Id = id
			send(answer)
		})
	}
}

// deviceRefused is a refusal answer.
func deviceRefused(code devicev1.Refusal, message string) *devicev1.Answer {
	return &devicev1.Answer{Result: &devicev1.Answer_Failed{Failed: &devicev1.Failed{Code: code, Message: message}}}
}

// answer answers one ask that came on Serve stream lane.
func (d *Device) answer(ctx context.Context, lane uint64, ask *devicev1.Ask) *devicev1.Answer {
	if ask.GetDeviceId() != d.id {
		return deviceRefused(devicev1.Refusal_REFUSAL_OTHER_DEVICE, "this client offers another computer")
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
			return deviceRefused(devicev1.Refusal_REFUSAL_DENIED, "execution on this computer is turned off")
		}
		return d.exec(ctx, lane, ask, request.Exec)
	case *devicev1.Ask_Cancel:
		return &devicev1.Answer{Result: &devicev1.Answer_Cancel{Cancel: &devicev1.CancelResult{Cancelled: d.cancel(lane, ask,
			request.Cancel.GetExecId())}}}
	case *devicev1.Ask_Release:
		return &devicev1.Answer{Result: &devicev1.Answer_Release{Release: &devicev1.ReleaseResult{Released: d.release(ask,
			request.Release.GetGrant())}}}
	}
	return deviceRefused(devicev1.Refusal_REFUSAL_FAILED, "this client does not know that request")
}

// deviceDenied is an authorization answer that refuses, with reason, which is empty when the user denied it.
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
		if d.consent == nil {
			return deviceDenied("this client cannot ask them")
		}
		asked, stop := context.WithCancel(ctx)
		go func() {
			select {
			case <-changed:
				stop()
			case <-asked.Done():
			}
		}()
		decision = d.consentTo(asked, consentOf(ask, request))
		stop()
	}
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	select {
	case <-changed:
		// The mode changed while the user was asked: the answer was for a setting that is gone.
		if d.mode == DeviceOff {
			return deviceDenied("off")
		}
		return deviceDenied("they changed the setting while they were asked")
	default:
	}
	if decision != DeviceAllowOnce && decision != DeviceAllowSession || ctx.Err() != nil {
		return deviceDenied("")
	}
	id := make([]byte, 24)
	rand.Read(id)
	token := hex.EncodeToString(id)
	life, scope := deviceOnceLife, devicev1.Scope_SCOPE_ONCE
	if decision == DeviceAllowSession {
		life, scope = deviceSessionLife, devicev1.Scope_SCOPE_SESSION
	}
	d.pruneLocked(now)
	d.grants[token] = deviceGrant{profile: ask.GetProfile(), chat: ask.GetSessionId(), until: now.Add(life)}
	result := &devicev1.AuthorizeResult{Grant: token, Scope: scope}
	if scope == devicev1.Scope_SCOPE_SESSION {
		result.ExpiresInSeconds = int64(life / time.Second)
	}
	return &devicev1.Answer{Result: &devicev1.Answer_Authorize{Authorize: result}}
}

// consentTo asks the user about one action, one action at a time: an ask that comes while the user answers another waits its turn, and
// is denied without asking when ctx ends first.
func (d *Device) consentTo(ctx context.Context, consent DeviceConsent) DeviceDecision {
	select {
	case d.asking <- struct{}{}:
		defer func() { <-d.asking }()
	case <-ctx.Done():
		return DeviceDeny
	}
	if ctx.Err() != nil {
		return DeviceDeny
	}
	return d.consent(ctx, consent)
}

// consentOf returns what the user is shown for ask. The server reveals every hidden or control character in it, and a server this client
// cannot trust may not, so each field is revealed here again (revealing revealed text changes nothing), and the one-line fields are
// kept to one line.
func consentOf(ask *devicev1.Ask, request *devicev1.AuthorizeRequest) DeviceConsent {
	consent := DeviceConsent{Hidden: request.GetHidden()}
	shown := func(text string) string {
		revealed := safetext.Reveal(text)
		consent.Hidden = consent.Hidden || revealed != text
		return revealed
	}
	consent.Profile, consent.Session = strs.Line(shown(ask.GetProfile())), strs.Line(shown(ask.GetSessionId()))
	consent.Tool, consent.Summary = strs.Line(shown(request.GetTool())), strs.Line(shown(request.GetSummary()))
	consent.Detail = shown(request.GetDetail())
	return consent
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
	return d.grantedLocked(ask, grant)
}

// grantedLocked is granted for a caller that holds d.mu.
func (d *Device) grantedLocked(ask *devicev1.Ask, grant string) string {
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

// exec runs one script that came on Serve stream lane with this computer's bash, under a grant this client minted.
func (d *Device) exec(ctx context.Context, lane uint64, ask *devicev1.Ask, request *devicev1.ExecRequest) *devicev1.Answer {
	id := request.GetExecId()
	if problem := d.granted(ask, request.GetGrant()); problem != "" {
		return deviceRefused(devicev1.Refusal_REFUSAL_DENIED, problem)
	}
	bash, driver := d.shell()
	switch {
	case bash == "" && runtime.GOOS == "windows":
		return deviceRefused(devicev1.Refusal_REFUSAL_FAILED, "Git for Windows is needed to run commands on this computer. Install it "+
			"from https://git-scm.com/download/win, then try again.")
	case bash == "":
		return deviceRefused(devicev1.Refusal_REFUSAL_FAILED, "Bash is needed to run commands on this computer. Install it, then try "+
			"again.")
	case id == "" || utf8.RuneCountInString(id) > 64:
		return deviceRefused(devicev1.Refusal_REFUSAL_FAILED, "an exec needs an ID of 1-64 characters")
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
	cmd := exec.Command(bash, flag, script)
	cmd.Dir = deviceHome()
	cmd.Env = deviceEnviron(os.Environ(), runtime.GOOS == "windows", driver)
	if stdin := request.Stdin; stdin != nil {
		cmd.Stdin = strings.NewReader(*stdin)
	}
	// The command writes to its own pipe, read here, so its exit is seen even while a job it backgrounded holds the pipe open.
	read, write, err := os.Pipe()
	if err != nil {
		return deviceRefused(devicev1.Refusal_REFUSAL_FAILED, "the command could not start: "+err.Error())
	}
	cmd.Stdout, cmd.Stderr = write, write
	deviceGroup(cmd)
	proc.HideWindow(cmd)
	run := &deviceRun{profile: ask.GetProfile(), chat: ask.GetSessionId(), stop: make(chan struct{})}
	key := runKey{stream: lane, id: id}
	d.mu.Lock()
	// The grant is checked again where the command is recorded: a mode change in between forgets every grant and stops only the
	// commands it finds recorded.
	problem := d.grantedLocked(ask, request.GetGrant())
	if problem == "" && d.running[key] != nil {
		// A reused live ID would orphan the first command from cancel and from off.
		problem = "a command with this exec ID is already running"
	}
	if problem != "" {
		d.mu.Unlock()
		read.Close()
		write.Close()
		return deviceRefused(devicev1.Refusal_REFUSAL_DENIED, problem)
	}
	d.running[key] = run
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.running, key)
		d.mu.Unlock()
	}()
	if err := cmd.Start(); err != nil {
		read.Close()
		write.Close()
		return deviceRefused(devicev1.Refusal_REFUSAL_FAILED, "the command could not start: "+err.Error())
	}
	write.Close()
	out := &outputTail{}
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
		deviceKill(cmd)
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
		output += "\n[the command timed out after " + strs.Count(int(seconds), "second") + "]"
	case deviceCancelled:
		code = deviceCancelled
		output += "\n[the command was cancelled]"
	}
	return &devicev1.Answer{Result: &devicev1.Answer_Exec{Exec: &devicev1.ExecResult{Output: output, ExitCode: int32(code), Truncated: truncated}}}
}

// cancel stops exec id from Serve stream lane and its process tree when the ask's session started it, reporting whether it did.
func (d *Device) cancel(lane uint64, ask *devicev1.Ask, id string) bool {
	d.mu.Lock()
	run := d.running[runKey{stream: lane, id: id}]
	d.mu.Unlock()
	if run == nil || run.profile != ask.GetProfile() || run.chat != ask.GetSessionId() {
		return false
	}
	run.cancel()
	return true
}

// stopStream stops every exec Serve stream lane started.
func (d *Device) stopStream(lane uint64) {
	d.stopWhere(func(key runKey) bool { return key.stream == lane })
}

// stopAll stops every running exec.
func (d *Device) stopAll() {
	d.stopWhere(func(runKey) bool { return true })
}

// stopWhere stops every running exec with a key that matches.
func (d *Device) stopWhere(match func(key runKey) bool) {
	d.mu.Lock()
	var running []*deviceRun
	for key, run := range d.running {
		if match(key) {
			running = append(running, run)
		}
	}
	d.mu.Unlock()
	for _, run := range running {
		run.cancel()
	}
}

// deviceHome is the folder commands start in.
func deviceHome() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}

// deviceWithheld matches the environment variables a command for a remote agent never gets: anything named like a credential,
// icebath's own settings, which carry the connection's own secrets, and a package manager's launch state.
var deviceWithheld = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL|_KEY$|^ICEBATH_|^npm_config_|^npm_package_|^pnpm_config_`)
})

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

// outputTail keeps the last deviceOutputMost bytes written to it until settled, then drops what is written.
type outputTail struct {
	mu      sync.Mutex
	buf     []byte
	cut     bool
	settled bool
}

func (t *outputTail) Write(p []byte) (int, error) {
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
func (t *outputTail) settle() (string, bool) {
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
	return strings.ToValidUTF8(string(bytes.Clone(kept)), string(utf8.RuneError)), cut
}

// drivePath matches a Windows drive path.
var drivePath = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^([A-Za-z]):[\\/]?`) })

// gitBashPath returns a Windows path in the /c/Users form Git Bash takes.
func gitBashPath(path string) string {
	if m := drivePath().FindStringSubmatch(path); m != nil {
		path = "/" + strings.ToLower(m[1]) + "/" + path[len(m[0]):]
	}
	path = strings.ReplaceAll(path, `\`, "/")
	if len(path) > 1 {
		path = strings.TrimSuffix(path, "/")
	}
	return path
}

// describe reads this computer's declaration facts again and keeps the bash its commands run with and the cua-driver they find first.
func (d *Device) describe() *serverv1.Device {
	driver := ""
	if d.driver != nil {
		driver = d.driver()
	}
	facts, bash, found := describeDevice(d.id, d.version, driver)
	d.mu.Lock()
	d.bash, d.found = bash, found
	d.mu.Unlock()
	return facts
}

// shell returns the bash commands run with and the cua-driver they find first, looking for bash again when none was found before, so
// one installed since then runs commands at once.
func (d *Device) shell() (bash, driver string) {
	d.mu.Lock()
	bash, driver = d.bash, d.found
	d.mu.Unlock()
	if bash != "" {
		return bash, driver
	}
	if bash = deviceBash(); bash != "" {
		d.mu.Lock()
		d.bash = bash
		d.mu.Unlock()
	}
	return bash, driver
}

// describeDevice returns this computer's declaration facts, the bash its commands run with and the cua-driver they run: driver when it
// is a file, otherwise the cua-driver on PATH.
func describeDevice(id, version, driver string) (*serverv1.Device, string, string) {
	host := proc.ReadHost()
	facts := &serverv1.Device{DeviceId: id, Arch: host.NativeArch, AppVersion: deviceText(version, 64), OsVersion: deviceOSVersion()}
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
	bash := deviceBash()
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

// deviceBash returns the bash this computer runs commands with, or "": on Windows it is Git Bash, with the one packages.GitBashEnv names
// first, and elsewhere PATH comes first. A bare sh is never taken: the server's scripts use bash's builtins and arrays.
func deviceBash() string {
	onPath := packages.Which("bash", os.Getenv("PATH"))
	candidates := packages.PosixBashCandidates(os.Getenv)
	if runtime.GOOS == "windows" {
		candidates = packages.WindowsBashCandidates(os.Getenv(packages.GitBashEnv), onPath, os.Getenv)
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
