package tools

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/vault"
)

// counted counts the starts a Starter registrant hears of, by tool call ID.
type counted map[string]int

func (c counted) Tools() []tools.Def { return nil }

func (c counted) Starting(_ context.Context, call *tools.Call) { c[call.ToolCallID]++ }

// answering returns a Clarify that answers every prompt with fields and outcome.
func answering(fields map[string][]string, outcome string) func(context.Context, []tools.Question) (tools.Reply, error) {
	return func(context.Context, []tools.Question) (tools.Reply, error) {
		return tools.Reply{Answers: fields, Outcome: outcome}, nil
	}
}

// TestVaultStartsOnlyOnceTheUserAnswered runs browser_vault save_login on a page showing a login form, once with the user dismissing
// the prompt and once with the user giving a login, and list, which asks nothing. It checks that a Starter hears of the dismissed call
// never and of the other two exactly once, and that only the answered call saves a login.
func TestVaultStartsOnlyOnceTheUserAnswered(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir).In("default")
	pages := &browser.Browser{}
	pages.Register(browser.Declared{Holders: []browser.Page{{Name: "page-a", Title: "Page A",
		Has: func(*config.Config, string) bool { return true },
		Evaluate: func(_ context.Context, _ *config.Config, _, script string, _ bool) (any, error) {
			if script == "window.location.href" {
				return "https://example.test/login", nil
			}
			return nil, nil
		}}}})
	r := &registrant{config: cfg, browser: pages, vault: vault.New(cfg)}
	heard := counted{}
	registry := &tools.Registry{}
	registry.Register(heard)
	def := tools.Def{Name: "browser_vault", Starts: true, Handler: r.vaultTool}
	run := func(id, action string, clarify func(context.Context, []tools.Question) (tools.Reply, error)) {
		registry.Whole(t.Context(), def, &tools.Call{Name: def.Name, ToolCallID: id, SessionID: "sess-1", Args: map[string]any{"action": action},
			Env: &tools.Env{Config: cfg, Clarify: clarify}})
	}
	saved := func() int {
		items, err := r.vault.Store(cfg).Items()
		if err != nil {
			return 0
		}
		return len(items)
	}
	run("call-dismissed", "save_login", answering(nil, tools.Cancelled))
	if heard["call-dismissed"] != 0 || saved() != 0 {
		t.Fatalf("dismissed save_login: heard %d starts and saved %d logins, want none of either", heard["call-dismissed"], saved())
	}
	run("call-answered", "save_login", answering(map[string][]string{"identifier": {"user-a@example.test"}, "password": {"synthetic-pass"}},
		tools.Submitted))
	if heard["call-answered"] != 1 || saved() != 1 {
		t.Fatalf("answered save_login: heard %d starts and saved %d logins, want one of each", heard["call-answered"], saved())
	}
	run("call-list", "list", nil)
	if heard["call-list"] != 1 {
		t.Fatalf("list: heard %d starts, want 1", heard["call-list"])
	}
}
