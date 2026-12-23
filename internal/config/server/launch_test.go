package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/server"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// launchSections are a shared section whose secret setting names the server password variable, as server.token does, and a section of
// the profile.
var launchSections = config.Sections{
	{Key: "srv", Title: "Server", Global: true, Settings: []config.Setting{
		{Key: "srv.password", Title: "Password", About: "Password a client on another computer connects with.", Default: "", Secret: true,
			Env: []string{config.ServerTokenVariable}},
	}},
	{Key: "net", Title: "Network", Settings: []config.Setting{
		{Key: "net.tries", Title: "Tries", Default: 3, Least: config.Num(1)},
	}},
}

// launchSettings returns the settings of the folder dir with the launch sections, on the default profile.
func launchSettings(t *testing.T, dir string) *config.Config {
	t.Helper()
	cfg := config.New(dir)
	cfg.Register(launchSections)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// launchFixture makes a settings folder with a default profile, with the server password variable and the keys file variable the tests
// save unset, and returns the service over its settings and the folder.
func launchFixture(t *testing.T) (*service, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(config.ServerTokenVariable, "")
	t.Setenv("NET_TOKEN", "")
	if err := os.MkdirAll(filepath.Join(dir, "profiles", "default"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := launchSettings(t, dir)
	return &service{config: cfg, providers: &provider.Registry{}, credentials: &keeper{}}, cfg, dir
}

// The sentence every write of the password setting is refused with while the server's environment gives the password.
const launchLocked = "srv.password can't be changed here. ICEBATH_SERVER_TOKEN in the server's environment sets this. Change or remove it " +
	"there, then start the server again."

// TestALaunchVariableLocksItsSettingOnEveryPath verifies a setting whose variable is a launch variable while the server's environment
// sets it: Get, List and Find say where its value comes from and why it is locked without showing the value, the tree counts it as
// changed, Set, Put, Unset, SetAll and Validate refuse it with config_key_locked and a sentence that names the variable, SetAll puts back
// the keys file variable it saved first, and nothing is saved.
func TestALaunchVariableLocksItsSettingOnEveryPath(t *testing.T) {
	s, cfg, _ := launchFixture(t)
	ctx := context.Background()
	const chosen = "chosen-password-0123456789"
	t.Setenv(config.ServerTokenVariable, chosen)
	got, err := s.Get(ctx, &configv1.GetRequest{Key: "srv.password"})
	if err != nil {
		t.Fatal(err)
	}
	setting := got.GetSetting()
	if setting.GetSource() != configv1.Source_SOURCE_ENVIRONMENT || setting.GetVariable() != config.ServerTokenVariable ||
		setting.GetLocked() != strings.TrimPrefix(launchLocked, "srv.password can't be changed here. ") || !setting.GetChanged() ||
		setting.GetValue() != config.Hidden || strings.Contains(got.String(), chosen) {
		t.Errorf("Get(srv.password) = %v, want the environment, the variable, the lock, changed and the value masked", setting)
	}
	listed, err := s.List(ctx, &configv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(listed.String(), chosen) {
		t.Error("List shows the password the server's environment gives")
	}
	if section := listedSection(t, listed, "srv"); section.GetTotal() != 1 || section.GetChanged() != 1 {
		t.Errorf("section srv counts %d of %d changed, want the locked setting counted and changed", section.GetChanged(), section.GetTotal())
	}
	if password := listedSetting(t, listed, "srv.password"); password.GetLocked() == "" || password.GetSource() != configv1.Source_SOURCE_ENVIRONMENT {
		t.Errorf("List srv.password = %v, want it locked and from the environment", password)
	}
	found, err := s.Find(ctx, &configv1.FindRequest{Query: "password"})
	if err != nil {
		t.Fatal(err)
	}
	if hits := found.GetHits(); len(hits) == 0 || strings.Contains(found.String(), chosen) {
		t.Errorf("Find(password) = %v, want the setting found without its value", hits)
	}

	_, err = s.Set(ctx, &configv1.SetRequest{Key: "srv.password", Value: "'another-password-0123456789'"})
	refusedWith(t, err, connect.CodePermissionDenied, LockedRefusal, launchLocked)
	_, err = s.Set(ctx, &configv1.SetRequest{Key: "srv.password", Value: "null"})
	refusedWith(t, err, connect.CodePermissionDenied, LockedRefusal, launchLocked)
	_, err = s.Put(ctx, &configv1.PutRequest{Key: "srv.password", Value: "another-password-0123456789"})
	refusedWith(t, err, connect.CodePermissionDenied, LockedRefusal, launchLocked)
	_, err = s.Unset(ctx, &configv1.UnsetRequest{Key: "srv.password"})
	refusedWith(t, err, connect.CodePermissionDenied, LockedRefusal, launchLocked)
	_, err = s.SetAll(ctx, &configv1.SetAllRequest{Values: []*configv1.KeyValue{{Key: "NET_TOKEN", Value: "plain-token-value"},
		{Key: "net.tries", Value: "5"}, {Key: "srv.password", Value: "'another-password-0123456789'"}}})
	refusedWith(t, err, connect.CodePermissionDenied, LockedRefusal, launchLocked)
	if _, held := cfg.Dotenv()["NET_TOKEN"]; held || cfg.Stored("net.tries") != nil {
		t.Errorf("a SetAll refused by the lock saved NET_TOKEN %v and tries %v, want both put back", held, cfg.Stored("net.tries"))
	}
	for _, request := range []*configv1.ValidateRequest{
		{Key: "srv.password", Input: &configv1.ValidateRequest_Value{Value: "'another-password-0123456789'"}},
		{Key: "srv.password", Input: &configv1.ValidateRequest_Text{Text: "another-password-0123456789"}},
	} {
		answer, err := s.Validate(ctx, request)
		if err != nil || answer.GetProblem() != launchLocked || answer.GetRefusal() != LockedRefusal {
			t.Errorf("Validate(%v) = %v, %v, want the lock", request.GetInput(), answer, err)
		}
	}
	if stored := cfg.Stored("srv.password"); stored != nil || len(cfg.Dotenv()) != 0 {
		t.Errorf("a refused write saved the password: stored %v, keys file %v", stored, cfg.Dotenv())
	}
}

// TestALaunchVariableIsNeverSavedInAKeysFile verifies that Set of the variable itself and a keys file written with it are refused with a
// sentence that says where icebath reads it, and that nothing is written.
func TestALaunchVariableIsNeverSavedInAKeysFile(t *testing.T) {
	s, cfg, _ := launchFixture(t)
	ctx := context.Background()
	said := "icebath reads ICEBATH_SERVER_TOKEN only where it starts, from its environment or its deployment files, never from a keys " +
		"file, so it was not saved. Set it where icebath starts."
	_, err := s.Set(ctx, &configv1.SetRequest{Key: config.ServerTokenVariable, Value: "keys-file-password-0123456789"})
	refusedWith(t, err, connect.CodeInvalidArgument, "", said)
	_, err = s.Put(ctx, &configv1.PutRequest{Key: config.ServerTokenVariable, Value: "keys-file-password-0123456789"})
	refusedWith(t, err, connect.CodeInvalidArgument, "", said)
	_, err = s.Write(ctx, &configv1.WriteRequest{Path: cfg.EnvPath(), Text: config.ServerTokenVariable + "=keys-file-password-0123456789\n"})
	refusedWith(t, err, connect.CodeInvalidArgument, "", said)
	if _, err := os.Stat(cfg.EnvPath()); !os.IsNotExist(err) {
		t.Errorf("a refused write made the keys file (%v)", err)
	}
	if got := cfg.Getenv(config.ServerTokenVariable); got != "" {
		t.Errorf("the variable reads %q with nothing in the server's environment, want nothing", got)
	}
}

// TestASavedPasswordOutlastsTheLaunchVariable verifies that a password saved while the variable is unset gets a keys file variable of
// its own with a reference in the shared settings, never the launch variable's name, that the next start reads it back, that the variable
// decides while it is set and leaves the saved password saved, and that a watch starts with the value in force.
func TestASavedPasswordOutlastsTheLaunchVariable(t *testing.T) {
	s, cfg, dir := launchFixture(t)
	ctx := context.Background()
	const saved = "saved-password-0123456789"
	if _, err := s.Set(ctx, &configv1.SetRequest{Key: "srv.password", Value: "'" + saved + "'"}); err != nil {
		t.Fatal(err)
	}
	variable := credential.Variable("srv.password")
	written, _ := cfg.Written("srv.password").(string)
	if written != "${"+variable+"}" || cfg.Dotenv()[variable] != saved {
		t.Fatalf("saved password = %q with %s=%q in the keys file, want a reference to its own variable", written, variable,
			cfg.Dotenv()[variable])
	}
	if _, held := cfg.Dotenv()[config.ServerTokenVariable]; held {
		t.Fatal("the password was saved under the launch variable's name, which a keys file never sets")
	}
	// The next start reads the shared reference back from the keys file of the profile it serves.
	next := launchSettings(t, dir)
	if got := next.GetString("srv.password"); got != saved {
		t.Fatalf("the next start reads the password as %q, want %q", got, saved)
	}
	const chosen = "chosen-password-0123456789"
	t.Setenv(config.ServerTokenVariable, chosen)
	if got := next.GetString("srv.password"); got != chosen {
		t.Errorf("with the variable set the password is %q, want the variable's", got)
	}
	if next.Dotenv()[variable] != saved {
		t.Error("the variable replaced the saved password")
	}

	srv := server.New(cfg)
	Register(srv, cfg, &provider.Registry{}, &keeper{}, nil, nil)
	t.Cleanup(func() { srv.Close() })
	client := configv1connect.NewConfigServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	watched, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.Watch(watched, &configv1.WatchRequest{Profile: "default", Keys: []string{"srv.password"}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first := make(chan *configv1.WatchResponse, 1)
	go func() {
		if got, err := stream.Receive(); err == nil {
			first <- got
		}
		close(first)
	}()
	want, _ := json.Marshal(chosen)
	select {
	case got, ok := <-first:
		if !ok || len(got.GetChanges()) != 1 || got.GetChanges()[0].GetJson() != string(want) {
			t.Errorf("first watch message = %v, want the password the variable gives", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the watch sent no first message")
	}
}
