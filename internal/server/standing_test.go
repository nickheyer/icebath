package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// standingStub implements Registrant, Guarded, and Readable for testing the guarded interceptor.
type standingStub struct {
	guards map[string]string
	reads  []string
}

func (standingStub) Mount(*connect.Server) {}

func (s standingStub) Guards() map[string]string { return s.guards }

func (s standingStub) Reads() []string { return s.reads }

// noopStream is a minimal connect.ServerStream for direct interceptor invocations.
type noopStream struct{}

func (noopStream) Receive(any) error  { return nil }
func (noopStream) SendHeaders() error { return nil }
func (noopStream) Send(any) error     { return nil }

// startChildSleep starts a short-lived child process that stays alive until t.Cleanup kills it.
func startChildSleep(t *testing.T) int {
	t.Helper()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", "ping -n 30 127.0.0.1 >nul")
	} else {
		cmd = exec.Command("/bin/sh", "-c", "sleep 30")
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

// Verify judged classifies this process as Seated, missing PIDs and descendants as Agent,
// Spawn-reported PIDs as Agent, and unverified peers (empty Subject) as zero.
func TestJudgedClassifiesPeers(t *testing.T) {
	s, _ := serving(t)

	self := s.judged(Peer{Subject: "uid:1000", PID: os.Getpid()})
	if self.Agent || !self.Seated {
		t.Errorf("judged(self) = %+v, want Agent=false Seated=true", self)
	}

	unknownPID := s.judged(Peer{Subject: "uid:1000", PID: 0})
	if !unknownPID.Agent || unknownPID.Seated {
		t.Errorf("judged(pid 0) = %+v, want Agent=true Seated=false", unknownPID)
	}

	unverified := s.judged(Peer{PID: os.Getpid()})
	if unverified.Agent || unverified.Seated {
		t.Errorf("judged(empty subject) = %+v, want Agent=false Seated=false", unverified)
	}

	childPID := startChildSleep(t)
	child := s.judged(Peer{Subject: "uid:1000", PID: childPID})
	if !child.Agent || child.Seated {
		t.Errorf("judged(child=%d) = %+v, want Agent=true Seated=false", childPID, child)
	}

	s.Spawns(func(pid int) bool { return pid == 4242 })
	spawned := s.judged(Peer{Subject: "uid:1000", PID: 4242})
	if !spawned.Agent || spawned.Seated {
		t.Errorf("judged(spawned=4242) = %+v, want Agent=true Seated=false", spawned)
	}
}

// Verify Tickets.Mint and Server.ticket restrict agent peers to read-only interactive grants
// and reject other purposes or named login subjects.
func TestAgentTicketsAreReadOnlyInteractiveOnly(t *testing.T) {
	s, _ := serving(t)
	tickets, err := NewTickets(s.Instance(), func(profile string) bool { return profile == "default" })
	if err != nil {
		t.Fatal(err)
	}
	s.tickets.Store(tickets)

	agentPeer := Peer{Subject: "uid:1000", PID: 99, Agent: true}
	text, err := tickets.Mint("default", "uid:1000", PurposeInteractive, ScopeProfile, false, agentPeer)
	if err != nil {
		t.Fatalf("Mint(interactive, agent) error = %v", err)
	}
	grant, err := tickets.Spend(text, "default")
	if err != nil {
		t.Fatalf("Spend error = %v", err)
	}
	if !grant.Agent || grant.Seated || !slices.Equal(grant.Capabilities, []string{CanRead}) {
		t.Fatalf("agent grant = %+v, want Agent=true Seated=false Capabilities=[session:read]", grant)
	}

	for _, purpose := range []string{PurposeNativeHTTP, PurposeProfileCreate, PurposeProfileRegistry} {
		if _, err := tickets.Mint("default", "uid:1000", purpose, ScopeProfile, false, agentPeer); !errors.Is(err, ErrTicketBinding) {
			t.Errorf("Mint(%s, agent) = %v, want ErrTicketBinding", purpose, err)
		}
	}

	askLine := func(ask TicketAsk) ControlResponse {
		t.Helper()
		params, err := json.Marshal(ask)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(ControlRequest{Protocol: ControlProtocol, Verb: VerbTicket, Params: params})
		if err != nil {
			t.Fatal(err)
		}
		reply, _ := s.answer(raw, agentPeer)
		var resp ControlResponse
		if err := json.Unmarshal(reply, &resp); err != nil {
			t.Fatalf("invalid control response %q: %v", reply, err)
		}
		return resp
	}

	named := askLine(TicketAsk{
		Profile:  "default",
		Instance: s.Instance(),
		Purpose:  PurposeInteractive,
		Subject:  LoginSubjectPrefix + `["github","https://github.com","alice"]`,
	})
	if named.OK || named.Error != agentTicket {
		t.Errorf("ticket with named login subject for agent = %+v, want error %q", named, agentTicket)
	}

	otherPurpose := askLine(TicketAsk{
		Profile:  "default",
		Instance: s.Instance(),
		Purpose:  PurposeNativeHTTP,
	})
	if otherPurpose.OK || otherPurpose.Error != agentTicket {
		t.Errorf("ticket with non-interactive purpose for agent = %+v, want error %q", otherPurpose, agentTicket)
	}

	okResp := askLine(TicketAsk{
		Profile:  "default",
		Instance: s.Instance(),
		Purpose:  PurposeInteractive,
	})
	if !okResp.OK {
		t.Errorf("interactive ticket for agent failed: %+v", okResp)
	}
}

// Verify the guarded interceptor enforces Readable allow-lists for agent grants and standing rules
// for seated and unseated non-agent grants.
func TestGuardedInterceptorStandingRules(t *testing.T) {
	s, _ := serving(t)
	const (
		procRead        = "/icebath.test.v1.TestService/Read"
		procWrite       = "/icebath.test.v1.TestService/Write"
		procLower       = "/icebath.test.v1.TestService/Lower"
		procApprove     = "/icebath.test.v1.TestService/Approve"
		procReadGuarded = "/icebath.test.v1.TestService/ReadGuarded"
	)
	s.Register(standingStub{
		reads: []string{procRead, procReadGuarded},
		guards: map[string]string{
			procLower:       CanLower,
			procApprove:     CanApprove,
			procReadGuarded: CanLower,
		},
	})
	interceptor := s.guarded(s.guards(), s.reads())

	call := func(grant Grant, procPath string) (ran bool, err error) {
		ctx := context.WithValue(context.Background(), grantKey{}, grant)
		fn := interceptor(func(context.Context, connect.Spec, connect.ServerStream) error {
			ran = true
			return nil
		})
		err = fn(ctx, connect.Spec{Procedure: procPath}, noopStream{})
		return ran, err
	}

	agentGrant := Grant{Profile: "default", Scope: ScopeHost, Purpose: PurposeInteractive, Capabilities: []string{CanRead}, Agent: true}
	fullCaps := slices.Sorted(slices.Values(purposeCapabilities()[PurposeInteractive]))
	seatedGrant := Grant{Profile: "default", Scope: ScopeHost, Purpose: PurposeInteractive, Capabilities: fullCaps, Seated: true}
	unseatedGrant := Grant{Profile: "default", Scope: ScopeHost, Purpose: PurposeInteractive, Capabilities: fullCaps, Seated: false}

	if ran, err := call(agentGrant, procWrite); ran || connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "TestService.Write") {
		t.Errorf("agent + non-readable = (ran=%v, err=%v), want PermissionDenied naming TestService.Write", ran, err)
	}
	if ran, err := call(agentGrant, procRead); !ran || err != nil {
		t.Errorf("agent + readable = (ran=%v, err=%v), want allowed", ran, err)
	}
	if ran, err := call(agentGrant, procReadGuarded); ran || connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("agent + readable-and-guarded = (ran=%v, err=%v), want PermissionDenied", ran, err)
	}
	if ran, err := call(seatedGrant, procLower); !ran || err != nil {
		t.Errorf("seated + CanLower = (ran=%v, err=%v), want allowed", ran, err)
	}
	if ran, err := call(unseatedGrant, procLower); ran || connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(strings.ToLower(err.Error()), "no client that answers server requests is connected") {
		t.Errorf("unseated without window + CanLower = (ran=%v, err=%v), want PermissionDenied saying no client that answers server requests is connected", ran, err)
	}
	if ran, err := call(unseatedGrant, procApprove); ran || connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "Answer from a client that answers server requests.") {
		t.Errorf("unseated without window + CanApprove = (ran=%v, err=%v), want PermissionDenied with 'Answer from a client that answers server requests.'", ran, err)
	}
}

