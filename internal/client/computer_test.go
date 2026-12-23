package client

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	devicev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/device/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/device/v1/devicev1connect"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// offeredServer is a server on another machine this computer is offered to: it records every declaration and keeps every Serve stream
// open until the client ends it, refusing the first refuse streams as a server that forgot the declaration does.
type offeredServer struct {
	serverv1connect.UnimplementedServerServiceHandler

	mu sync.Mutex
	// Declarations taken, in order.
	declared []*serverv1.Device
	// Returned by every declaration while set.
	declareErr error
	// Serve streams still to refuse.
	refuse int
	// Signaled on every declaration attempt, taken or not.
	tried chan time.Time
	// Every declaration taken.
	told chan *serverv1.Device
	// Signaled for every Serve stream made ready and for every stream that ended.
	streams, ended chan struct{}
}

func (s *offeredServer) Declare(_ context.Context, request *serverv1.DeclareRequest) (*serverv1.DeclareResponse, error) {
	s.mu.Lock()
	err := s.declareErr
	if err == nil {
		s.declared = append(s.declared, request.GetDevice())
	}
	s.mu.Unlock()
	// The attempt is signaled once its outcome is settled, so changing declareErr after the signal affects only later attempts.
	s.tried <- time.Now()
	if err != nil {
		return nil, err
	}
	s.told <- request.GetDevice()
	return &serverv1.DeclareResponse{}, nil
}

func (s *offeredServer) Serve(_ context.Context, stream devicev1connect.DeviceServiceServeServerStream) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.refuse > 0 {
		s.refuse--
		s.mu.Unlock()
		return connect.NewError(connect.CodeFailedPrecondition, "This window has not declared the device with execution turned on.")
	}
	s.mu.Unlock()
	defer func() { s.ended <- struct{}{} }()
	if err := stream.Send(&devicev1.ServeResponse{Kind: &devicev1.ServeResponse_Ready{Ready: &devicev1.Ready{DeviceId: first.GetOpen().GetDeviceId()}}}); err != nil {
		return err
	}
	s.streams <- struct{}{}
	for {
		if _, err := stream.Receive(); err != nil {
			return nil
		}
	}
}

// offeredConn returns an in-process connection to a fake server on another machine.
func offeredConn() (*connect.Client, *offeredServer) {
	s := &offeredServer{tried: make(chan time.Time, 64), told: make(chan *serverv1.Device, 64), streams: make(chan struct{}, 64),
		ended: make(chan struct{}, 64)}
	services := connect.NewServer()
	serverv1connect.RegisterServerServiceHandler(services, s)
	devicev1connect.RegisterDeviceServiceHandler(services, s)
	return connect.NewClient(connectinprocess.New(services)), s
}

// declaredOn waits for the next declaration s takes and returns it.
func declaredOn(t *testing.T, s *offeredServer) *serverv1.Device {
	t.Helper()
	select {
	case device := <-s.told:
		return device
	case <-time.After(awaited):
		t.Fatalf("no declaration came within %s", awaited)
		return nil
	}
}

// awaitSignal waits for the next signal on signals, or for signals to close. When neither comes within awaited, the test fails and
// reports what never came.
func awaitSignal(t *testing.T, signals <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signals:
	case <-time.After(awaited):
		t.Fatalf("%s never came within %s", what, awaited)
	}
}

// awaitReturn runs wait and waits for it to return. When it has not returned within awaited, the test fails and reports what did not
// end, and wait is left to return on its own.
func awaitReturn(t *testing.T, wait func(), what string) {
	t.Helper()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		wait()
	}()
	select {
	case <-returned:
	case <-time.After(awaited):
		t.Fatalf("%s did not end within %s", what, awaited)
	}
}

// offerOn runs c.Serve on conn until the test ends or the returned function runs.
func offerOn(t *testing.T, c *Computer, conn *connect.Client) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan struct{})
	go func() {
		defer close(served)
		c.Serve(ctx, conn)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-served:
		case <-time.After(awaited):
			t.Errorf("Serve did not end within %s once its context ended", awaited)
		}
	})
	return cancel
}

// offComputer is what an off device with id declares.
func offComputer(id string) *serverv1.Device {
	return &serverv1.Device{DeviceId: id, Mode: DeviceOff}
}

