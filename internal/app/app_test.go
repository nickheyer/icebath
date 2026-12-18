package app

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/launch"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1/appv1connect"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/harness"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

func TestAttachedWindowSharesLayoutButNotServerLifetime(t *testing.T) {
	a := &App{}
	a.Server(harness.Reach{Profile: "work", Server: "http://127.0.0.1:7433", Local: true})
	if a.own || a.layoutKey() != "work" {
		t.Fatalf("attached own=%v layout=%q", a.own, a.layoutKey())
	}
	a.Server(harness.Reach{Profile: "work"})
	if !a.own || a.layoutKey() != "work" {
		t.Fatalf("hosting own=%v layout=%q", a.own, a.layoutKey())
	}
}

func TestReconnectDuringStartupIsConsumedOnce(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	a := &App{end: cancel}
	a.Reconnect("work")
	moved, ok := context.Cause(ctx).(*Reconnect)
	if !ok || moved.Profile != "work" || a.pendingReconnect != nil {
		t.Fatalf("cause=%v pending=%v", context.Cause(ctx), a.pendingReconnect)
	}
}

// values mocks ConfigServiceClient to return raw JSON values and record requests.
type values struct {
	configv1connect.ConfigServiceClient
	held  map[string]string
	asked []*configv1.ValueRequest
}

func (v *values) Value(_ context.Context, request *configv1.ValueRequest) (*configv1.ValueResponse, error) {
	v.asked = append(v.asked, request)
	json, ok := v.held[request.GetKey()]
	return &configv1.ValueResponse{Found: ok, Json: json}, nil
}

// TestTheAppStartsWithValuesInUse verifies that Used requests raw resolved settings and started, On, and Shown parse all supported forms.
func TestTheAppStartsWithValuesInUse(t *testing.T) {
	settings := &values{held: map[string]string{appconfig.Style: `"midnight"`, appconfig.Keys: `{"palette":["ctrl+k","ctrl+p"]}`,
		appconfig.FrameRate: "true", appconfig.FrameLog: `"true"`, appconfig.FrameLogFloor: "5",
		appconfig.FrameLogFile: `"/tmp/frames.jsonl"`}}
	used, err := Used(t.Context(), settings, appconfig.Style, "work")
	if err != nil || used != `"midnight"` {
		t.Fatalf("Used(style) = %q, %v", used, err)
	}
	if asked := settings.asked[0]; !asked.GetRaw() || asked.GetProfile() != "work" || asked.GetKey() != appconfig.Style {
		t.Fatalf("unexpected ValueRequest: %v", asked)
	}
	if used, err := Used(t.Context(), settings, "app.nothing", ""); err != nil || used != "null" {
		t.Fatalf("Used(unset) = %q, %v", used, err)
	}
	var options tui.Options
	if err := started(func(key string) (string, error) { return Used(t.Context(), settings, key, "") }, &options); err != nil {
		t.Fatal(err)
	}
	keys := map[string][]string{"palette": {"ctrl+k", "ctrl+p"}}
	if options.Style != "midnight" || !reflect.DeepEqual(options.Keys, keys) || !options.FrameRate || !options.FrameLog ||
		options.FrameLogFloor != 5*time.Millisecond || options.FrameLogFile != "/tmp/frames.jsonl" {
		t.Fatalf("unexpected startup options: %+v", options)
	}
	for _, asked := range settings.asked {
		if !asked.GetRaw() {
			t.Fatalf("expected raw request for %s", asked.GetKey())
		}
	}
	// On parses boolean literals and stringified booleans identically to server config parsing.
	for value, on := range map[string]bool{"true": true, `"true"`: true, "false": false, `"false"`: false, `"1"`: true, "null": false} {
		if On(value) != on {
			t.Errorf("On(%s) = %v, want %v", value, !on, on)
		}
	}
	// Shown detects unexpanded ${VAR} placeholders and masked secret markers that require re-fetching via Used.
	for value, shown := range map[string]bool{`"${SHELL}"`: true, `"run ${env:TOOL} now"`: true, `"` + config.Hidden + `"`: true,
		`"/bin/zsh"`: false, "5": false, `"$HOME"`: false} {
		if Shown(value) != shown {
			t.Errorf("Shown(%s) = %v, want %v", value, !shown, shown)
		}
	}
}

type closerRegistrant struct {
	closes int
}

func (c *closerRegistrant) Screens(*connect.Client) []tui.Screen { return nil }

func (c *closerRegistrant) Close() error {
	c.closes++
	return nil
}

func TestAppCloseRepeatsForCloserRegistrants(t *testing.T) {
	a := New()
	reg := &closerRegistrant{}
	a.Register(reg)
	if err := a.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
	if reg.closes != 2 {
		t.Fatalf("Close() ran %d times, want 2", reg.closes)
	}
}