// Verify an unseated grant calling a CanLower procedure blocks for /confirm when a window is attached,
// publishes the code via Notices, rejects wrong profile/code, and resumes or refuses based on Confirm.
func TestConfirmFlowWithAttachedWindow(t *testing.T) {
	s, _ := serving(t)
	const procLower = "/icebath.test.v1.TestService/Lower"
	s.Register(standingStub{guards: map[string]string{procLower: CanLower}})
	interceptor := s.guarded(s.guards(), s.reads())

	const winID = "aaaaaaaaaaaaaaaa"
	leave := s.Windows.Attend(winID, false)
	defer leave()
	yes := true
	winCtx := context.WithValue(context.Background(), windowIDKey{}, winID)
	if _, err := s.Declare(winCtx, Declaration{ServerRequests: &yes}); err != nil {
		t.Fatal(err)
	}

	fullCaps := slices.Sorted(slices.Values(purposeCapabilities()[PurposeInteractive]))
	unseatedGrant := Grant{Profile: "default", Scope: ScopeHost, Purpose: PurposeInteractive, Capabilities: fullCaps, PID: os.Getpid()}

	startBlocked := func() (done chan error, ran *bool) {
		done = make(chan error, 1)
		called := false
		go func() {
			ctx := context.WithValue(context.Background(), grantKey{}, unseatedGrant)
			fn := interceptor(func(context.Context, connect.Spec, connect.ServerStream) error {
				called = true
				return nil
			})
			done <- fn(ctx, connect.Spec{Procedure: procLower}, noopStream{})
		}()
		return done, &called
	}

	waitCode := func() string {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if list := s.Confirming("default"); len(list) > 0 {
				code, _, _ := strings.Cut(list[0], " ")
				return code
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("timed out waiting for Confirming entry")
		return ""
	}

	// Allow path.
	done, ran := startBlocked()
	code := waitCode()
	notices := s.Notices.Read("default", "win-1")
	if !slices.ContainsFunc(notices, func(n string) bool { return strings.Contains(n, code) }) {
		t.Fatalf("Notices.Read = %q, want notice containing code %s", notices, code)
	}
	if _, ok := s.Confirm("other", code, true); ok {
		t.Fatal("Confirm succeeded for wrong profile")
	}
	if _, ok := s.Confirm("default", "ZZZZZZ", true); ok {
		t.Fatal("Confirm succeeded for wrong code")
	}
	asked, ok := s.Confirm("default", code, true)
	if !ok || !strings.Contains(asked, "TestService.Lower") {
		t.Fatalf("Confirm(allow) = (%q, %v), want procedure name and true", asked, ok)
	}
	if err := <-done; err != nil || !*ran {
		t.Fatalf("blocked call after allow = (err=%v, ran=%v), want (nil, true)", err, *ran)
	}

	// Refuse path.
	done2, ran2 := startBlocked()
	code2 := waitCode()
	if asked, ok := s.Confirm("default", code2, false); !ok || !strings.Contains(asked, "TestService.Lower") {
		t.Fatalf("Confirm(refuse) = (%q, %v), want procedure name and true", asked, ok)
	}
	if err := <-done2; connect.CodeOf(err) != connect.CodePermissionDenied || *ran2 {
		t.Fatalf("blocked call after refuse = (err=%v, ran=%v), want (PermissionDenied, false)", err, *ran2)
	}
}

// Verify Held, Yolo, and Declare enforce standing restrictions for unseated and agent grants.
func TestHeldYoloAndDeclareStanding(t *testing.T) {
	s, _ := serving(t)
	base := context.WithValue(context.Background(), sharingKey{}, s)

	// Held: no grant -> "".
	if got := Held(base); got != "" {
		t.Errorf("Held(no grant) = %q, want empty", got)
	}
	// Held: seated grant -> "".
	seatedCtx := context.WithValue(base, grantKey{}, Grant{Seated: true})
	if got := Held(seatedCtx); got != "" {
		t.Errorf("Held(seated) = %q, want empty", got)
	}
	// Held: unseated grant without a live answering window -> unprovenGuard.
	unseatedCtx := context.WithValue(base, grantKey{}, Grant{Seated: false})
	if got := Held(unseatedCtx); got != unprovenGuard {
		t.Errorf("Held(unseated, no window) = %q, want unprovenGuard", got)
	}
	// Held: unseated grant with live answering window -> "".
	const winID = "bbbbbbbbbbbbbbbb"
	leave := s.Windows.Attend(winID, false)
	defer leave()
	yes := true
	winCtx := context.WithValue(unseatedCtx, windowIDKey{}, winID)
	if _, err := s.Declare(winCtx, Declaration{ServerRequests: &yes}); err != nil {
		t.Fatal(err)
	}
	if got := Held(winCtx); got != "" {
		t.Errorf("Held(unseated, live answering window) = %q, want empty", got)
	}

	// Held: unseated grant with live window declaring explicit handled_requests -> "".
	const explicitWin = "dddddddddddddddd"
	leaveExplicit := s.Windows.Attend(explicitWin, false)
	defer leaveExplicit()
	explicitCtx := context.WithValue(unseatedCtx, windowIDKey{}, explicitWin)
	if _, err := s.Declare(explicitCtx, Declaration{HandledRequests: []string{RequestApproval}}); err != nil {
		t.Fatal(err)
	}
	if got := Held(explicitCtx); got != "" {
		t.Errorf("Held(unseated, explicit handled window) = %q, want empty", got)
	}

	// Yolo is false under an agent grant even with yoloKey set, and true for non-agent grants.
	yoloBase := context.WithValue(context.Background(), yoloKey{}, true)
	if !Yolo(context.WithValue(yoloBase, grantKey{}, Grant{Seated: true})) {
		t.Error("Yolo(non-agent with header) = false, want true")
	}
	if Yolo(context.WithValue(yoloBase, grantKey{}, Grant{Agent: true})) {
		t.Error("Yolo(agent with header) = true, want false")
	}

	// Declare under an agent grant strips ServerRequests, HandledRequests, ClientFeatures, Device, and DesktopLocal.
	const agentWin = "cccccccccccccccc"
	leaveAgent := s.Windows.Attend(agentWin, false)
	defer leaveAgent()
	agentCtx := context.WithValue(context.WithValue(base, windowIDKey{}, agentWin), grantKey{},
		Grant{Subject: "uid:1000", Purpose: PurposeInteractive, Scope: ScopeHost, Agent: true})
	agentDevice := Device{ID: "agent-device-1", Mode: "ask", OS: "linux", Hostname: "box"}
	declared, err := s.Declare(agentCtx, Declaration{
		ServerRequests:  &yes,
		HandledRequests: []string{RequestApproval},
		ClientFeatures:  []string{"x"},
		DesktopLocal:    &yes,
		Device:          &agentDevice,
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.Windows.Answers(agentWin) {
		t.Error("Declare under agent grant recorded Answers=true")
	}
	if s.Windows.DeclaredRequests(agentWin) {
		t.Error("Declare under agent grant recorded DeclaredRequests=true")
	}
	if s.Windows.AnswersKind(agentWin, RequestApproval) {
		t.Error("Declare under agent grant recorded AnswersKind(approval)=true")
	}
	if got := s.Windows.HandledRequests(agentWin); len(got) != 0 {
		t.Errorf("Declare under agent grant recorded HandledRequests = %v, want empty", got)
	}
	if got := s.Windows.ClientFeatures(agentWin); len(got) != 0 || s.Windows.HasFeature(agentWin, "x") {
		t.Errorf("Declare under agent grant recorded ClientFeatures = %v, want empty", got)
	}
	if s.Windows.DesktopLocal(agentWin) || declared.DesktopLocal {
		t.Error("Declare under agent grant recorded DesktopLocal=true")
	}
	if _, hasDevice := s.Windows.Device(agentWin); hasDevice {
		t.Error("Declare under agent grant recorded Device")
	}
	if len(declared.NegotiatedRequests) != 0 {
		t.Errorf("Declare under agent grant returned NegotiatedRequests = %v, want empty", declared.NegotiatedRequests)
	}
	if got := Held(agentCtx); got != unprovenGuard {
		t.Errorf("Held(agent after Declare) = %q, want unprovenGuard", got)
	}
}

type desktopRecorder struct {
	connected []string
}

func (*desktopRecorder) Mount(*connect.Server) {}

func (d *desktopRecorder) DesktopConnected(_ context.Context, window string) {
	d.connected = append(d.connected, window)
}

func TestDeclareDesktopLocalRequiresHere(t *testing.T) {
	s, _ := serving(t)
	recorder := &desktopRecorder{}
	s.Register(recorder)
	yes := true

	cases := []struct {
		name      string
		win       string
		ctx       context.Context
		wantLocal bool
	}{
		{
			name: "local interactive host-scope ticket",
			win:  "1000000000000001",
			ctx: context.WithValue(context.Background(), grantKey{}, Grant{
				Subject: "uid:1000",
				Purpose: PurposeInteractive,
				Scope:   ScopeHost,
			}),
			wantLocal: true,
		},
		{
			name: "web login host-scope ticket",
			win:  "1000000000000002",
			ctx: context.WithValue(context.Background(), grantKey{}, Grant{
				Subject: LoginSubjectPrefix + `["github","https://github.com","alice"]`,
				Purpose: PurposeInteractive,
				Scope:   ScopeHost,
			}),
			wantLocal: false,
		},
		{
			name: "profile-scoped interactive ticket",
			win:  "1000000000000003",
			ctx: context.WithValue(context.Background(), grantKey{}, Grant{
				Subject: "uid:1000",
				Purpose: PurposeInteractive,
				Scope:   ScopeProfile,
				Profile: "default",
			}),
			wantLocal: false,
		},
		{
			name: "non-interactive host-scope ticket",
			win:  "1000000000000004",
			ctx: context.WithValue(context.Background(), grantKey{}, Grant{
				Subject: "uid:1000",
				Purpose: PurposeNativeHTTP,
				Scope:   ScopeHost,
			}),
			wantLocal: false,
		},
		{
			name: "agent host-scope ticket",
			win:  "1000000000000005",
			ctx: context.WithValue(context.Background(), grantKey{}, Grant{
				Subject: "uid:1000",
				Purpose: PurposeInteractive,
				Scope:   ScopeHost,
				Agent:   true,
			}),
			wantLocal: false,
		},
		{
			name:      "password connection without grant",
			win:       "1000000000000006",
			ctx:       context.Background(),
			wantLocal: false,
		},
		{
			name:      "in-process window",
			win:       "1000000000000007",
			ctx:       context.WithValue(context.Background(), ownKey{}, true),
			wantLocal: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(recorder.connected)
			ctx := context.WithValue(tc.ctx, windowIDKey{}, tc.win)
			declared, err := s.Declare(ctx, Declaration{DesktopLocal: &yes})
			if err != nil {
				t.Fatalf("Declare error = %v", err)
			}
			if got := s.Windows.DesktopLocal(tc.win); got != tc.wantLocal {
				t.Errorf("Windows.DesktopLocal() = %v, want %v", got, tc.wantLocal)
			}
			if declared.DesktopLocal != tc.wantLocal {
				t.Errorf("Declared.DesktopLocal = %v, want %v", declared.DesktopLocal, tc.wantLocal)
			}
			wantAdded := 0
			if tc.wantLocal {
				wantAdded = 1
			}
			if gotAdded := len(recorder.connected) - before; gotAdded != wantAdded {
				t.Errorf("DesktopConnected calls = %d, want %d", gotAdded, wantAdded)
			}
			if tc.wantLocal {
				// Repeating DesktopLocal=true does not fire DesktopConnected again.
				if _, err := s.Declare(ctx, Declaration{DesktopLocal: &yes}); err != nil {
					t.Fatalf("repeat Declare error = %v", err)
				}
				if gotAdded := len(recorder.connected) - before; gotAdded != 1 {
					t.Errorf("DesktopConnected calls after repeat = %d, want 1", gotAdded)
				}
			}
		})
	}
}

// Verify agentConnection allows verified requests from this process and non-loopback peers,
// and fails closed when a loopback socket's owner cannot be determined.
func TestAgentConnection(t *testing.T) {
	s, cfg := serving(t)
	s.Register(telling{})

	var observedAgent int
	baseHandler := s.handler("test-password")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			observedAgent = s.agentConnection(r)
			baseHandler.ServeHTTP(w, r)
		}),
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context { return linked(ctx) },
	}
	go srv.Serve(ln)
	defer srv.Close()

	key := cfg.Getenv(serverconfig.APIKeyVariable)
	req, err := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/v1/thing", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if proc.LineageKnown() {
		if observedAgent != 0 || resp.StatusCode != http.StatusOK || string(body) != "for default" {
			t.Errorf("self loopback request: agent=%d status=%d body=%q, want agent=0 200 'for default'", observedAgent, resp.StatusCode, body)
		}
	}

	// Non-loopback RemoteAddr always yields 0.
	remoteReq, _ := http.NewRequest(http.MethodGet, "http://192.0.2.10/v1/thing", nil)
	remoteReq.RemoteAddr = "192.0.2.1:54321"
	remoteReq = remoteReq.WithContext(context.WithValue(linked(remoteReq.Context()), http.LocalAddrContextKey, ln.Addr()))
	if got := s.agentConnection(remoteReq); got != 0 {
		t.Errorf("agentConnection(non-loopback) = %d, want 0", got)
	}

	// A loopback connection missing from OS socket tables (!known) fails closed (non-zero).
	unverifiableReq, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/v1/thing", nil)
	unverifiableReq.RemoteAddr = "127.0.0.1:1"
	unverifiableReq = unverifiableReq.WithContext(context.WithValue(linked(unverifiableReq.Context()), http.LocalAddrContextKey,
		&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2}))
	if got := s.agentConnection(unverifiableReq); got == 0 {
		t.Errorf("agentConnection(unverifiable loopback) = 0, want non-zero fail-closed")
	}
	if g := agentGrant(s.Instance(), -1); !g.Agent || g.PID != 0 {
		t.Errorf("agentGrant(-1) = %+v, want Agent=true PID=0", g)
	}
}

