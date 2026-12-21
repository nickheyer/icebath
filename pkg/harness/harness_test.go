package harness_test

import (
	"context"
	"io"
	"io/fs"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"

	"connectrpc.com/connect/v2"

	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	doctorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
	"github.com/nickheyer/icebath/v2/pkg/harness"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

func isolateEnv(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	for name, folder := range map[string]string{
		"HOME":                "home",
		"USERPROFILE":         "home",
		"XDG_CONFIG_HOME":     "home/config",
		"XDG_CACHE_HOME":      "home/cache",
		"XDG_DATA_HOME":       "home/data",
		"XDG_STATE_HOME":      "home/state",
		"AppData":             "home/appdata",
		"LocalAppData":        "home/localappdata",
		"ICEBATH_HOME":        "icebath",
		"ICEBATH_MANAGED_DIR": "managed",
	} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv("ICEBATH_MANAGED_SYSTEM", "")
	t.Setenv("TERM", "dumb")
}

func TestHeadlessRunHelp(t *testing.T) {
	isolateEnv(t)
	if err := harness.Run(t.Context(), []string{"--help"}, nil); err != nil {
		t.Fatalf("harness.Run(--help, nil) failed: %v", err)
	}
}

type testFrontend struct {
	mu          sync.Mutex
	host        harness.Host
	seated      bool
	reached     bool
	spoke       bool
	ran         bool
	said        []string
	rpcErr      error
	switchBlock *harness.SwitchBlock
	switchErr   error
	needsRejoin bool
	backend     string
	backendErr  error
	shellEnv    []string
}

func (f *testFrontend) Seat(host harness.Host) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.host = host
	f.seated = true
}

func (f *testFrontend) Reached(reach harness.Reach) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if reach.Profile != "" {
		f.reached = true
	}
}

func (f *testFrontend) Speak(language *lang.Language) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if language != nil {
		f.spoke = true
	}
}

func (f *testFrontend) Say(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.said = append(f.said, text)
}

func (f *testFrontend) Run(ctx context.Context, conn *connect.Client) error {
	f.mu.Lock()
	f.ran = true
	host := f.host
	f.mu.Unlock()
	if conn == nil {
		return nil
	}
	if local, ok := harness.AsLocalHost(host); ok {
		block, err := local.CheckSwitch(ctx, host.Profile(), "")
		rejoin := local.NeedsRejoin(ctx, host.Profile())
		backend, backendErr := local.Backend(host.Profile())
		env := local.ShellEnv(host.Profile())
		f.mu.Lock()
		f.switchBlock, f.switchErr = block, err
		f.needsRejoin = rejoin
		f.backend, f.backendErr = backend, backendErr
		f.shellEnv = env
		f.mu.Unlock()
	}
	client := configv1connect.NewConfigServiceClient(conn)
	_, err := client.Value(ctx, &configv1.ValueRequest{Key: "server.address"})
	f.mu.Lock()
	f.rpcErr = err
	f.mu.Unlock()
	return err
}

func TestCustomFrontendPlugsIn(t *testing.T) {
	isolateEnv(t)
	front := &testFrontend{}
	if err := harness.Run(t.Context(), nil, front); err != nil {
		t.Fatalf("harness.Run(nil, front) failed: %v", err)
	}

	front.mu.Lock()
	defer front.mu.Unlock()
	if !front.seated || front.host == nil {
		t.Fatal("expected Seat(host) to be called")
	}
	if front.host.WindowID() == "" {
		t.Error("expected host.WindowID() to be non-empty")
	}
	if front.host.Profile() == "" {
		t.Error("expected host.Profile() to be non-empty")
	}
	if front.host.Reach().Profile == "" {
		t.Error("expected host.Reach().Profile to be non-empty")
	}
	if front.host.DeviceMode() != harness.DeviceOff {
		t.Errorf("host.DeviceMode() = %q, want %q", front.host.DeviceMode(), harness.DeviceOff)
	}
	local, ok := harness.AsLocalHost(front.host)
	if !ok {
		t.Fatal("expected harness.AsLocalHost(host) to succeed")
	}
	if local.LocalClient() == nil {
		t.Error("expected local.LocalClient() to be non-nil")
	}
	if front.switchErr != nil || front.switchBlock != nil {
		t.Errorf("CheckSwitch() = (%v, %v), want (nil, nil)", front.switchBlock, front.switchErr)
	}
	if front.needsRejoin {
		t.Error("NeedsRejoin() = true, want false")
	}
	if front.backendErr != nil || front.backend != "" {
		t.Errorf("Backend() = (%q, %v), want (\"\", nil)", front.backend, front.backendErr)
	}
	if len(front.shellEnv) == 0 {
		t.Error("expected ShellEnv() to be non-empty")
	}
	if !front.ran {
		t.Error("expected Run(ctx, conn) to be called")
	}
	if front.rpcErr != nil {
		t.Errorf("live ConfigService.Value RPC failed: %v", front.rpcErr)
	}
	if !front.reached {
		t.Error("expected Reached(reach) to be called with active profile")
	}
	if !front.spoke {
		t.Error("expected Speak(language) to be called")
	}
}

