package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
)

// waited bounds how long a test in this package waits for a server to listen, answer or stop.
const waited = 30 * time.Second

// passwordFolder makes a settings folder for the test with a default profile and server.address on a free loopback port, and clears the
// server's variables from the environment. It returns the folder.
func passwordFolder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, name := range []string{serverconfig.APIKeyVariable, serverconfig.AddressVariable, serverconfig.TokenVariable} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	cfg := config.New(dir)
	serverconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(serverconfig.Address, "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	cfg.Close()
	return dir
}

// serves starts a new server for the settings folder dir and returns it once it listens, with a function that stops it and waits until
// it stopped, which also runs when the test ends. With take set, its settings first take the password variable out of this process's
// environment, which the standalone program does too.
func serves(t *testing.T, dir string, take bool) (*Server, func()) {
	t.Helper()
	cfg := config.New(dir)
	srv := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if take {
		cfg.Take(serverconfig.TokenVariable)
	}
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		bound, end := context.WithTimeout(context.Background(), waited)
		defer end()
		select {
		case err := <-served:
			if err != nil {
				t.Errorf("Serve returned %v", err)
			}
		case <-bound.Done():
			t.Errorf("the server did not stop within %s", waited)
		}
		cfg.Close()
	})
	t.Cleanup(stop)
	bound, end := context.WithTimeout(t.Context(), waited)
	defer end()
	select {
	case <-srv.Listening():
	case err := <-served:
		served <- err
		t.Fatalf("Serve returned before it listened: %v", err)
	case <-bound.Done():
		t.Fatalf("the server did not listen within %s", waited)
	}
	return srv, stop
}

// admits reports whether srv takes password at its listener from a client that sends it with Basic authentication, the way a client
// on another computer sends it: its Connect routes answer anything but 401 Unauthorized.
func admits(t *testing.T, srv *Server, password string) bool {
	t.Helper()
	address, _ := srv.Serving()
	ctx, end := context.WithTimeout(t.Context(), waited)
	defer end()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+"/icebath.server.v1.ServerService/Ping",
		strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	request.SetBasicAuth("icebath", password)
	request.Header.Set("Content-Type", "application/json")
	// Each request dials a new connection, so only its password authenticates it.
	dialing := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	response, err := dialing.Do(request)
	if err != nil {
		t.Fatalf("asking the server at %s: %v", address, err)
	}
	response.Body.Close()
	return response.StatusCode != http.StatusUnauthorized
}

// saved reports whether a settings file or a keys file in the settings folder dir holds password.
func saved(t *testing.T, dir, password string) bool {
	t.Helper()
	for _, path := range []string{filepath.Join(dir, "config.yaml"), filepath.Join(dir, "profiles", "default", "config.yaml"),
		filepath.Join(dir, "profiles", "default", ".env")} {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if strings.Contains(string(data), password) {
			return true
		}
	}
	return false
}

// TestTheEnvironmentGivesThePasswordAndNothingSavesIt verifies a first start with ICEBATH_SERVER_TOKEN set: the server takes that
// password from a client that sends it and refuses any other, saves nothing, says where the password comes from, refuses to write
// another password in a sentence that names the variable, and keeps it out of a keys file. A server that first takes the variable out of
// this process's environment, which the standalone program does too, takes the same password, and Environ leaves the variable out.
func TestTheEnvironmentGivesThePasswordAndNothingSavesIt(t *testing.T) {
	dir := passwordFolder(t)
	const chosen = "chosen-password-0123456789"
	t.Setenv(serverconfig.TokenVariable, chosen)
	srv, stop := serves(t, dir, false)
	if got := srv.Password(); got != chosen {
		t.Fatalf("Password() = %q, want the password %s gives", got, serverconfig.TokenVariable)
	}
	if !admits(t, srv, chosen) {
		t.Errorf("the server refused the password %s gives", serverconfig.TokenVariable)
	}
	if admits(t, srv, "another-password-0123456789") {
		t.Errorf("the server took a password other than %s", serverconfig.TokenVariable)
	}
	cfg := srv.Config()
	_, setting, _ := cfg.Setting(serverconfig.Token)
	if source, variable := cfg.Source(setting); source != config.FromEnvironment || variable != serverconfig.TokenVariable {
		t.Errorf("Source(server.token) = %v, %q, want the environment and %s", source, variable, serverconfig.TokenVariable)
	}
	if stored := cfg.Stored(serverconfig.Token); stored != nil {
		t.Errorf("the settings file holds server.token = %v, want nothing saved", stored)
	}
	err := cfg.Set(serverconfig.Token, "replacement-password-0123456789")
	if _, locked := errors.AsType[*config.LockedError](err); !locked || !strings.Contains(err.Error(), serverconfig.TokenVariable) {
		t.Errorf("Set(server.token) while %s is set = %v, want a refusal that names the variable", serverconfig.TokenVariable, err)
	}
	if err := SavePassword(cfg, "replacement-password-0123456789"); err == nil ||
		!strings.Contains(err.Error(), serverconfig.TokenVariable) {
		t.Errorf("SavePassword while %s is set = %v, want a refusal that names the variable", serverconfig.TokenVariable, err)
	}
	if err := cfg.SaveEnv(serverconfig.TokenVariable, "keys-file-password-0123456789"); err == nil ||
		!strings.Contains(err.Error(), "never from a keys file") {
		t.Errorf("SaveEnv(%s) = %v, want a refusal saying a keys file never gives it", serverconfig.TokenVariable, err)
	}
	for _, password := range []string{chosen, "replacement-password-0123456789", "keys-file-password-0123456789"} {
		if saved(t, dir, password) {
			t.Errorf("a file of the settings folder holds %q", password)
		}
	}
	stop()

	taken, stop := serves(t, dir, true)
	defer stop()
	if value, set := os.LookupEnv(serverconfig.TokenVariable); set {
		t.Fatalf("%s=%q is still in this process's environment after Take, so a child process would inherit it",
			serverconfig.TokenVariable, value)
	}
	if got := taken.Password(); got != chosen || !admits(t, taken, chosen) {
		t.Errorf("after Take the server takes %q, want the password %s gave", got, serverconfig.TokenVariable)
	}
	if _, present := taken.Config().Environ()[serverconfig.TokenVariable]; present {
		t.Errorf("Environ() has %s, which a child process built from it would inherit", serverconfig.TokenVariable)
	}
	if saved(t, dir, chosen) {
		t.Error("a file of the settings folder holds the password the environment gives")
	}
}

