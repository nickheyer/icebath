package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	accessv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/access/v1"
)

func setup(t *testing.T) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: gatewayconfig.Key, Title: "Chat apps"}})
	accessconfig.Register(cfg)
	telegram := gatewayconfig.Platform("telegram")
	cfg.Register(config.Sections{{Key: telegram, Parent: gatewayconfig.Key, Title: "Telegram",
		Settings: access.Settings(telegram, access.Shape{Env: "TELEGRAM", Groups: true})}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	engine := access.New(cfg)
	engine.Listing(func(*config.Config) []access.App {
		return []access.App{{Name: "telegram", Title: "Telegram", On: true}, {Name: "slack", Title: "Slack"}}
	})
	return &service{config: cfg, access: engine}, cfg
}

func TestThePeopleAreServed(t *testing.T) {
	s, cfg := setup(t)
	ctx := context.Background()
	if err := cfg.Set(accessconfig.Of(gatewayconfig.Platform("telegram"), accessconfig.DirectPolicy), accessconfig.Pairing); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(accessconfig.Of(gatewayconfig.Platform("telegram"), accessconfig.AllowFrom), []string{"@ann", "*"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(accessconfig.Of(gatewayconfig.Platform("telegram"), accessconfig.AllowFrom), []string{"@ann"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(accessconfig.AllowedUsers, []string{"555"}); err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"1", "2"} {
		if got := s.access.Admit(ctx, cfg, access.Request{Platform: "telegram", Chat: user, Kind: access.Direct, User: user, Name: "Stranger " + user}); got.Verdict != access.Pair {
			t.Fatalf("a stranger got %+v", got)
		}
	}
	if _, err := s.Add(ctx, &accessv1.PersonRequest{Platform: "telegram", User: "3", Name: "Cy"}); err != nil {
		t.Fatal(err)
	}
	listed, err := s.List(ctx, &accessv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if apps := listed.GetApps(); len(apps) != 2 || apps[0].GetTitle() != "Telegram" || !apps[0].GetOn() || apps[1].GetOn() ||
		apps[0].GetSummary() != "Strangers get a pairing code." {
		t.Fatalf("apps %+v", apps)
	}
	if pending := listed.GetPending(); len(pending) != 2 || pending[0].GetUser() != "1" || pending[0].GetExpires().AsTime().Sub(pending[0].GetAsked().AsTime()) != accessconfig.DefaultLifetime {
		t.Fatalf("pending %+v", pending)
	}
	if listed.GetLifetime() != int64(accessconfig.DefaultLifetime.Seconds()) {
		t.Fatalf("lifetime %d", listed.GetLifetime())
	}
	var origins []accessv1.Origin
	var users []string
	for _, person := range listed.GetApproved() {
		origins, users = append(origins, person.GetOrigin()), append(users, person.GetPlatform()+":"+person.GetUser())
	}
	if len(users) != 3 || users[0] != "telegram:3" || users[1] != "telegram:@ann" || users[2] != ":555" ||
		origins[0] != accessv1.Origin_ORIGIN_APPROVED || origins[1] != accessv1.Origin_ORIGIN_LISTED || origins[2] != accessv1.Origin_ORIGIN_SHARED {
		t.Fatalf("approved %v %v", users, origins)
	}
	// A request is approved by its id, another denied with a block, and what a person can put right comes back as theirs to
	first, second := listed.GetPending()[0], listed.GetPending()[1]
	approved, err := s.Approve(ctx, &accessv1.ApproveRequest{Platform: first.GetPlatform(), Id: first.GetId()})
	if err != nil || approved.GetPerson().GetUser() != "1" {
		t.Fatalf("approved %+v, %v", approved, err)
	}
	if _, err := s.Approve(ctx, &accessv1.ApproveRequest{Code: "ZZZZ9999"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("a wrong code: %v", err)
	}
	if _, err := s.Deny(ctx, &accessv1.DenyRequest{Platform: second.GetPlatform(), Id: second.GetId(), Block: true}); err != nil {
		t.Fatal(err)
	}
	revoked, err := s.Revoke(ctx, &accessv1.PersonRequest{Platform: "telegram", User: "@ann"})
	if err != nil || len(revoked.GetSettings()) != 1 || revoked.GetStill() != "" {
		t.Fatalf("revoked %+v, %v", revoked, err)
	}
	if _, err := s.Unblock(ctx, &accessv1.PersonRequest{Platform: "telegram", User: "2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Block(ctx, &accessv1.PersonRequest{Platform: "telegram", User: "3"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Unblock(ctx, &accessv1.PersonRequest{Platform: "telegram", User: "9"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("unblocking someone not blocked: %v", err)
	}
	listed, err = s.List(ctx, &accessv1.ListRequest{})
	if err != nil || len(listed.GetPending()) != 0 || len(listed.GetBlocked()) != 1 || listed.GetBlocked()[0].GetName() != "Cy" ||
		len(listed.GetApproved()) != 2 {
		t.Fatalf("listed %+v, %v", listed, err)
	}
	if cleared, err := s.Clear(ctx, &accessv1.ClearRequest{}); err != nil || cleared.GetCleared() != 0 {
		t.Fatalf("cleared %+v, %v", cleared, err)
	}
	if _, err := s.List(ctx, &accessv1.ListRequest{Profile: "nobody"}); err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("a profile there is none of: %v", err)
	}
}