type windowFacetFrontend struct {
	mu            sync.Mutex
	translated    string
	foundCheck    bool
	foundFinding  string
	foundSection  string
	foundRowValue string
}

func (f *windowFacetFrontend) ClientInfo() harness.ClientInfo {
	return harness.ClientInfo{
		Name:            "custom-facet",
		Kind:            "webapp",
		HandledRequests: []string{harness.RequestApproval},
	}
}

func (f *windowFacetFrontend) Locales() fs.FS {
	return fstest.MapFS{
		"locales/es/custom.yaml": {Data: []byte("\"Custom greeting\": \"Saludo personalizado\"\n")},
	}
}

func (f *windowFacetFrontend) Speak(language *lang.Language) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if language != nil {
		f.translated = language.T("Custom greeting")
	}
}

func (f *windowFacetFrontend) DoctorChecks(_ context.Context, _ *doctorv1.RunRequest, planOnly bool) (*doctorv1.ChecksResponse, []*doctorv1.Result, error) {
	check := &doctorv1.Check{
		Name:   "custom.window",
		Title:  "Custom window",
		Area:   "system",
		Reach:  doctorv1.Reach_REACH_LOCAL,
		Window: true,
		Order:  10,
	}
	plan := &doctorv1.ChecksResponse{Checks: []*doctorv1.Check{check}}
	if planOnly {
		return plan, nil, nil
	}
	results := []*doctorv1.Result{{
		Check: check,
		Findings: []*doctorv1.Finding{{
			Status: doctorv1.Status_STATUS_GOOD,
			Text:   "Custom window check passed",
			Ref:    "custom.window/ok",
		}},
	}}
	return plan, results, nil
}

func (f *windowFacetFrontend) StatusSections(_ context.Context, _ *statusv1.ReportRequest) (*statusv1.AnswerRequest, error) {
	return &statusv1.AnswerRequest{
		Sections: []*statusv1.Section{{
			Name:   "custom_ui",
			Title:  "Custom UI",
			Order:  99,
			Window: true,
			Rows: []*statusv1.Row{{
				Label: "Renderer",
				Value: "Custom webview",
				Mark:  statusv1.Mark_MARK_GOOD,
			}},
		}},
	}, nil
}

func (f *windowFacetFrontend) Run(ctx context.Context, conn *connect.Client) error {
	docClient := doctorv1connect.NewDoctorServiceClient(conn)
	checksResp, err := docClient.Checks(ctx, &doctorv1.ChecksRequest{})
	if err != nil {
		return err
	}
	for _, check := range checksResp.GetChecks() {
		if check.GetName() == "custom.window" {
			f.mu.Lock()
			f.foundCheck = true
			f.mu.Unlock()
		}
	}
	stream, err := docClient.Run(ctx, &doctorv1.RunRequest{Only: []string{"custom.window"}})
	if err != nil {
		return err
	}
	defer stream.Close()
	for {
		event, err := stream.Receive()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if result := event.GetResult(); result != nil && result.GetCheck().GetName() == "custom.window" {
			for _, finding := range result.GetFindings() {
				f.mu.Lock()
				f.foundFinding = finding.GetText()
				f.mu.Unlock()
			}
		}
	}
	statusClient := statusv1connect.NewStatusServiceClient(conn)
	reportResp, err := statusClient.Report(ctx, &statusv1.ReportRequest{Section: "custom_ui"})
	if err != nil {
		return err
	}
	for _, section := range reportResp.GetSections() {
		if section.GetName() == "custom_ui" {
			f.mu.Lock()
			f.foundSection = section.GetTitle()
			if len(section.GetRows()) > 0 {
				f.foundRowValue = section.GetRows()[0].GetValue()
			}
			f.mu.Unlock()
		}
	}
	return nil
}

func TestFrontendDoctorStatusAndLocalesWorkInProcess(t *testing.T) {
	isolateEnv(t)
	t.Setenv("ICEBATH_LANGUAGE", "es")
	front := &windowFacetFrontend{}
	if err := harness.Run(t.Context(), nil, front); err != nil {
		t.Fatalf("harness.Run() failed: %v", err)
	}
	front.mu.Lock()
	defer front.mu.Unlock()
	if front.translated != "Saludo personalizado" {
		t.Errorf("LocaleCarrier translation = %q, want %q", front.translated, "Saludo personalizado")
	}
	if !front.foundCheck {
		t.Error("DoctorService.Checks did not include custom.window from DoctorChecker")
	}
	if front.foundFinding != "Custom window check passed" {
		t.Errorf("DoctorService.Run finding = %q, want %q", front.foundFinding, "Custom window check passed")
	}
	if front.foundSection != "Custom UI" || front.foundRowValue != "Custom webview" {
		t.Errorf("StatusService.Report section = (%q, %q), want (\"Custom UI\", \"Custom webview\")",
			front.foundSection, front.foundRowValue)
	}
}
