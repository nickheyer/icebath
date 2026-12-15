package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// values mocks ConfigServiceClient Value calls, returning raw profile values when Raw is true.
type values struct {
	configv1connect.ConfigServiceClient
	held map[string]string
}

func (v values) Value(_ context.Context, request *configv1.ValueRequest) (*configv1.ValueResponse, error) {
	if !request.GetRaw() {
		return &configv1.ValueResponse{Found: true, Json: `"${SHOWN}"`}, nil
	}
	json, ok := v.held[request.GetProfile()+" "+request.GetKey()]
	return &configv1.ValueResponse{Found: ok, Json: json}, nil
}

// Verify followedOf returns resolved setting values for the target profile when switching screens.
func TestSwitchedScreensHearValuesInUse(t *testing.T) {
	settings := values{held: map[string]string{"work terminal.shell": `"/bin/zsh"`, "home terminal.shell": `"/bin/bash"`,
		"work terminal.scrollback": "5000"}}
	got := followedOf(t.Context(), settings, []string{"terminal.shell", "terminal.scrollback"}, "work")
	if want := map[string]string{"terminal.shell": `"/bin/zsh"`, "terminal.scrollback": "5000"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("followedOf() = %v, want %v", got, want)
	}
}

type fakeProfileClient struct {
	profilev1connect.ProfileServiceClient
	rows       []*profilev1.Profile
	aliases    []*profilev1.ShellAlias
	aliasesErr error
	aliasCalls []*profilev1.AliasRequest
}

func (f *fakeProfileClient) List(context.Context, *profilev1.ListRequest) (*profilev1.ListResponse, error) {
	return &profilev1.ListResponse{Profiles: f.rows, Active: "default"}, nil
}

func (f *fakeProfileClient) Aliases(context.Context, *profilev1.AliasesRequest) (*profilev1.AliasesResponse, error) {
	if f.aliasesErr != nil {
		return nil, f.aliasesErr
	}
	return &profilev1.AliasesResponse{Aliases: f.aliases}, nil
}

func (f *fakeProfileClient) Alias(_ context.Context, req *profilev1.AliasRequest) (*profilev1.AliasResponse, error) {
	f.aliasCalls = append(f.aliasCalls, req)
	name := req.GetAlias()
	if name == "" {
		name = req.GetName()
	}
	return &profilev1.AliasResponse{Alias: name, Removed: req.GetRemove(), Note: "Updated " + name + "."}, nil
}

func (f *fakeProfileClient) Create(_ context.Context, req *profilev1.CreateRequest) (*profilev1.CreateResponse, error) {
	return &profilev1.CreateResponse{Profile: &profilev1.Profile{Name: req.GetName()}}, nil
}

func (f *fakeProfileClient) Import(_ context.Context, req *profilev1.ImportRequest) (*profilev1.ImportResponse, error) {
	return &profilev1.ImportResponse{Name: req.GetName(), Path: "/srv/profiles/" + req.GetName()}, nil
}

func (f *fakeProfileClient) Install(_ context.Context, req *profilev1.InstallRequest) (*profilev1.InstallResponse, error) {
	name := req.GetName()
	if name == "" {
		name = "dist"
	}
	return &profilev1.InstallResponse{Plan: &profilev1.Plan{
		Target:   "/srv/profiles/" + name,
		Manifest: &profilev1.Manifest{Name: name, Version: "1.0.0"},
	}}, nil
}

func expandCmd(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if msg == nil {
		return nil
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, sub := range batch {
			out = append(out, expandCmd(sub)...)
		}
		return out
	}
	return []tea.Msg{msg}
}

func runAsync(t *testing.T, cmd tea.Cmd) []tea.Msg {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected non-nil async cmd")
	}
	msg := cmd()
	fn := reflect.ValueOf(msg)
	if !fn.IsValid() || fn.Kind() != reflect.Func {
		t.Fatalf("expected async apply closure, got %T", msg)
	}
	results := fn.Call(nil)
	if len(results) != 1 || results[0].IsNil() {
		return nil
	}
	next, ok := results[0].Interface().(tea.Cmd)
	if !ok {
		t.Fatalf("expected tea.Cmd from closure, got %T", results[0].Interface())
	}
	return expandCmd(next)
}

func testProfilesApp(t *testing.T, svc *fakeProfileClient) *profiles {
	t.Helper()
	var kit *tui.Kit
	if _, err := tui.New(t.Context(), []tui.Screen{{
		ID: "probe",
		Follows: map[string]func(*tui.Kit, string) tea.Cmd{
			"probe": func(k *tui.Kit, _ string) tea.Cmd {
				kit = k
				return nil
			},
		},
	}}, tui.Options{Settings: map[string]string{"probe": "1"}}); err != nil {
		t.Fatalf("tui.New: %v", err)
	}
	list := cards.NewList(kit.Env, cards.ListSpec{Columns: []render.Column{{}}})
	hub := cards.NewHub(kit.Env, Screen, list, func() (int, int) { return 100, 40 })
	return &profiles{kit: kit, hub: hub, list: list, service: svc, aliases: map[string][]*profilev1.ShellAlias{}}
}

