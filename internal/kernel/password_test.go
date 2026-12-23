package kernel

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// TestADedicatedServerTakesThePasswordItsEnvironmentGives verifies, through the whole server a program runs in its own process, that
// the password ICEBATH_SERVER_TOKEN gives is the password a client on another computer connects with and the password in the link
// ServerService.Link builds on server.public_url, that ConfigService says where the password comes from and refuses to change it in a
// sentence that names the variable, that nothing saves the password, and that the server leaves the variable in its program's
// environment.
func TestADedicatedServerTakesThePasswordItsEnvironmentGives(t *testing.T) {
	dir := isolateKernelEnv(t)
	const chosen = "chosen-password-0123456789"
	t.Setenv(serverconfig.AddressVariable, "")
	t.Setenv(serverconfig.TokenVariable, chosen)
	e := embedded(t, Embedding{Dir: dir, Dedicated: true, Listen: "127.0.0.1:0"})
	ctx, stop := context.WithTimeout(t.Context(), helperWait)
	defer stop()
	ping := func(password string) error {
		conn := client.Remote("http://icebath:"+password+"@"+e.Address(), client.NewIdentity("default"), func(string) string { return "" })
		_, err := serverv1connect.NewServerServiceClient(conn).Ping(ctx, &serverv1.PingRequest{})
		return err
	}
	if err := ping(chosen); err != nil {
		t.Errorf("a client with the password %s gives was refused: %v", serverconfig.TokenVariable, err)
	}
	if err := ping("another-password-0123456789"); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Errorf("a client with another password = %v, want Unauthenticated", err)
	}
	own := client.InProcess(e.Services, nil)
	settings := configv1connect.NewConfigServiceClient(own)
	// The server listens on loopback, which no other computer reaches, so the link /server link gives is built on the address that
	// forwards to it.
	if _, err := settings.Set(ctx, &configv1.SetRequest{Key: serverconfig.PublicURL, Value: "'https://icebath.example.com'"}); err != nil {
		t.Fatal(err)
	}
	linked, err := serverv1connect.NewServerServiceClient(own).Link(ctx, &serverv1.LinkRequest{})
	if err != nil || linked.GetProblem() != "" || linked.GetPassword() != chosen ||
		linked.GetUrl() != "https://icebath:"+chosen+"@icebath.example.com" {
		t.Errorf("Link() = %+v, %v, want the link with the password %s gives", linked, err, serverconfig.TokenVariable)
	}
	got, err := settings.Get(ctx, &configv1.GetRequest{Key: serverconfig.Token})
	if err != nil {
		t.Fatal(err)
	}
	if setting := got.GetSetting(); setting.GetSource() != configv1.Source_SOURCE_ENVIRONMENT ||
		setting.GetVariable() != serverconfig.TokenVariable || !strings.Contains(setting.GetLocked(), serverconfig.TokenVariable) {
		t.Errorf("Get(server.token) = source %v, variable %q, locked %q, want the variable named as its source and its lock",
			setting.GetSource(), setting.GetVariable(), setting.GetLocked())
	}
	const replacement = "replacement-password-0123456789"
	_, err = settings.Set(ctx, &configv1.SetRequest{Key: serverconfig.Token, Value: strconv.Quote(replacement)})
	if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), serverconfig.TokenVariable) {
		t.Errorf("Set(server.token) while %s is set = %v, want PermissionDenied naming the variable", serverconfig.TokenVariable, err)
	}
	for _, path := range []string{filepath.Join(dir, "config.yaml"), filepath.Join(dir, "profiles", "default", ".env")} {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if text := string(data); strings.Contains(text, chosen) || strings.Contains(text, replacement) {
			t.Errorf("%s has a server password in it, want nothing saved while %s gives it", path, serverconfig.TokenVariable)
		}
	}
	if os.Getenv(serverconfig.TokenVariable) != chosen {
		t.Errorf("the embedded server changed %s in its program's environment", serverconfig.TokenVariable)
	}
}
