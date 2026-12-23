package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	monitoringconfig "github.com/lotekrelay/icebath/v2/internal/monitoring/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// inProcess runs check inside a request that reaches the server over an in-process connection, as one of icebath's own clients on
// this computer does.
type inProcess struct {
	serverv1connect.UnimplementedServerServiceHandler
	check func(ctx context.Context)
}

func (p *inProcess) Ping(ctx context.Context, _ *serverv1.PingRequest) (*serverv1.PingResponse, error) {
	p.check(ctx)
	return &serverv1.PingResponse{}, nil
}

// TestMonitoringTokenIsGivenOnlyToAClientOnThisComputer verifies that /monitoring token makes and answers with the /metrics token
// and the variable that stores it for one of icebath's own clients on this computer, and that a chat app, or a client that does not
// reach the server from this computer, is refused before a token is made.
func TestMonitoringTokenIsGivenOnlyToAClientOnThisComputer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(monitoringconfig.TokenVariable, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	c := commands{monitoring: monitoring.New(cfg)}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for platform, ctx := range map[string]context.Context{"telegram": context.Background(), surface.Local: context.Background()} {
		if said, err := c.run(ctx, &slash.Call{Platform: platform, Config: cfg, Argument: "token"}); err == nil {
			t.Errorf("/monitoring token from %s outside this computer's in-process connection = %q, want it refused", platform, said)
		}
	}
	if made := cfg.Getenv(monitoringconfig.TokenVariable); made != "" {
		t.Fatalf("a refused /monitoring token saved %s", monitoringconfig.TokenVariable)
	}

	var said string
	var err error
	services := connect.NewServer()
	serverv1connect.RegisterServerServiceHandler(services, &inProcess{check: func(ctx context.Context) {
		said, err = c.run(ctx, &slash.Call{Platform: surface.Local, Config: cfg, Argument: "token"})
	}})
	if _, err := serverv1connect.NewServerServiceClient(connect.NewClient(connectinprocess.New(services))).Ping(t.Context(),
		&serverv1.PingRequest{}); err != nil {
		t.Fatal(err)
	}
	token := cfg.Getenv(monitoringconfig.TokenVariable)
	if err != nil || token == "" || !strings.Contains(said, token) || !strings.Contains(said, monitoringconfig.TokenVariable) {
		t.Fatalf("/monitoring token from a client on this computer = %q, %v, want the token saved as %s and given", said, err,
			monitoringconfig.TokenVariable)
	}
	again, err := c.run(context.Background(), &slash.Call{Platform: "telegram", Config: cfg, Argument: "token"})
	if err == nil || strings.Contains(again+err.Error(), token) {
		t.Fatalf("/monitoring token from a chat after the token exists = %q, %v, want it refused without the token", again, err)
	}
	if usage, _ := c.run(context.Background(), &slash.Call{Platform: "telegram", Config: cfg, Argument: "help"}); !strings.Contains(usage,
		"token") {
		t.Errorf("/monitoring help = %q, want the token verb listed", usage)
	}
}
