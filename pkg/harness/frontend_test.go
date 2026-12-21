package harness

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/kernel"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/calls"
	doctorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1"
	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
)

func TestProtocolConstantsMatchInternal(t *testing.T) {
	checks := []struct {
		name string
		got  string
		want string
	}{
		{"HeaderProfile", HeaderProfile, server.ProfileHeader},
		{"HeaderWindow", HeaderWindow, server.WindowHeader},
		{"HeaderLanguage", HeaderLanguage, server.LanguageHeader},
		{"HeaderYolo", HeaderYolo, server.YoloHeader},
		{"DeviceOff", DeviceOff, client.DeviceOff},
		{"DeviceAsk", DeviceAsk, client.DeviceAsk},
		{"DeviceAlways", DeviceAlways, client.DeviceAlways},
		{"RequestApproval", RequestApproval, server.RequestApproval},
		{"RequestBrowserCode", RequestBrowserCode, server.RequestBrowserCode},
		{"RequestClarify", RequestClarify, server.RequestClarify},
		{"RequestDoctor", RequestDoctor, server.RequestDoctor},
		{"RequestSecret", RequestSecret, server.RequestSecret},
		{"RequestStatus", RequestStatus, server.RequestStatus},
		{"RequestSudo", RequestSudo, server.RequestSudo},
	}
	for _, tc := range checks {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

func TestSwitchBlockSummary(t *testing.T) {
	var nilBlock *SwitchBlock
	if got := nilBlock.Summary("switch"); got != "" {
		t.Fatalf("nil SwitchBlock.Summary = %q, want empty", got)
	}
	if got := (&SwitchBlock{}).Summary("switch"); got != "" {
		t.Fatalf("empty SwitchBlock.Summary = %q, want empty", got)
	}
	got := (&SwitchBlock{WorkingSessions: 1, WaitingSessions: 2, RunningSubagents: 1}).Summary("move")
	want := "1 session is working, 2 sessions are waiting for you and 1 subagent is running on the local server. Stop them or wait for completion, then move."
	if got != want {
		t.Fatalf("Summary() = %q, want %q", got, want)
	}
	profileBusy := (&SwitchBlock{ProfileBusy: "default"}).Summary("")
	if profileBusy != "The local server is busy. Wait for it to finish, then continue." {
		t.Fatalf("ProfileBusy Summary() = %q", profileBusy)
	}
}

type remoteOnlyHost struct{}

func (remoteOnlyHost) WindowID() string                                       { return "win-1" }
func (remoteOnlyHost) Profile() string                                        { return "default" }
func (remoteOnlyHost) UseProfile(string)                                      {}
func (remoteOnlyHost) Language() string                                       { return "en" }
func (remoteOnlyHost) SetLanguage(string)                                     {}
func (remoteOnlyHost) Waits(func() time.Duration, func(*calls.TimedOut) bool) {}
func (remoteOnlyHost) Restarting(func())                                      {}
func (remoteOnlyHost) Settle(context.Context, *connect.Client) error          { return nil }
func (remoteOnlyHost) RequestWait() time.Duration                             { return 0 }
func (remoteOnlyHost) DeviceMode() string                                     { return DeviceOff }
func (remoteOnlyHost) SetDeviceMode(string) error                             { return nil }
func (remoteOnlyHost) ResumeToken() string                                    { return "" }
func (remoteOnlyHost) Reach() Reach                                           { return Reach{} }

func TestAsLocalHost(t *testing.T) {
	if local, ok := AsLocalHost(nil); ok || local != nil {
		t.Fatalf("AsLocalHost(nil) = (%v, %v), want (nil, false)", local, ok)
	}
	if local, ok := AsLocalHost(remoteOnlyHost{}); ok || local != nil {
		t.Fatalf("AsLocalHost(remoteOnlyHost) = (%v, %v), want (nil, false)", local, ok)
	}
	h := &localHost{}
	local, ok := AsLocalHost(h)
	if !ok || local == nil {
		t.Fatal("AsLocalHost(&localHost{}) = false, want true")
	}
	if local.DeviceMode() != DeviceOff {
		t.Errorf("nil-term DeviceMode() = %q, want %q", local.DeviceMode(), DeviceOff)
	}
	if err := local.SetDeviceMode(DeviceAsk); err == nil {
		t.Error("nil-term SetDeviceMode() = nil, want error")
	}
	if err := local.SetBackend("default", "http://127.0.0.1:9999"); err == nil {
		t.Error("nil-term SetBackend() = nil, want error")
	}
	if block, err := local.CheckSwitch(t.Context(), "default", ""); err != nil || block != nil {
		t.Errorf("nil-term CheckSwitch() = (%v, %v), want (nil, nil)", block, err)
	}
	if local.NeedsRejoin(t.Context(), "default") {
		t.Error("nil-term NeedsRejoin() = true, want false")
	}
}

type stubBase struct{}

func (stubBase) Run(context.Context, *connect.Client) error { return nil }

type stubMover struct{ stubBase }

func (stubMover) Move(string) {}

type stubConsenter struct{ stubBase }

func (stubConsenter) Consent(context.Context, DeviceConsent) DeviceDecision { return DeviceDeny }

type stubDoctor struct {
	stubBase
	called bool
}

func (s *stubDoctor) DoctorChecks(context.Context, *doctorv1.RunRequest, bool) (*doctorv1.ChecksResponse, []*doctorv1.Result, error) {
	s.called = true
	return &doctorv1.ChecksResponse{}, nil, nil
}

type stubStatus struct {
	stubBase
	called bool
}

func (s *stubStatus) StatusSections(context.Context, *statusv1.ReportRequest) (*statusv1.AnswerRequest, error) {
	s.called = true
	return &statusv1.AnswerRequest{}, nil
}

type stubAll struct {
	stubBase
	attached     bool
	doctorCalled bool
	statusCalled bool
	locales      fs.FS
}

func (stubAll) Move(string) {}

func (stubAll) Consent(context.Context, DeviceConsent) DeviceDecision { return DeviceAllowOnce }

func (s *stubAll) Attach(*kernel.Program) { s.attached = true }

func (s *stubAll) DoctorChecks(context.Context, *doctorv1.RunRequest, bool) (*doctorv1.ChecksResponse, []*doctorv1.Result, error) {
	s.doctorCalled = true
	return &doctorv1.ChecksResponse{}, nil, nil
}

func (s *stubAll) StatusSections(context.Context, *statusv1.ReportRequest) (*statusv1.AnswerRequest, error) {
	s.statusCalled = true
	return &statusv1.AnswerRequest{}, nil
}

func (s *stubAll) Locales() fs.FS { return s.locales }

func (s *stubAll) ClientInfo() ClientInfo {
	return ClientInfo{
		Name:            "demo",
		Kind:            "webapp",
		Version:         "1.0.0",
		DesktopLocal:    true,
		HandledRequests: []string{RequestApproval, RequestClarify},
		ClientFeatures:  []string{"streaming_markdown"},
	}
}

func TestAdaptPreservesOptionalInterfaces(t *testing.T) {
	if adapt(nil) != nil {
		t.Fatal("adapt(nil) should return nil")
	}

	docOnly := &stubDoctor{}
	statOnly := &stubStatus{}
	all := &stubAll{locales: fstest.MapFS{"locales/es/demo.yaml": {Data: []byte("\"Hi\": \"Hola\"\n")}}}

	cases := []struct {
		name       string
		front      Frontend
		wantMove   bool
		wantAsk    bool
		wantDoctor bool
		wantStatus bool
	}{
		{"base only", stubBase{}, false, false, false, false},
		{"mover only", stubMover{}, true, false, false, false},
		{"consenter only", stubConsenter{}, false, true, false, false},
		{"doctor only", docOnly, false, false, true, false},
		{"status only", statOnly, false, false, false, true},
		{"all optional interfaces", all, true, true, true, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := adapt(tc.front)
			if got := wrapped.(kernel.Mover).Mover() != nil; got != tc.wantMove {
				t.Errorf("Mover() set = %v, want %v", got, tc.wantMove)
			}
			if got := wrapped.(kernel.Consenter).Consenter() != nil; got != tc.wantAsk {
				t.Errorf("Consenter() set = %v, want %v", got, tc.wantAsk)
			}
			if got := wrapped.(kernel.DoctorChecker).DoctorChecker() != nil; got != tc.wantDoctor {
				t.Errorf("DoctorChecker() set = %v, want %v", got, tc.wantDoctor)
			}
			if got := wrapped.(kernel.StatusReporter).StatusReporter() != nil; got != tc.wantStatus {
				t.Errorf("StatusReporter() set = %v, want %v", got, tc.wantStatus)
			}
		})
	}

	wrappedAll := adapt(all)
	attacher, ok := wrappedAll.(kernel.Attacher)
	if !ok {
		t.Fatal("expected adapted frontend to satisfy kernel.Attacher")
	}
	attacher.Attach(nil)
	if !all.attached {
		t.Fatal("expected Attach to forward to underlying kernel.Attacher")
	}

	checks := wrappedAll.(kernel.DoctorChecker).DoctorChecker()
	if _, _, err := checks(t.Context(), &doctorv1.RunRequest{}, true); err != nil {
		t.Fatalf("DoctorChecks() failed: %v", err)
	}
	if !all.doctorCalled {
		t.Fatal("expected DoctorChecks to forward to underlying DoctorChecker")
	}

	sections := wrappedAll.(kernel.StatusReporter).StatusReporter()
	if _, err := sections(t.Context(), &statusv1.ReportRequest{}); err != nil {
		t.Fatalf("StatusSections() failed: %v", err)
	}
	if got := wrappedAll.(kernel.Consenter).Consenter()(t.Context(), client.DeviceConsent{}); got != client.DeviceAllowOnce {
		t.Fatalf("Consenter()() = %v, want the frontend's allow-once answer converted", got)
	}
	if !all.statusCalled {
		t.Fatal("expected StatusSections to forward to underlying StatusReporter")
	}

	carrier := wrappedAll.(kernel.LocaleCarrier)
	if carrier.Locales() == nil {
		t.Fatal("expected Locales() to forward bundled filesystem")
	}
	if adapt(stubBase{}).(kernel.LocaleCarrier).Locales() != nil {
		t.Fatal("expected base frontend Locales() to return nil")
	}

	info := wrappedAll.(kernel.Identifier).ClientInfo()
	if !slices.Equal(info.HandledRequests, []string{RequestApproval, RequestClarify}) {
		t.Fatalf("ClientInfo().HandledRequests = %v, want [approval clarify]", info.HandledRequests)
	}
	if !slices.Equal(info.ClientFeatures, []string{"streaming_markdown"}) {
		t.Fatalf("ClientInfo().ClientFeatures = %v, want [streaming_markdown]", info.ClientFeatures)
	}
}

type funcFrontend struct {
	run func(ctx context.Context, conn *connect.Client) error
}

func (f funcFrontend) Run(ctx context.Context, conn *connect.Client) error {
	return f.run(ctx, conn)
}

func TestAdapterTranslatesRunContextCauses(t *testing.T) {
	t.Run("kernel Rejoin cause becomes harness Rejoin", func(t *testing.T) {
		kctx, kcancel := context.WithCancelCause(t.Context())
		defer kcancel(nil)

		entered := make(chan struct{})
		var gotErr, gotCause error
		front := funcFrontend{run: func(ctx context.Context, _ *connect.Client) error {
			close(entered)
			<-ctx.Done()
			gotErr = ctx.Err()
			gotCause = context.Cause(ctx)
			return nil
		}}

		done := make(chan error, 1)
		go func() {
			done <- adapt(front).Run(kctx, nil)
		}()

		<-entered
		kcancel(&kernel.Rejoin{Profile: "p"})

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("adapted Run() = %v, want nil", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("adapted Run did not finish after kernel context cancel")
		}
		if !errors.Is(gotErr, context.Canceled) {
			t.Fatalf("frontend ctx.Err() = %v, want context.Canceled", gotErr)
		}
		rejoin, ok := gotCause.(*Rejoin)
		if !ok || rejoin.Profile != "p" {
			t.Fatalf("frontend context.Cause = %T (%v), want *harness.Rejoin{Profile: \"p\"}", gotCause, gotCause)
		}
	})

	t.Run("non-Rejoin cause passes through unchanged", func(t *testing.T) {
		kctx, kcancel := context.WithCancelCause(t.Context())
		defer kcancel(nil)

		plain := errors.New("plain stop")
		entered := make(chan struct{})
		var gotCause error
		front := funcFrontend{run: func(ctx context.Context, _ *connect.Client) error {
			close(entered)
			<-ctx.Done()
			gotCause = context.Cause(ctx)
			return nil
		}}

		done := make(chan error, 1)
		go func() {
			done <- adapt(front).Run(kctx, nil)
		}()

		<-entered
		kcancel(plain)
		<-done
		if !errors.Is(gotCause, plain) {
			t.Fatalf("frontend context.Cause = %v, want %v", gotCause, plain)
		}
	})

	t.Run("already canceled kernel context is observed done immediately", func(t *testing.T) {
		kctx, kcancel := context.WithCancelCause(t.Context())
		kcancel(&kernel.Rejoin{Profile: "already"})

		var immediate bool
		var gotCause error
		front := funcFrontend{run: func(ctx context.Context, _ *connect.Client) error {
			select {
			case <-ctx.Done():
				immediate = true
			default:
			}
			gotCause = context.Cause(ctx)
			return nil
		}}
		if err := adapt(front).Run(kctx, nil); err != nil {
			t.Fatalf("adapted Run() = %v, want nil", err)
		}
		if !immediate {
			t.Fatal("frontend context was not already done for pre-canceled kernel context")
		}
		rejoin, ok := gotCause.(*Rejoin)
		if !ok || rejoin.Profile != "already" {
			t.Fatalf("cause = %T (%v), want *harness.Rejoin{Profile: \"already\"}", gotCause, gotCause)
		}
	})
}

func TestAdapterTranslatesRunReturnErrorsAndCleansUpAfterFunc(t *testing.T) {
	t.Run("direct harness Rejoin becomes kernel Rejoin", func(t *testing.T) {
		front := funcFrontend{run: func(context.Context, *connect.Client) error {
			return &Rejoin{Profile: "p"}
		}}
		err := adapt(front).Run(t.Context(), nil)
		rejoin, ok := err.(*kernel.Rejoin)
		if !ok || rejoin.Profile != "p" {
			t.Fatalf("Run() = %T (%v), want *kernel.Rejoin{Profile: \"p\"}", err, err)
		}
	})

	t.Run("wrapped harness Rejoin becomes kernel Rejoin", func(t *testing.T) {
		front := funcFrontend{run: func(context.Context, *connect.Client) error {
			return fmt.Errorf("switching: %w", &Rejoin{Profile: "p"})
		}}
		err := adapt(front).Run(t.Context(), nil)
		rejoin, ok := err.(*kernel.Rejoin)
		if !ok || rejoin.Profile != "p" {
			t.Fatalf("Run() = %T (%v), want *kernel.Rejoin{Profile: \"p\"}", err, err)
		}
	})

	t.Run("kernel Rejoin passes through unchanged", func(t *testing.T) {
		want := &kernel.Rejoin{Profile: "q"}
		front := funcFrontend{run: func(context.Context, *connect.Client) error {
			return want
		}}
		err := adapt(front).Run(t.Context(), nil)
		if err != want {
			t.Fatalf("Run() = %v, want %v", err, want)
		}
	})

	t.Run("nil return stays nil and detaches kernel cancel hook", func(t *testing.T) {
		kctx, kcancel := context.WithCancelCause(t.Context())
		var frontCtx context.Context
		front := funcFrontend{run: func(ctx context.Context, _ *connect.Client) error {
			frontCtx = ctx
			return nil
		}}
		if err := adapt(front).Run(kctx, nil); err != nil {
			t.Fatalf("Run() = %v, want nil", err)
		}
		kcancel(&kernel.Rejoin{Profile: "late"})
		if cause := context.Cause(frontCtx); !errors.Is(cause, context.Canceled) {
			t.Fatalf("frontend context cause after Run returned = %v, want context.Canceled", cause)
		}
	})
}

type identifierFrontend struct {
	prog     *kernel.Program
	host     Host
	answers  bool
	label    server.Client
	hasLab   bool
	handled  []string
	features []string
}

func (f *identifierFrontend) Attach(prog *kernel.Program) { f.prog = prog }
func (f *identifierFrontend) Seat(host Host)              { f.host = host }
func (f *identifierFrontend) ClientInfo() ClientInfo {
	return ClientInfo{
		Name:            "My App",
		Version:         "9.9",
		HandledRequests: []string{RequestApproval, RequestClarify},
		ClientFeatures:  []string{"custom_views"},
	}
}

func (f *identifierFrontend) Run(_ context.Context, _ *connect.Client) error {
	windowID := f.host.WindowID()
	f.answers = f.prog.Server.Windows.Answers(windowID)
	f.label, f.hasLab = f.prog.Server.Windows.Label(windowID)
	f.handled = f.prog.Server.Windows.HandledRequests(windowID)
	f.features = f.prog.Server.Windows.ClientFeatures(windowID)
	return nil
}

func TestIdentifierFrontendWithNonCompliantNameStillAnswers(t *testing.T) {
	root := t.TempDir()
	for name, folder := range map[string]string{
		"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state",
		"AppData": "home/appdata", "LocalAppData": "home/localappdata",
		"ICEBATH_HOME": "icebath", "ICEBATH_MANAGED_DIR": "managed",
	} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv("ICEBATH_MANAGED_SYSTEM", "")
	t.Setenv("TERM", "dumb")

	front := &identifierFrontend{}
	if err := Run(t.Context(), nil, front); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}
	if !front.answers {
		t.Fatal("Server.Windows.Answers(window) = false, want true")
	}
	if !front.hasLab {
		t.Fatal("window label was not recorded")
	}
	if front.label.Name != "my-app" || front.label.Version != "9.9" {
		t.Fatalf("declared label = %+v, want Name \"my-app\" Version \"9.9\"", front.label)
	}
	if !slices.Equal(front.handled, []string{RequestApproval, RequestClarify}) {
		t.Fatalf("declared handled requests = %v, want [approval clarify]", front.handled)
	}
	if !slices.Equal(front.features, []string{"custom_views"}) {
		t.Fatalf("declared client features = %v, want [custom_views]", front.features)
	}
}

func TestReachCarriesWhyTheFrontendFellBack(t *testing.T) {
	const why = "The local server is busy. Wait for it to finish, then move."
	got := convertReach(kernel.Reach{Profile: "work", Fell: "http://box:7777", Why: why, Answers: true})
	if got.Fell != "http://box:7777" || got.Why != why || !got.Answers || got.Profile != "work" {
		t.Fatalf("convertReach() = %+v, want the fallback and its reason", got)
	}
}