func TestShellRowAndToggleUseServiceRPCs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	work := &profilev1.Profile{Name: "work", Path: "/srv/profiles/work"}
	idle := &profilev1.Profile{Name: "idle", Path: "/srv/profiles/idle"}
	svc := &fakeProfileClient{
		rows: []*profilev1.Profile{work, idle},
		aliases: []*profilev1.ShellAlias{
			{Alias: "work", Profile: "work", Path: "/srv/.local/bin/work"},
			{Alias: "w2", Profile: "work", Path: "/srv/.local/bin/w2"},
		},
	}
	p := testProfilesApp(t, svc)
	runAsync(t, p.load(nil))

	if got := p.pageCells(work, rowShell, theme.Plain())[2]; got != "On" {
		t.Fatalf("work shell row = %q, want On", got)
	}
	if got := p.pageCells(idle, rowShell, theme.Plain())[2]; got != "Off" {
		t.Fatalf("idle shell row = %q, want Off", got)
	}

	// Toggling off removes every command for work via Alias{Remove: true}.
	runAsync(t, p.shell(work))
	if len(svc.aliasCalls) != 2 {
		t.Fatalf("alias calls when toggling off = %d, want 2", len(svc.aliasCalls))
	}
	var removed []string
	for _, req := range svc.aliasCalls {
		if req.GetName() != "work" || !req.GetRemove() {
			t.Fatalf("unexpected remove call: %+v", req)
		}
		removed = append(removed, req.GetAlias())
	}
	if !slices.Equal(removed, []string{"work", "w2"}) {
		t.Fatalf("removed aliases = %v, want [work w2]", removed)
	}

	// Toggling on when no alias exists creates the profile's default command.
	svc.aliasCalls = nil
	p.aliases["work"] = nil
	runAsync(t, p.shell(work))
	if len(svc.aliasCalls) != 1 || svc.aliasCalls[0].GetName() != "work" || svc.aliasCalls[0].GetRemove() {
		t.Fatalf("alias calls when toggling on = %+v, want single add for work", svc.aliasCalls)
	}
}

func TestCreateImportInstallCallAliasRPCAndLeaveHomeEmpty(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	svc := &fakeProfileClient{}
	p := testProfilesApp(t, svc)

	// Create calls Alias on the service.
	flow := p.kit.Flow(p.hub, "Add a profile")
	runAsync(t, p.create(flow, &adding{name: "alpha", start: startNothing}, false, false))
	if len(svc.aliasCalls) != 1 || svc.aliasCalls[0].GetName() != "alpha" || svc.aliasCalls[0].GetRemove() {
		t.Fatalf("create alias calls = %+v, want [alpha]", svc.aliasCalls)
	}

	// Import calls Alias on the service.
	svc.aliasCalls = nil
	archiveFile := filepath.Join(t.TempDir(), "beta.tar.gz")
	if err := os.WriteFile(archiveFile, []byte("tarball"), 0o600); err != nil {
		t.Fatal(err)
	}
	importFlow := p.kit.Flow(p.hub, "Add a profile")
	_ = p.askFile(importFlow, &adding{name: "beta"})
	top := p.hub.Top()
	if steps, ok := top.(*cards.Steps); ok {
		top = steps.Step()
	}
	form, ok := top.(*cards.Form)
	if !ok {
		t.Fatalf("active step card = %T, want *cards.Form", top)
	}
	form.SetValue("file", archiveFile)
	_, submitCmd := form.Update(wm.ActionMsg{ID: "form.submit"})
	runAsync(t, submitCmd)
	if len(svc.aliasCalls) != 1 || svc.aliasCalls[0].GetName() != "beta" || svc.aliasCalls[0].GetRemove() {
		t.Fatalf("import alias calls = %+v, want [beta]", svc.aliasCalls)
	}

	// Install calls Alias on the service.
	svc.aliasCalls = nil
	installFlow := p.kit.Flow(p.hub, "Add a profile")
	page := p.planPage(installFlow, &profilev1.Plan{
		Target:   "/srv/profiles/gamma",
		Manifest: &profilev1.Manifest{Name: "gamma", Version: "1.0.0"},
	}, "/src/gamma", "gamma")
	_, installCmd := page.Update(wm.ActionMsg{ID: "hub.use"})
	runAsync(t, installCmd)
	if len(svc.aliasCalls) != 1 || svc.aliasCalls[0].GetName() != "gamma" || svc.aliasCalls[0].GetRemove() {
		t.Fatalf("install alias calls = %+v, want [gamma]", svc.aliasCalls)
	}

	// Local HOME must remain completely empty (no local command bin written).
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("temp HOME is not empty after create/import/install: %v", entries)
	}
}

func TestAliasesFailureIsReported(t *testing.T) {
	svc := &fakeProfileClient{
		rows:       []*profilev1.Profile{{Name: "default"}},
		aliasesErr: connect.NewError(connect.CodeInternal, errors.New("bin folder unreadable").Error()),
	}
	p := testProfilesApp(t, svc)
	msgs := runAsync(t, p.load(nil))
	want := wm.Notify("Could not list the shell commands. Bin folder unreadable.", wm.Error)()
	found := false
	for _, msg := range msgs {
		if reflect.DeepEqual(msg, want) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected failure notification %#v in %#v", want, msgs)
	}
}
