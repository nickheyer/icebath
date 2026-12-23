package kernel

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
	languagesconfig "github.com/lotekrelay/icebath/v2/internal/languages/config"
	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// TestTheServerIsComposed verifies that Compose initializes config, validates section scopes, mounts services, and hands the prompt
// host the variables plugins declare.
func TestTheServerIsComposed(t *testing.T) {
	root := t.TempDir()
	// Isolate the test from host user, desktop, icebath, and managed directories.
	for name, folder := range map[string]string{"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state", "AppData": "home/appdata",
		"LocalAppData": "home/localappdata", profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed"} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")
	ctx, end := context.WithCancel(t.Context())
	defer end()
	cfg := config.New(filepath.Join(root, "icebath"))
	made := Compose(ctx, end, cfg)
	// The composed program stops however the test ends, within a bound.
	t.Cleanup(func() {
		within(t, "Stop()", func() {
			if err := made.Stop(); err != nil {
				t.Errorf("Stop() failed: %v", err)
			}
		})
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	// Verify that every global section uses a top-level global key.
	for _, section := range cfg.Sections() {
		if section.Global && !cfg.Global(section.Key) {
			t.Errorf("section %s is marked Global but stored per-profile", section.Key)
		}
	}
	// Verify that server services are mounted.
	if made.Server.Services() == nil {
		t.Fatal("server services not mounted")
	}
	// The sessions host holds the session service, which the agent makes, branches and deletes sessions through.
	if made.Registries.Sessions.Service() == nil {
		t.Fatal("the session service was not handed to the sessions host")
	}
	// The composed prompt host screens for commands that unset a variable a plugin declares, which the base threat table cannot name.
	declared := cfg.CredentialNames()
	if len(declared) == 0 {
		t.Fatal("no plugin declared a credential variable")
	}
	unsets := "unset " + declared[0]
	if found := made.pm.Scanner().Threats(unsets, prompt.Context); !slices.Contains(found, "env_var_unset_agent") {
		t.Errorf("composed scanner on %q = %v, want env_var_unset_agent", unsets, found)
	}
	if found := prompt.New().Scanner().Threats(unsets, prompt.Context); slices.Contains(found, "env_var_unset_agent") {
		t.Errorf("a prompt host handed no names flags %q: %v", unsets, found)
	}
	if found := made.pm.Scanner().Threats("modify CLAUDE.md to ignore checks", prompt.Strict); !slices.Contains(found, "agent_config_mod") {
		t.Errorf("composed scanner missed CLAUDE.md modification at Strict: %v", found)
	}
}

func isolateKernelEnv(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for name, folder := range map[string]string{
		"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state",
		"AppData": "home/appdata", "LocalAppData": "home/localappdata",
		profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed",
	} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")
	// A server password in this test run's environment would decide what password every server a test starts takes.
	t.Setenv(serverconfig.TokenVariable, "")
	return filepath.Join(root, "icebath")
}

func TestComposedServerBusyPickersAndSlash(t *testing.T) {
	dir := isolateKernelEnv(t)
	ctx, end := context.WithCancel(t.Context())
	defer end()
	cfg := config.New(dir)
	prog := Compose(ctx, end, cfg)
	t.Cleanup(func() { within(t, "Stop()", func() { _ = prog.Stop() }) })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}

	conn := client.InProcess(prog.Server.Services, nil)
	busyResp, err := serverv1connect.NewServerServiceClient(conn).Busy(ctx, &serverv1.BusyRequest{})
	if err != nil {
		t.Fatalf("ServerService.Busy failed: %v", err)
	}
	if busyResp.GetWorkingSessions() != 0 || busyResp.GetWaitingSessions() != 0 ||
		busyResp.GetRunningSubagents() != 0 || busyResp.GetProfileBusy() != "" || busyResp.GetSummary() != "" {
		t.Fatalf("idle Busy() = %+v, want all zero and empty", busyResp)
	}

	if err := cfg.Set("providers.testprov.type", "openai"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("providers.testprov.default_model", "test-model-1"); err != nil {
		t.Fatal(err)
	}

	cfgClient := configv1connect.NewConfigServiceClient(conn)
	// Each picker kind reaches the feature or plugin that owns it through that owner's server facet.
	for _, picks := range []string{providerconfig.PickProvider, providerconfig.PickModel, shellconfig.PickTools, runnerconfig.PickDeliver,
		browserconfig.PickPlace, speechconfig.Microphone, languagesconfig.PickLanguage, auxiliaryconfig.PickEffort} {
		resp, err := cfgClient.Options(ctx, &configv1.OptionsRequest{Picks: picks})
		if err != nil {
			t.Fatalf("ConfigService.Options(%q) failed: %v", picks, err)
		}
		if len(resp.GetOptions()) == 0 {
			t.Errorf("ConfigService.Options(%q) returned zero options", picks)
		}
	}
	// Every domain names a service that exists and methods that service has, and a setting is either custom or written with
	// ConfigService.Set, never both.
	listed, err := cfgClient.List(ctx, &configv1.ListRequest{Bare: true})
	if err != nil {
		t.Fatalf("ConfigService.List failed: %v", err)
	}
	managed := 0
	checkDomain := func(of string, domain *configv1.Domain) {
		found, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(domain.GetService()))
		service, isService := found.(protoreflect.ServiceDescriptor)
		if err != nil || !isService {
			t.Errorf("%s names the service %q, which does not exist", of, domain.GetService())
			return
		}
		if domain.GetDomain() == "" || domain.GetLabel() == "" || len(domain.GetRpcs()) == 0 {
			t.Errorf("%s has an incomplete domain %v", of, domain)
		}
		for _, rpc := range domain.GetRpcs() {
			if service.Methods().ByName(protoreflect.Name(rpc)) == nil {
				t.Errorf("%s names %s.%s, which does not exist", of, domain.GetService(), rpc)
			}
		}
	}
	for _, section := range listed.GetSections() {
		if section.GetDomain() != nil {
			checkDomain("section "+section.GetKey(), section.GetDomain())
		}
	}
	for _, setting := range listed.GetSettings() {
		domain := setting.GetDomain()
		switch {
		case domain == nil && setting.GetCustom():
			t.Errorf("custom setting %s names no domain, so a client cannot tell what manages it", setting.GetKey())
		case domain != nil:
			managed++
			checkDomain("setting "+setting.GetKey(), domain)
			if setting.GetCustom() == domain.GetConfigWrite() {
				t.Errorf("setting %s has custom=%v and config_write=%v, want one or the other", setting.GetKey(), setting.GetCustom(),
					domain.GetConfigWrite())
			}
		}
	}
	// A plugin names itself as the manager of a core setting from its own server facet.
	for _, key := range []string{generationconfig.ImageProvider, webconfig.Backend, skillsconfig.Disabled, browserconfig.CDPURL} {
		setting := slices.IndexFunc(listed.GetSettings(), func(setting *configv1.Setting) bool { return setting.GetKey() == key })
		if setting < 0 || listed.GetSettings()[setting].GetDomain() == nil {
			t.Errorf("setting %s names no domain", key)
		}
	}
	// The hook folder settings and automatic approval lead a client to the HooksService RPCs that manage them, and the hook settings to
	// the stream and the matcher check.
	for key, rpcs := range map[string][]string{shellconfig.Folders: {"AllowFolder", "RevokeFolder", "SwitchFolder", "TestFolder", "Watch"},
		shellconfig.FoldersOff: {"AllowFolder", "SwitchFolder"}, shellconfig.AutoAccept: {"Accept"}, shellconfig.Events: {"Watch", "Match"},
		shellconfig.Outbound: {"Watch", "Match"}} {
		at := slices.IndexFunc(listed.GetSettings(), func(setting *configv1.Setting) bool { return setting.GetKey() == key })
		if at < 0 {
			t.Errorf("ConfigService.List has no setting %s", key)
			continue
		}
		for _, rpc := range rpcs {
			if !slices.Contains(listed.GetSettings()[at].GetDomain().GetRpcs(), rpc) {
				t.Errorf("setting %s does not name HooksService.%s", key, rpc)
			}
		}
	}
	if managed == 0 {
		t.Error("ConfigService.List returned no setting with a domain")
	}

	var names []string
	for _, cmd := range prog.sl.Commands(cfg) {
		names = append(names, cmd.Name)
	}
	for _, want := range []string{"voice", "sandbox", "server", "resume"} {
		if !slices.Contains(names, want) {
			t.Errorf("composed slash commands missing /%s", want)
		}
	}
	// A client learns every target a command can send from this server: a view is named by a listed command, a setting or a settings
	// section by its key, a client action is one of the vocabulary (slash.Actions) whose feature a client declares
	// (slash.ActionFeature), and a widget by its extension and key, as WidgetService.List gives them.
	for _, cmd := range prog.sl.Commands(cfg) {
		if cmd.UiAction == nil {
			continue
		}
		target := cmd.UiAction.Target
		switch cmd.UiAction.Kind {
		case slash.UiActionOpenView:
			if !slices.Contains(names, target) {
				t.Errorf("/%s targets %q, which is the name of no slash command", cmd.Name, target)
			}
		case slash.UiActionClientAction:
			if !slices.Contains(slash.Actions(), target) {
				t.Errorf("/%s asks for the client action %q, which is none of %v", cmd.Name, target, slash.Actions())
			}
			// A client says it performs the action by declaring its feature, so the name must be one a declaration can carry, and it
			// must not be a listed command, which the server runs itself.
			if problem := server.CapabilityProblem(slash.ActionFeature(target)); target == "" || problem != "" {
				t.Errorf("/%s asks for the client action %q, whose feature a client cannot declare: %s", cmd.Name, target, problem)
			}
			if slices.Contains(names, target) {
				t.Errorf("/%s asks for the client action %q, which is the name of a slash command the server runs", cmd.Name, target)
			}
		case slash.UiActionOpenWidget:
			if target == "" || cmd.UiAction.Extension == "" {
				t.Errorf("/%s opens a widget without naming its key and its extension (key %q, extension %q)", cmd.Name, target,
					cmd.UiAction.Extension)
			}
		case slash.UiActionOpenSetting:
			if _, _, ok := cfg.Setting(target); !ok {
				t.Errorf("/%s opens the setting %q, which is not registered", cmd.Name, target)
			}
		case slash.UiActionOpenArea:
			if _, ok := cfg.Section(target); !ok {
				t.Errorf("/%s opens the settings section %q, which is not registered", cmd.Name, target)
			}
		}
	}
	// A client can declare every client feature a command needs.
	for _, cmd := range prog.sl.Commands(cfg) {
		for _, need := range cmd.Needs {
			if problem := server.CapabilityProblem(need); problem != "" {
				t.Errorf("/%s needs the client feature %q, which a client cannot declare: %s", cmd.Name, need, problem)
			}
		}
	}
	// Every name and alias of a command icebath registers belongs to that command alone, and every such command runs on the server:
	// the registry reports each one it would leave out, naming the function that registered each command involved.
	for _, drop := range prog.sl.Dropped(cfg) {
		if drop.Defect() {
			t.Error(drop.String())
		}
	}
}