type configServiceStub struct {
	configv1connect.UnimplementedConfigServiceHandler
	failKey string
	failErr error
}

func (s *configServiceStub) Value(_ context.Context, req *configv1.ValueRequest) (*configv1.ValueResponse, error) {
	if s.failKey != "" && req.GetKey() == s.failKey {
		return nil, s.failErr
	}
	if req.GetKey() == appconfig.FrameLogFloor {
		return &configv1.ValueResponse{Found: true, Json: "16"}, nil
	}
	return &configv1.ValueResponse{Found: false}, nil
}

type appServiceStub struct {
	appv1connect.UnimplementedAppServiceHandler
}

func (appServiceStub) Skins(context.Context, *appv1.SkinsRequest) (*appv1.SkinsResponse, error) {
	return &appv1.SkinsResponse{}, nil
}

func testAppConn(cfgHandler configv1connect.ConfigServiceHandler) *connect.Client {
	services := connect.NewServer()
	configv1connect.RegisterConfigServiceHandler(services, cfgHandler)
	appv1connect.RegisterAppServiceHandler(services, appServiceStub{})
	return connect.NewClient(connectinprocess.New(services))
}

type partingRegistrant struct {
	lines []string
}

func (p partingRegistrant) Screens(*connect.Client) []tui.Screen { return nil }
func (p partingRegistrant) Parting(context.Context, bool) []string {
	return p.lines
}

type recordingPane struct {
	key   string
	ended int
}

func (p *recordingPane) Key() string   { return p.key }
func (p *recordingPane) Title() string { return p.key }
func (p *recordingPane) Init() tea.Cmd { return nil }
func (p *recordingPane) View(int, int) string {
	return p.key
}

func (p *recordingPane) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	if _, ok := msg.(wm.EndedMsg); ok {
		p.ended++
	}
	return p, nil
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	done := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(r)
		r.Close()
		done <- string(data)
	}()
	fn()
	w.Close()
	return <-done
}

func TestAppRunPartingAndReconnectOnContextCause(t *testing.T) {
	t.Run("plain cancel cause prints parting summary and returns nil", func(t *testing.T) {
		prev := runWindow
		t.Cleanup(func() { runWindow = prev })

		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		runWindow = func(_ context.Context, _ []tui.Screen, _ tui.Options) error {
			cancel(errors.New("stop"))
			return nil
		}

		a := New()
		a.Register(partingRegistrant{lines: []string{"Saved 3 chats."}})
		conn := testAppConn(&configServiceStub{})

		var runErr error
		out := captureStdout(t, func() {
			runErr = a.Run(ctx, conn)
		})
		if runErr != nil {
			t.Fatalf("Run() = %v, want nil", runErr)
		}
		if !strings.Contains(out, "Saved 3 chats.") {
			t.Fatalf("stdout = %q, want parting summary", out)
		}
	})

	t.Run("Reconnect cause skips parting summary and returns *Reconnect", func(t *testing.T) {
		prev := runWindow
		t.Cleanup(func() { runWindow = prev })

		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		runWindow = func(_ context.Context, _ []tui.Screen, _ tui.Options) error {
			cancel(&Reconnect{Profile: "work"})
			return nil
		}

		a := New()
		a.Register(partingRegistrant{lines: []string{"Should not print."}})
		conn := testAppConn(&configServiceStub{})

		var runErr error
		out := captureStdout(t, func() {
			runErr = a.Run(ctx, conn)
		})
		again, ok := errors.AsType[*Reconnect](runErr)
		if !ok || again.Profile != "work" {
			t.Fatalf("Run() = %v, want *Reconnect{Profile: \"work\"}", runErr)
		}
		if strings.Contains(out, "Should not print.") {
			t.Fatalf("stdout unexpectedly printed parting summary on reconnect: %q", out)
		}
	})
}

func TestRunDiscardsCarriedPanesWhenItFailsBeforeTheWindow(t *testing.T) {
	a := New()
	pane := &recordingPane{key: "terminal:1"}
	a.carried = &wm.Layout{Workspaces: []wm.WorkspaceLayout{{ID: "1", Tiles: []wm.TileLayout{{Key: "terminal:1"}}}}}
	a.panes = map[string]wm.Card{"terminal:1": pane}

	wantErr := connect.NewError(connect.CodeUnavailable, "config unavailable")
	conn := testAppConn(&configServiceStub{
		failKey: appconfig.TerminalResume,
		failErr: wantErr,
	})

	err := a.Run(t.Context(), conn)
	if err == nil || !strings.Contains(err.Error(), "config unavailable") {
		t.Fatalf("Run() error = %v, want %v", err, wantErr)
	}
	if pane.ended != 1 {
		t.Fatalf("carried pane received %d EndedMsg, want 1", pane.ended)
	}
}