func TestAComputerKeepsItsModeOnThisComputer(t *testing.T) {
	dir := t.TempDir()
	c := NewComputer(dir, "1.0.0", nil, nil)
	if mode := c.DeviceMode(); mode != DeviceOff {
		t.Fatalf("a fresh computer is %q, want off", mode)
	}
	if err := c.SetDeviceMode(DeviceAlways); err != nil {
		t.Fatal(err)
	}
	if settings, err := LoadDevice(dir); err != nil || settings.Mode != DeviceAlways {
		t.Fatalf("kept settings %+v, %v", settings, err)
	}
	if mode := NewComputer(dir, "1.0.0", nil, nil).DeviceMode(); mode != DeviceAlways {
		t.Fatalf("a program started later reads %q, want always", mode)
	}
	for _, bad := range []string{"", "Always", "on"} {
		if err := c.SetDeviceMode(bad); err == nil {
			t.Errorf("mode %q was taken", bad)
		}
	}
	if mode := c.DeviceMode(); mode != DeviceAlways {
		t.Fatalf("a refused mode changed the computer to %q", mode)
	}
}

func TestAComputerFollowsTheModeAnotherProgramKeepsInTheFolder(t *testing.T) {
	dir := t.TempDir()
	c := NewComputer(dir, "1.0.0", nil, nil)
	if err := c.SetDeviceMode(DeviceAlways); err != nil {
		t.Fatal(err)
	}
	if err := NewComputer(dir, "1.0.0", nil, nil).SetDeviceMode(DeviceAsk); err != nil {
		t.Fatal(err)
	}
	if mode := c.DeviceMode(); mode != DeviceAsk {
		t.Fatalf("after another program chose ask, the computer is %q", mode)
	}
	// Settings that are gone, or that name another device, turn the device off.
	if err := os.Remove(filepath.Join(dir, deviceFile)); err != nil {
		t.Fatal(err)
	}
	if mode := c.DeviceMode(); mode != DeviceOff {
		t.Fatalf("with its settings gone, the computer is %q", mode)
	}
	if err := SaveDevice(dir, DeviceSettings{ID: "another-device-id", Mode: DeviceAlways}); err != nil {
		t.Fatal(err)
	}
	if mode := c.DeviceMode(); mode != DeviceOff {
		t.Fatalf("with another device's settings, the computer is %q", mode)
	}
}

func TestAComputerDeclaresServesAndTellsEveryServerOfAModeChange(t *testing.T) {
	dir := t.TempDir()
	c := NewComputer(dir, "1.0.0", nil, nil)
	if err := c.SetDeviceMode(DeviceAlways); err != nil {
		t.Fatal(err)
	}
	settings, err := LoadDevice(dir)
	if err != nil {
		t.Fatal(err)
	}
	first, a := offeredConn()
	second, b := offeredConn()
	offerOn(t, c, first)
	offerOn(t, c, second)
	servers := []*offeredServer{a, b}
	for _, s := range servers {
		if device := declaredOn(t, s); device.GetMode() != DeviceAlways || device.GetDeviceId() != settings.ID || device.GetOs() == "" ||
			device.GetAppVersion() != "1.0.0" {
			t.Fatalf("declared %v", device)
		}
		awaitSignal(t, s.streams, "a Serve stream")
	}
	if err := c.SetDeviceMode(DeviceAsk); err != nil {
		t.Fatal(err)
	}
	for _, s := range servers {
		if device := declaredOn(t, s); device.GetMode() != DeviceAsk {
			t.Fatalf("after ask, declared %v", device)
		}
	}
	// Off withdraws the device from every server and ends every stream.
	if err := c.SetDeviceMode(DeviceOff); err != nil {
		t.Fatal(err)
	}
	for _, s := range servers {
		if device := declaredOn(t, s); !proto.Equal(device, offComputer(settings.ID)) {
			t.Fatalf("after off, declared %v, want only the ID", device)
		}
		awaitSignal(t, s.ended, "the end of a Serve stream")
	}
	// A serve loop that ignored off would open its stream again after offerRetry, and this window lasts twice that.
	select {
	case <-a.streams:
		t.Fatal("a stream was opened on the first server while the computer is off")
	case <-b.streams:
		t.Fatal("a stream was opened on the second server while the computer is off")
	case <-time.After(2 * offerRetry):
	}
	// On again, every server gets the declaration and a stream again.
	if err := c.SetDeviceMode(DeviceAlways); err != nil {
		t.Fatal(err)
	}
	for _, s := range servers {
		if device := declaredOn(t, s); device.GetMode() != DeviceAlways {
			t.Fatalf("after always, declared %v", device)
		}
		awaitSignal(t, s.streams, "a Serve stream after turning on again")
	}
}