// TestAgentConnectionChecksEveryAddressOfThisComputer verifies that a request from an interface address is checked like loopback.
func TestAgentConnectionChecksEveryAddressOfThisComputer(t *testing.T) {
	s, cfg := serving(t)
	s.Register(telling{})
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	// An IPv4 address is taken first, since a new IPv6 address may not be ready to bind yet.
	var own netip.Addr
	for _, address := range addresses {
		prefix, err := netip.ParsePrefix(address.String())
		if addr := prefix.Addr().Unmap(); err == nil && !addr.IsLoopback() && !addr.IsLinkLocalUnicast() && addr.Zone() == "" &&
			(!own.IsValid() || addr.Is4() && !own.Is4()) {
			own = addr
		}
	}
	if !own.IsValid() {
		t.Skip("this computer has no network address but loopback")
	}
	// No socket holds the ports this request names, so its owner cannot be found, and a request from this computer fails closed.
	unverifiable, _ := http.NewRequest(http.MethodGet, "http://"+netip.AddrPortFrom(own, 2).String()+"/v1/thing", nil)
	unverifiable.RemoteAddr = netip.AddrPortFrom(own, 1).String()
	unverifiable = unverifiable.WithContext(context.WithValue(linked(unverifiable.Context()), http.LocalAddrContextKey,
		net.TCPAddrFromAddrPort(netip.AddrPortFrom(own, 2))))
	if got := s.agentConnection(unverifiable); got == 0 {
		t.Errorf("agentConnection(unverifiable request from %s) = 0, want non-zero fail-closed", own)
	}
	// A request this process sends to that address is its own, so no agent process owns its socket and the API key serves it.
	ln, err := net.Listen("tcp", netip.AddrPortFrom(own, 0).String())
	if err != nil {
		t.Fatal(err)
	}
	var observed int
	handler := s.handler("test-password")
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			observed = s.agentConnection(r)
			handler.ServeHTTP(w, r)
		}),
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context { return linked(ctx) },
	}
	go srv.Serve(ln)
	defer srv.Close()
	request, err := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/v1/thing", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+cfg.Getenv(serverconfig.APIKeyVariable))
	// The request goes straight to this computer, never through a proxy the environment names.
	response, err := (&http.Client{Transport: &http.Transport{}}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if proc.LineageKnown() && (observed != 0 || response.StatusCode != http.StatusOK || string(body) != "for default") {
		t.Errorf("own request over %s: agent=%d status=%d body=%q, want agent=0 200 'for default'", own, observed, response.StatusCode,
			body)
	}
}