func TestUnseatedAppDoesNotPersistToWorkingDir(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	a := New()
	a.home = "work"
	if got := a.windows(); got != nil {
		t.Fatalf("windows() = %+v, want nil", got)
	}
	a.keepWindows(wm.Layout{Workspaces: []wm.WorkspaceLayout{{ID: "1"}}})
	if got := a.background(); got != "" {
		t.Fatalf("background() = %q, want empty", got)
	}
	a.rememberBackground(true)
	a.rememberGraphics(gfx.Report{Terminal: "test"})

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("unseated app created files in working directory: %v", entries)
	}

	// Pre-existing files in the working directory are not read either.
	if err := os.WriteFile(filepath.Join(dir, layoutsFile), []byte(`{"work":{"workspaces":[{"id":"1"}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, backgroundsFile), []byte(`{"`+terminalName()+`":"dark"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := a.windows(); got != nil {
		t.Fatalf("windows() read working-directory file: %+v", got)
	}
	if got := a.background(); got != "" {
		t.Fatalf("background() read working-directory file: %q", got)
	}
}

func TestWindowsLayoutScopesWorkspacesByLaunchFolder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, layoutsFile)
	realmDir := filepath.Join(dir, "realm")
	icebathDir := filepath.Join(dir, "icebath")

	// Legacy unscoped workspaces under "default" must not reopen inside an unrelated launch folder.
	legacy := `{"default":{"ratio":0.6,"mode":"dwindle","main":2,"recent":["open.sessions"],"workspaces":[{"id":"1","tiles":[{"key":"old-realm"}]}]}}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	icebath := &App{home: "default", folder: icebathDir}
	loaded := loadWindows(path, icebath.layoutKey(), icebath.spaceLayoutKey())
	if loaded == nil {
		t.Fatal("loadWindows returned nil, want global preferences")
	}
	if len(loaded.Workspaces) != 0 {
		t.Fatalf("unrelated folder inherited legacy workspaces: %+v", loaded.Workspaces)
	}
	if loaded.Ratio != 0.6 || loaded.Mode != "dwindle" || loaded.Main != 2 {
		t.Fatalf("global preferences were not preserved: %+v", loaded)
	}

	// Saving in realm stores workspaces only under realm's key while updating shared global preferences.
	realm := &App{home: "default", folder: realmDir}
	realmLayout := wm.Layout{
		Ratio:      0.55,
		Mode:       "tile",
		Main:       1,
		Recent:     []string{"open.chat"},
		Workspaces: []wm.WorkspaceLayout{{ID: "1", Tiles: []wm.TileLayout{{Key: "realm-session"}}}},
	}
	saveWindows(path, realm.layoutKey(), realm.spaceLayoutKey(), realmLayout)

	gotIcebath := loadWindows(path, icebath.layoutKey(), icebath.spaceLayoutKey())
	if gotIcebath == nil || len(gotIcebath.Workspaces) != 0 {
		t.Fatalf("icebath folder saw realm workspaces: %+v", gotIcebath)
	}
	if gotIcebath.Ratio != 0.55 || gotIcebath.Mode != "tile" {
		t.Fatalf("icebath folder missed updated preferences: %+v", gotIcebath)
	}

	gotRealm := loadWindows(path, realm.layoutKey(), realm.spaceLayoutKey())
	if gotRealm == nil || len(gotRealm.Workspaces) != 1 || gotRealm.Workspaces[0].Tiles[0].Key != "realm-session" {
		t.Fatalf("realm folder did not restore its own workspaces: %+v", gotRealm)
	}

	// Remote runs do not scope workspace keys by local directory.
	remote := &App{home: "default", started: "http://remote.example:7433", away: true, folder: icebathDir}
	if got, want := remote.spaceLayoutKey(), remote.layoutKey(); got != want {
		t.Fatalf("remote spaceLayoutKey() = %q, want %q", got, want)
	}
}

func TestAppRunPassesLaunchFolderToOptions(t *testing.T) {
	prev := runWindow
	t.Cleanup(func() { runWindow = prev })

	wantDir := t.TempDir()
	var gotDir string
	runWindow = func(_ context.Context, _ []tui.Screen, options tui.Options) error {
		gotDir = options.Directory
		return nil
	}

	a := New()
	ctx := launch.WithFolder(t.Context(), wantDir)
	if err := a.Run(ctx, testAppConn(&configServiceStub{})); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if gotDir != wantDir {
		t.Fatalf("options.Directory = %q, want %q", gotDir, wantDir)
	}
}
