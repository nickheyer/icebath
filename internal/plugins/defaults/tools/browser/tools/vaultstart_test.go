package tools

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/vault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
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

// TestInsertRefusalNamesEachMovement verifies that both supervisor movement codes map to their tool error and message, and that any
// other code is unknown.
func TestInsertRefusalNamesEachMovement(t *testing.T) {
	t.Parallel()
	if kind, message, known := insertRefusal("session_changed"); !known || kind != "supervisor_required" || message != movedWhileTyping {
		t.Errorf("session_changed = %q, %q, %v", kind, message, known)
	}
	kind, message, known := insertRefusal("document_changed")
	if want := "The page navigated after the focus check, before the value could be typed. Nothing further was typed. Retry once the page " +
		"settles."; !known || kind != "page_navigated" || message != want {
		t.Errorf("document_changed = %q, %q, %v", kind, message, known)
	}
	if kind, message, known := insertRefusal("frame_detached"); known || kind != "" || message != "" {
		t.Errorf("an unknown code = %q, %q, %v, want nothing known", kind, message, known)
	}
}

// TestProductsCarryTheirInstallNames verifies the display title of every known browser and the Flatpak and Snap places each one
// installs its user data under.
func TestProductsCarryTheirInstallNames(t *testing.T) {
	t.Parallel()
	titles := map[string]string{"chrome": "Google Chrome", "chromium": "Chromium", "brave": "Brave", "brave-origin": "Brave Origin",
		"edge": "Microsoft Edge"}
	flatpaks := map[string]string{"chrome": "com.google.Chrome", "chromium": "org.chromium.Chromium", "brave": "com.brave.Browser",
		"edge": "com.microsoft.Edge"}
	snaps := map[string][]string{"chromium": {"snap", "chromium", "common", "chromium"},
		"brave": {"snap", "brave", "current", ".config", "BraveSoftware", "Brave-Browser"}}
	for _, p := range products {
		if got := productTitle(p.key); got != titles[p.key] || got == "" {
			t.Errorf("productTitle(%q) = %q, want %q", p.key, got, titles[p.key])
		}
		if got := flatpakID(p.key); got != flatpaks[p.key] {
			t.Errorf("flatpakID(%q) = %q, want %q", p.key, got, flatpaks[p.key])
		}
		if got := snapProfile(p.key); !slices.Equal(got, snaps[p.key]) {
			t.Errorf("snapProfile(%q) = %q, want %q", p.key, got, snaps[p.key])
		}
	}
	if productTitle("netscape") != "" || flatpakID("netscape") != "" || snapProfile("netscape") != nil {
		t.Error("an unknown browser has a title, Flatpak ID or Snap place")
	}
}

// TestHTTPSHandlerTakesTheRoleBundle verifies that httpsHandler returns the bundle ID the HTTPS handler entry gives a role, skipping the
// "-" roles inside its preferred versions, and returns "" for a dump without an HTTPS entry.
func TestHTTPSHandlerTakesTheRoleBundle(t *testing.T) {
	t.Parallel()
	dump := `(
        {
        LSHandlerRoleAll = "org.chromium.chromium";
        LSHandlerURLScheme = http;
    },
        {
        LSHandlerPreferredVersions =         {
            LSHandlerRoleAll = "-";
        };
        LSHandlerRoleAll = "com.google.Chrome";
        LSHandlerURLScheme = https;
    }
)`
	if got := httpsHandler(dump); got != "com.google.chrome" {
		t.Errorf("httpsHandler = %q, want com.google.chrome", got)
	}
	if got := httpsHandler(`({ LSHandlerRoleViewer = "com.brave.browser"; LSHandlerURLScheme = "https"; })`); got != "com.brave.browser" {
		t.Errorf("httpsHandler with a quoted scheme and a viewer role = %q, want com.brave.browser", got)
	}
	if got := httpsHandler(`({ LSHandlerRoleAll = "com.google.chrome"; LSHandlerURLScheme = http; })`); got != "" {
		t.Errorf("httpsHandler without an HTTPS entry = %q, want an empty bundle ID", got)
	}
}

// TestLocalStateIsReadAndKept verifies that a Local State file is read for its last used profile and profile names, and that once the
// file has settled it is kept and read back from the cache unchanged.
func TestLocalStateIsReadAndKept(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	path := filepath.Join(src, "Local State")
	body := `{"profile":{"last_used":"Profile 1","info_cache":{"Default":{"name":"Personal"},"Profile 1":{"name":"Work"}}}}`
	if err := os.WriteFile(path, []byte("\xef\xbb\xbf"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"Default": "Personal", "Profile 1": "Work"}
	if state := readLocalState(src); state.last != "Profile 1" || !reflect.DeepEqual(state.names, want) {
		t.Fatalf("readLocalState = %q, %v", state.last, state.names)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if _, settled := fsx.Settled(path); settled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the Local State file never settled")
		}
	}
	first := readLocalState(src)
	localStates.mu.Lock()
	kept, ok := localStates.read[path]
	localStates.mu.Unlock()
	if !ok || !reflect.DeepEqual(kept, first) || first.last != "Profile 1" || !reflect.DeepEqual(first.names, want) {
		t.Fatalf("settled Local State read as %+v and kept as %+v (%v)", first, kept, ok)
	}
	if again := readLocalState(src); !reflect.DeepEqual(again, first) {
		t.Errorf("Local State read back as %+v, want %+v", again, first)
	}
}