// TestAHelperTicketCarriesTheStandingOfTheClientThatAsked verifies that a helper ticket carries its client's standing alone.
func TestAHelperTicketCarriesTheStandingOfTheClientThatAsked(t *testing.T) {
	s, _ := serving(t)
	asking := func(grant Grant) context.Context { return context.WithValue(context.Background(), grantKey{}, grant) }
	if _, err := s.Mint(asking(Grant{Subject: "uid:1000"}), "default", PurposeInteractive, ScopeHost); !errors.Is(err, ErrTicketDisabled) {
		t.Fatalf("Mint while the server mints no tickets = %v, want ErrTicketDisabled", err)
	}
	tickets, err := NewTickets(s.Instance(), func(profile string) bool { return profile == "default" })
	if err != nil {
		t.Fatal(err)
	}
	s.tickets.Store(tickets)
	if _, err := s.Mint(context.Background(), "default", PurposeInteractive, ScopeHost); !errors.Is(err, ErrTicketBinding) {
		t.Fatalf("Mint for a request no ticket authenticated = %v, want ErrTicketBinding", err)
	}
	full := slices.Sorted(slices.Values(purposeCapabilities()[PurposeInteractive]))
	login := LoginSubjectPrefix + `["github","https://github.com","alice"]`
	for _, c := range []struct {
		name           string
		asker          Grant
		purpose, scope string
		want           Grant
	}{
		{"an unproven daemon", Grant{Subject: "uid:1000", PID: 4242, Purpose: PurposeInteractive, Scope: ScopeHost, Capabilities: full},
			PurposeInteractive, ScopeHost,
			Grant{Subject: "uid:1000", PID: 4242, Purpose: PurposeInteractive, Scope: ScopeHost, Capabilities: full}},
		{"a program at a terminal", Grant{Subject: "uid:1000", PID: 77, Purpose: PurposeInteractive, Scope: ScopeHost, Seated: true},
			PurposeNativeHTTP, ScopeProfile,
			Grant{Subject: "uid:1000", PID: 77, Purpose: PurposeNativeHTTP, Scope: ScopeProfile, Capabilities: []string{"http:owner"},
				Seated: true}},
		{"a front end for a signed-in person", Grant{Subject: login, PID: 88, Purpose: PurposeInteractive, Scope: ScopeHost},
			PurposeInteractive, ScopeHost,
			Grant{Subject: login, PID: 88, Purpose: PurposeInteractive, Scope: ScopeHost, Capabilities: full}},
		{"an agent process", Grant{Subject: "uid:1000", PID: 99, Purpose: PurposeInteractive, Scope: ScopeHost, Agent: true, Seated: true},
			PurposeInteractive, ScopeHost,
			Grant{Subject: "uid:1000", PID: 99, Purpose: PurposeInteractive, Scope: ScopeHost, Capabilities: []string{CanRead}, Agent: true}},
	} {
		answer, err := s.Mint(asking(c.asker), "default", c.purpose, c.scope)
		if err != nil || answer.Instance != s.Instance() || answer.Profile != "default" || answer.Expires != int(TicketLife/time.Second) ||
			answer.Protocol != ControlProtocol {
			t.Errorf("Mint for %s = (%+v, %v), want a ticket of this server for default", c.name, answer, err)
			continue
		}
		got, err := tickets.Spend(answer.Ticket, "default")
		if err != nil || got.Subject != c.want.Subject || got.PID != c.want.PID || got.Purpose != c.want.Purpose ||
			got.Scope != c.want.Scope || !slices.Equal(got.Capabilities, c.want.Capabilities) || got.Agent != c.want.Agent ||
			got.Seated != c.want.Seated {
			t.Errorf("the helper ticket of %s = (%+v, %v), want %+v", c.name, got, err, c.want)
		}
	}
	agent := asking(Grant{Subject: "uid:1000", PID: 99, Purpose: PurposeInteractive, Scope: ScopeHost, Agent: true})
	if _, err := s.Mint(agent, "default", PurposeNativeHTTP, ScopeProfile); !errors.Is(err, ErrTicketBinding) {
		t.Errorf("Mint of a native-http ticket for an agent process = %v, want ErrTicketBinding", err)
	}
}
