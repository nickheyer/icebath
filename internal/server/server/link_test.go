package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// TestTheLinkSaysWhereAnotherComputerConnects verifies Link while the server has no listener, while it listens on a loopback port of
// this computer, and once it has a public address, when the link carries the password its listener accepts even after the password
// setting changed, and that a connection held to one profile and an agent process never get the link.
func TestTheLinkSaysWhereAnotherComputerConnects(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(serverconfig.AddressVariable, "")
	t.Setenv(serverconfig.TokenVariable, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	srv := server.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	s := &service{server: srv}

	linked, err := s.Link(context.Background(), &serverv1.LinkRequest{})
	if err != nil || linked.GetUrl() != "" || linked.GetAddress() != "" || !strings.Contains(linked.GetProblem(), "listens on no network address") {
		t.Fatalf("Link() with no listener = %+v, %v", linked, err)
	}

	const password = "server-password-0123456789"
	if err := cfg.Set(serverconfig.Token, password); err != nil {
		t.Fatal(err)
	}
	// A server a program runs in its own process, published to the programs of this computer, listens on a loopback port it chose.
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)
	linked, err = s.Link(context.Background(), &serverv1.LinkRequest{})
	if err != nil || linked.GetUrl() != "" || !strings.Contains(linked.GetProblem(), "listens only on "+hosted.Address()) ||
		!strings.Contains(linked.GetProblem(), "The program that runs it chose that address") {
		t.Fatalf("Link() on a loopback port = %+v, %v", linked, err)
	}

	if err := cfg.Set(serverconfig.PublicURL, "https://icebath.example.com"); err != nil {
		t.Fatal(err)
	}
	linked, err = s.Link(context.Background(), &serverv1.LinkRequest{})
	if err != nil || linked.GetProblem() != "" || linked.GetUrl() != "https://icebath:"+password+"@icebath.example.com" ||
		linked.GetAddress() != "https://icebath.example.com" || !linked.GetHasPassword() || linked.GetPassword() != password {
		t.Fatalf("Link() with a public address = %+v, %v", linked, err)
	}
	// A password set while the server runs takes effect at its next start, so the link keeps the password its listener accepts.
	if err := cfg.Set(serverconfig.Token, "next-password-0123456789"); err != nil {
		t.Fatal(err)
	}
	if linked, err = s.Link(context.Background(), &serverv1.LinkRequest{}); err != nil || linked.GetPassword() != password {
		t.Fatalf("Link() after the password setting changed = %+v, %v, want the password the listener accepts", linked, err)
	}

	other := config.New(filepath.Join(t.TempDir(), "icebath"))
	t.Cleanup(func() { other.Close() })
	servertest.Ticketed(t, other)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if linked, err := s.Link(ctx, &serverv1.LinkRequest{}); connect.CodeOf(err) != connect.CodePermissionDenied || linked != nil {
			t.Errorf("Link() by a profile-scoped caller = %+v, %v, want PermissionDenied", linked, err)
		}
	})
	if slices.Contains(s.Reads(), serverv1connect.ServerServiceLinkProcedure) {
		t.Error("Link is among the Reads, so an agent process would get the server password")
	}
}