// TestTheSavedPasswordAppliesOnceTheVariableIsGone verifies a folder where the first start generated and saved a password: that password
// is kept in the keys file with only a reference in the settings file, ICEBATH_SERVER_TOKEN set later is the only password the server
// takes while it is set and leaves the saved one saved, an empty variable counts as none, a weak one still lets the server start, and
// once the variable is removed the saved password applies again.
func TestTheSavedPasswordAppliesOnceTheVariableIsGone(t *testing.T) {
	dir := passwordFolder(t)
	first, stop := serves(t, dir, false)
	generated := first.Password()
	if generated == "" || Weak(generated) {
		t.Fatalf("a first start generated the password %q, want a strong one", generated)
	}
	if !admits(t, first, generated) {
		t.Error("the server refused the password it generated")
	}
	if written := fmt.Sprint(first.Config().Written(serverconfig.Token)); !config.Reference(written) {
		t.Errorf("the settings file holds server.token = %q, want a reference to the keys file", written)
	}
	if shared, err := os.ReadFile(filepath.Join(dir, "config.yaml")); err != nil || strings.Contains(string(shared), generated) {
		t.Errorf("the shared settings file holds the generated password (%v)", err)
	}
	if !saved(t, dir, generated) {
		t.Fatal("the generated password is saved nowhere, so the next start would generate another")
	}
	stop()

	const chosen = "chosen-password-0123456789"
	t.Setenv(serverconfig.TokenVariable, chosen)
	second, stop := serves(t, dir, false)
	if got := second.Password(); got != chosen || !admits(t, second, chosen) {
		t.Errorf("with %s set the server takes %q, want the password the variable gives", serverconfig.TokenVariable, got)
	}
	if admits(t, second, generated) {
		t.Error("the saved password still opens the server while the environment gives another")
	}
	if !saved(t, dir, generated) || saved(t, dir, chosen) {
		t.Error("the variable replaced the saved password, want the saved one kept and the variable's never saved")
	}
	stop()

	t.Setenv(serverconfig.TokenVariable, "  ")
	blank, stop := serves(t, dir, false)
	if got := blank.Password(); got != generated {
		t.Errorf("with %s blank the server takes %q, want the saved password", serverconfig.TokenVariable, got)
	}
	stop()

	t.Setenv(serverconfig.TokenVariable, "weak")
	weak, stop := serves(t, dir, false)
	if got := weak.Password(); got != "weak" || !admits(t, weak, "weak") || !Weak(got) {
		t.Errorf("with a weak %s the server takes %q, want it to start with that password", serverconfig.TokenVariable, got)
	}
	stop()

	os.Unsetenv(serverconfig.TokenVariable)
	last, stop := serves(t, dir, false)
	defer stop()
	if got := last.Password(); got != generated || !admits(t, last, generated) {
		t.Errorf("once %s is removed the server takes %q, want the saved password", serverconfig.TokenVariable, got)
	}
	if admits(t, last, chosen) {
		t.Error("the password of a removed variable still opens the server")
	}
}

// TestAPublishedServerTakesThePasswordOfItsEnvironment verifies that a server a program runs in its own process, which publishes the
// settings folder on a loopback port, takes the password ICEBATH_SERVER_TOKEN gives from a client that sends it, and admits clients of
// this computer with tickets only while no password is set or saved.
func TestAPublishedServerTakesThePasswordOfItsEnvironment(t *testing.T) {
	dir := passwordFolder(t)
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	srv := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	srv.Embed("")
	bare, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bare.Close)
	if got := srv.Password(); got != "" {
		t.Errorf("a publication with no password set takes %q, want tickets only", got)
	}
	bare.Close()
	const chosen = "chosen-password-0123456789"
	t.Setenv(serverconfig.TokenVariable, chosen)
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer hosted.Close()
	if got := srv.Password(); got != chosen || !admits(t, srv, chosen) {
		t.Errorf("a publication takes %q, want the password %s gives", got, serverconfig.TokenVariable)
	}
	if admits(t, srv, "another-password-0123456789") {
		t.Errorf("a publication took a password other than %s", serverconfig.TokenVariable)
	}
	if os.Getenv(serverconfig.TokenVariable) != chosen {
		t.Errorf("the server changed %s in its program's environment", serverconfig.TokenVariable)
	}
}