func TestGrantsSurviveAReconnect(t *testing.T) {
	c := NewComputer(t.TempDir(), "1.0.0", nil, nil)
	if err := c.SetDeviceMode(DeviceAlways); err != nil {
		t.Fatal(err)
	}
	device, err := c.load()
	if err != nil {
		t.Fatal(err)
	}
	ask := authorizeAsk("default", "s1", &devicev1.AuthorizeRequest{})
	ask.DeviceId = device.id
	grant, _ := mintedGrant(t, device.answer(t.Context(), 1, ask))
	conn, s := offeredConn()
	stop := offerOn(t, c, conn)
	awaitSignal(t, s.streams, "a Serve stream")
	stop()
	awaitSignal(t, s.ended, "the end of a Serve stream")
	again, s := offeredConn()
	offerOn(t, c, again)
	awaitSignal(t, s.streams, "a Serve stream after the reconnect")
	if problem := device.granted(ask, grant); problem != "" {
		t.Fatalf("a grant did not survive a reconnect: %s", problem)
	}
}

func TestAComputerDeclaresAgainWhenTheServerForgotIt(t *testing.T) {
	c := NewComputer(t.TempDir(), "1.0.0", nil, nil)
	if err := c.SetDeviceMode(DeviceAlways); err != nil {
		t.Fatal(err)
	}
	conn, s := offeredConn()
	s.refuse = 1
	offerOn(t, c, conn)
	declaredOn(t, s)
	// The server refuses the first stream, as after a restart, so the computer declares itself again and serves.
	declaredOn(t, s)
	awaitSignal(t, s.streams, "a Serve stream after declaring again")
}

func TestARefusedDeclarationIsTriedAgainAfterAWaitThatDoubles(t *testing.T) {
	c := NewComputer(t.TempDir(), "1.0.0", nil, nil)
	if err := c.SetDeviceMode(DeviceAlways); err != nil {
		t.Fatal(err)
	}
	conn, s := offeredConn()
	s.declareErr = connect.NewError(connect.CodeUnavailable, "The server is starting.")
	offerOn(t, c, conn)
	var tries []time.Time
	for len(tries) < 3 {
		select {
		case at := <-s.tried:
			tries = append(tries, at)
		case <-time.After(awaited):
			t.Fatalf("only %d declarations were tried within %s", len(tries), awaited)
		}
	}
	if first, second := tries[1].Sub(tries[0]), tries[2].Sub(tries[1]); first < offerRetry*9/10 || second < 2*offerRetry*9/10 {
		t.Fatalf("declarations were tried %v and then %v apart, want 1 second and then 2", first, second)
	}
	// A mode change ends the wait: the declaration and the stream reach the server that answers again at once. The wait after the
	// third try is 4*offerRetry and starts once the server took that try, so a stream that came before it ran out came from the change.
	s.mu.Lock()
	s.declareErr = nil
	s.mu.Unlock()
	if err := c.SetDeviceMode(DeviceAsk); err != nil {
		t.Fatal(err)
	}
	if device := declaredOn(t, s); device.GetMode() != DeviceAsk {
		t.Fatalf("declared %v", device)
	}
	awaitSignal(t, s.streams, "a Serve stream")
	if !time.Now().Before(tries[2].Add(4 * offerRetry)) {
		t.Fatalf("the stream opened %v after the third try, when the wait after it had run out on its own", time.Since(tries[2]))
	}
}

func TestAnOfferPauseDoublesUpToTheMostAndAModeChangeEndsIt(t *testing.T) {
	// paused returns what offerPause returns, and fails the test when the pause has not returned within awaited.
	paused := func(ctx context.Context, changed <-chan struct{}, wait time.Duration) time.Duration {
		t.Helper()
		next := make(chan time.Duration, 1)
		go func() { next <- offerPause(ctx, changed, wait) }()
		select {
		case got := <-next:
			return got
		case <-time.After(awaited):
			t.Fatalf("a pause %v long did not return within %s", wait, awaited)
			return 0
		}
	}
	// A pause with an ended context returns at once with the next wait, doubled up to offerRetryMost. An hour-long pause shows it never
	// waits out its timer.
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for _, wait := range []time.Duration{time.Second, 2 * time.Second, 40 * time.Second, time.Minute, time.Hour} {
		if next, want := paused(ended, nil, wait), min(2*wait, offerRetryMost); next != want {
			t.Errorf("the wait after a pause %v long with an ended context is %v, want %v", wait, next, want)
		}
	}
	// A mode change ends a pause at once, and the wait starts over from offerRetry.
	changed := make(chan struct{})
	close(changed)
	if next := paused(t.Context(), changed, time.Hour); next != offerRetry {
		t.Fatalf("the wait after a mode change ended a pause is %v, want %v", next, offerRetry)
	}
}

