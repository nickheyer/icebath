package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	codexappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	codexapptransport "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	codexappserverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1"
)

// TestMain plays the Codex program when a test of this package runs this test binary as one, which reports a version for
// `--version` and answers the app server's initialize and sign-in calls for `app-server`, and runs the tests otherwise.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--version":
			fmt.Println("codex-cli 0.125.0")
			os.Exit(0)
		case "app-server":
			os.Exit(answerCodex(os.Stdin, os.Stdout))
		}
	}
	os.Exit(m.Run())
}

// answerCodex answers each JSON-RPC request read from in on out until in ends: initialize with an agent name, a sign-in start with an
// address and device code this process alone hands out, and any other request with an empty result.
func answerCodex(in io.Reader, out io.Writer) int {
	lines := bufio.NewScanner(in)
	lines.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for lines.Scan() {
		var call struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(lines.Bytes(), &call) != nil || len(call.ID) == 0 || call.Method == "" {
			continue
		}
		var result any = map[string]any{}
		switch call.Method {
		case "initialize":
			result = map[string]any{"userAgent": "codex-test"}
		case "account/login/start":
			pid := os.Getpid()
			result = map[string]any{"type": "chatgptDeviceCode", "loginId": fmt.Sprintf("login-%d", pid),
				"authUrl": fmt.Sprintf("https://auth.example.com/device?flow=%d", pid), "userCode": fmt.Sprintf("CODE-%d", pid)}
		}
		answer, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result})
		if _, err := out.Write(append(answer, '\n')); err != nil {
			return 1
		}
	}
	return 0
}

// specs offers one provider kind that speaks the OpenAI Responses API, which the Codex app can carry.
type specs struct{}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme", DisplayName: "Acme", BaseURL: "https://acme.test/v1", Mode: provider.ModeCodexResponses}}
}

// codexed returns CodexAppService over a fresh settings folder whose default profile is active and runs this test binary as Codex.
func codexed(t *testing.T) (*service, *config.Config, *provider.Provider) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	codexappconfig.Register(cfg)
	providers := provider.New(cfg)
	providers.Register(specs{})
	tm := terminal.New(cfg, nil)
	pk := packages.New(cfg)
	codex := codexapptransport.Register(&transport.Registry{}, cfg, &providers.Registry, &sessions.Registry{}, &tools.Registry{},
		&pk.Registry, &tm.Registry, &server.Registry{}, &models.New(cfg, &providers.Registry).Registry)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		codex.Close()
		tm.Close()
		cfg.Close()
	})
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(codexappconfig.Program, program); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, codex: codex, providers: &providers.Registry}, cfg, providers
}

// TestUseSentAgainSwitchesOnce verifies that CodexAppService.Use sent again with the request ID of an earlier request answers as that
// request did without switching the provider again, and switches it again under another request ID or none.
func TestUseSentAgainSwitchesOnce(t *testing.T) {
	svc, cfg, providers := codexed(t)
	if _, err := providers.Add(cfg, "acme", "", "", ""); err != nil {
		t.Fatal(err)
	}
	mode := providerconfig.Key + ".acme." + providerconfig.APIMode
	codex := func() {
		if err := cfg.Set(mode, string(provider.ModeCodexAppServer)); err != nil {
			t.Fatal(err)
		}
	}
	native := func() bool {
		instance, _ := providers.Instance(cfg, "acme")
		return instance.Spec.Mode != provider.ModeCodexAppServer
	}
	use := func(id string) (*codexappserverv1.UseResponse, error) {
		return svc.Use(context.Background(), &codexappserverv1.UseRequest{Provider: "acme", RequestId: id})
	}
	codex()
	first, err := use("request-a")
	if err != nil || first.GetAlready() || !native() {
		t.Fatalf("the first switch off the Codex app = %v, %v, want the provider switched back", first, err)
	}
	codex()
	again, err := use("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("the switch sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	if native() {
		t.Fatal("the switch sent again with its request ID switched the provider again")
	}
	for _, id := range []string{"request-b", ""} {
		if switched, err := use(id); err != nil || switched.GetAlready() || !native() {
			t.Fatalf("the switch with request ID %q = %v, %v, want the provider switched back again", id, switched, err)
		}
		codex()
	}
}

// TestSignInSentAgainStartsOneFlow verifies that CodexAppService.SignIn sent again with the request ID of an earlier request gets that
// request's address and code, so the sign-in it started goes on, and that another request ID, or none, starts a sign-in of its own.
func TestSignInSentAgainStartsOneFlow(t *testing.T) {
	svc, _, _ := codexed(t)
	sign := func(id string) (*codexappserverv1.SignInResponse, error) {
		return svc.SignIn(context.Background(), &codexappserverv1.SignInRequest{Device: true, RequestId: id})
	}
	first, err := sign("request-a")
	if err != nil || first.GetUrl() == "" || first.GetCode() == "" {
		t.Fatalf("the first sign-in = %v, %v, want an address and a device code", first, err)
	}
	again, err := sign("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("the sign-in sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	seen := map[string]bool{first.GetUrl(): true}
	for _, id := range []string{"request-b", ""} {
		other, err := sign(id)
		if err != nil || seen[other.GetUrl()] {
			t.Fatalf("the sign-in with request ID %q = %v, %v, want a sign-in of its own", id, other, err)
		}
		seen[other.GetUrl()] = true
	}
}
