package slash

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	providerserver "github.com/lotekrelay/icebath/v2/internal/provider/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/status"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
)

// recording is a ProviderService that records what the verbs ask of it.
type recording struct {
	providerv1connect.UnimplementedProviderServiceHandler
	added     []*providerv1.AddRequest
	connected []*providerv1.ConnectRequest
	limits    []*providerv1.SetLimitRequest
}

func (r *recording) Add(_ context.Context, request *providerv1.AddRequest) (*providerv1.AddResponse, error) {
	r.added = append(r.added, request)
	return &providerv1.AddResponse{Provider: &providerv1.Provider{Name: request.GetSpec(), DisplayName: "Acme", Keyed: true}}, nil
}

func (*recording) List(context.Context, *providerv1.ListRequest) (*providerv1.ListResponse, error) {
	return &providerv1.ListResponse{Providers: []*providerv1.Provider{{Name: "acme", DisplayName: "Acme"}}}, nil
}

func (r *recording) Connect(_ context.Context, request *providerv1.ConnectRequest) (*providerv1.ConnectResponse, error) {
	r.connected = append(r.connected, request)
	return &providerv1.ConnectResponse{Account: &providerv1.Account{Name: "api-key", Title: "API key"},
		Provider: &providerv1.Provider{Name: "acme", DisplayName: "Acme"}}, nil
}

func (*recording) Limits(context.Context, *providerv1.LimitsRequest) (*providerv1.LimitsResponse, error) {
	return &providerv1.LimitsResponse{}, nil
}

func (r *recording) SetLimit(_ context.Context, request *providerv1.SetLimitRequest) (*providerv1.SetLimitResponse, error) {
	r.limits = append(r.limits, request)
	return &providerv1.SetLimitResponse{Limit: request.GetLimit()}, nil
}

// quiet is a status registrant that reports nothing.
type quiet struct{}

func (quiet) Sections(context.Context, status.Ask) []status.Section { return nil }

// TestProvidersMakesChangesAndOpensTheView verifies that /providers makes the change its words name through the provider verbs, refuses
// words that do not fit a change with its usage, and opens the view for anything else.
func TestProvidersMakesChangesAndOpensTheView(t *testing.T) {
	service := &recording{}
	var registry slash.Registry
	Register(&registry, quiet{}, providerserver.NewVerbs(service))
	commands := registry.Commands(nil)
	if len(commands) != 1 || commands[0].Name != "providers" {
		t.Fatalf("commands = %v, want /providers alone", commands)
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	run := func(argument string) (*slash.Call, string, error) {
		call := &slash.Call{Argument: argument, Config: cfg}
		said, err := commands[0].Run(context.Background(), call)
		return call, said, err
	}

	if _, said, err := run("add acme http://127.0.0.1:8080/v1"); err != nil || !strings.Contains(said, "Added Acme") || len(service.added) != 1 ||
		service.added[0].GetBaseUrl() != "http://127.0.0.1:8080/v1" {
		t.Fatalf("add = (%q, %v) with %v, want acme added at its address", said, err, service.added)
	}
	if _, said, err := run("connect acme key sk-typed"); err != nil || !strings.Contains(said, "Connected account API key") ||
		len(service.connected) != 1 || service.connected[0].GetProvider() != "acme" || service.connected[0].GetFields()["api_key"] != "sk-typed" {
		t.Fatalf("connect = (%q, %v) with %v, want the key connected to acme", said, err, service.connected)
	}
	if _, _, err := run("connect newkind env SOME_KEY"); err != nil || service.connected[1].GetSpec() != "newkind" ||
		service.connected[1].GetFields()["key_env"] != "SOME_KEY" {
		t.Fatalf("connect to a kind = %v with %v, want a Connect for the kind with the variable", err, service.connected)
	}
	if _, _, err := run("limits acme model-a tools=on context_window=2048"); err != nil || len(service.limits) != 1 ||
		!service.limits[0].GetLimit().GetTools() || service.limits[0].GetLimit().GetContextWindow() != 2048 ||
		service.limits[0].GetLimit().GetModel() != "model-a" {
		t.Fatalf("limits = %v with %v, want tools and context size for model-a", err, service.limits)
	}
	for _, wrong := range []string{"add", "connect acme key", "timeouts acme model-a soon", "limits acme model-a tools"} {
		if _, said, err := run(wrong); err != nil || !strings.Contains(said, "usage") {
			t.Errorf("%q = (%q, %v), want the usage", wrong, said, err)
		}
	}
	call, _, err := run("acme")
	if err != nil {
		t.Fatal(err)
	}
	if call.UiAction == nil || call.UiAction.Target != "providers" || call.UiAction.Argument != "acme" {
		t.Fatalf("search words opened %+v, want the providers view on them", call.UiAction)
	}
}