func TestASecondServeOnOneConnectionWaitsForTheFirst(t *testing.T) {
	c := NewComputer(t.TempDir(), "1.0.0", nil, nil)
	if err := c.SetDeviceMode(DeviceAlways); err != nil {
		t.Fatal(err)
	}
	conn, s := offeredConn()
	stopFirst := offerOn(t, c, conn)
	awaitSignal(t, s.streams, "the first Serve stream")
	offerOn(t, c, conn)
	// The second Serve joins the connection's offer right before it waits for its turn. The join is not signaled, so the offer is looked
	// at until two Serve calls hold it.
	for deadline := time.Now().Add(awaited); ; time.Sleep(10 * time.Millisecond) {
		c.mu.Lock()
		users := 0
		if o := c.offers[conn]; o != nil {
			users = o.users
		}
		c.mu.Unlock()
		if users == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d Serve calls hold the connection's offer after %s, want 2", users, awaited)
		}
	}
	select {
	case <-s.streams:
		t.Fatal("a second stream was opened on the connection while the first serves")
	case <-time.After(time.Second):
	}
	// The second stream opens once the first Serve returned. The server's handler of the first stream ends on its own time after the
	// client closed it, so the two handlers may overlap for a moment, which the real server takes: a stream removes only itself.
	stopFirst()
	awaitSignal(t, s.ended, "the end of the first Serve stream")
	awaitSignal(t, s.streams, "the second Serve stream")
	s.mu.Lock()
	declared := len(s.declared)
	s.mu.Unlock()
	if declared != 1 {
		t.Fatalf("%d declarations sent, want 1", declared)
	}
}

func TestDeclareSendsTheDeclarationAgainAtOnce(t *testing.T) {
	c := NewComputer(t.TempDir(), "1.0.0", nil, nil)
	if err := c.SetDeviceMode(DeviceAlways); err != nil {
		t.Fatal(err)
	}
	conn, s := offeredConn()
	offerOn(t, c, conn)
	declaredOn(t, s)
	awaitSignal(t, s.streams, "a Serve stream")
	if err := c.Declare(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	if device := declaredOn(t, s); device.GetMode() != DeviceAlways {
		t.Fatalf("declared again %v", device)
	}
	// On a connection nothing serves, the declaration is sent once, and a later mode change goes only where the computer is served.
	other, o := offeredConn()
	if err := c.Declare(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	declaredOn(t, o)
	// A mode change declares only on the offered connections and waits for each before SetDeviceMode returns. The server takes a
	// declaration before it answers, so a declaration from the change is there once SetDeviceMode returned.
	if err := c.SetDeviceMode(DeviceAsk); err != nil {
		t.Fatal(err)
	}
	select {
	case device := <-o.told:
		t.Fatalf("a connection nothing serves was declared %v", device)
	default:
	}
	declaredOn(t, s)
}

func TestAnOfferedComputerFollowsAnotherProgramTurningItOff(t *testing.T) {
	dir := t.TempDir()
	c := NewComputer(dir, "1.0.0", nil, nil)
	if err := c.SetDeviceMode(DeviceAlways); err != nil {
		t.Fatal(err)
	}
	conn, s := offeredConn()
	offerOn(t, c, conn)
	declaredOn(t, s)
	awaitSignal(t, s.streams, "a Serve stream")
	// Another program on this computer turns execution off in the same folder.
	settings, err := LoadDevice(dir)
	if err != nil {
		t.Fatal(err)
	}
	settings.Mode = DeviceOff
	if err := SaveDevice(dir, settings); err != nil {
		t.Fatal(err)
	}
	if device := declaredOn(t, s); !proto.Equal(device, offComputer(settings.ID)) {
		t.Fatalf("after another program turned it off, declared %v", device)
	}
	awaitSignal(t, s.ended, "the end of the Serve stream")
	if mode := c.DeviceMode(); mode != DeviceOff {
		t.Fatalf("the computer is %q", mode)
	}
}

func TestAComputerWhoseSettingsCannotBeReadIsOfferedToNobody(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, deviceFile), 0o700); err != nil {
		t.Fatal(err)
	}
	c := NewComputer(dir, "1.0.0", nil, nil)
	if mode := c.DeviceMode(); mode != DeviceOff {
		t.Fatalf("a computer with unreadable settings is %q", mode)
	}
	if err := c.SetDeviceMode(DeviceAlways); err == nil {
		t.Fatal("a computer with unreadable settings took a mode")
	}
	conn, s := offeredConn()
	if err := c.Declare(t.Context(), conn); err == nil {
		t.Fatal("a computer with unreadable settings declared itself")
	}
	served := make(chan struct{})
	go func() {
		c.Serve(t.Context(), conn)
		close(served)
	}()
	awaitSignal(t, served, "the end of Serve")
	select {
	case device := <-s.told:
		t.Fatalf("declared %v", device)
	default:
	}
}
