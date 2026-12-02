package gateway

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// What a connection says of its settings, why it fell and what it tells the person, names each value as the settings write it, ${NAME}
// and all, and masks a secret, while the connection itself reads the values the variables hold
func TestTheConnectionSaysItsSettingsAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	gatewayconfig.Register(cfg)
	platform := Platform{Name: "saidapp", Title: "Said App"}
	key := gatewayconfig.Platform(platform.Name)
	cfg.Register(config.Sections{{Key: key, Parent: gatewayconfig.Key, Title: platform.Title, Settings: []config.Setting{
		{Key: key + ".server", Title: "Server", Default: ""},
		{Key: key + ".port", Title: "Port", Default: ""},
		{Key: key + ".token", Title: "Token", Default: "", Secret: true},
		{Key: key + ".password", Title: "Password", Default: "", Secret: true},
	}}})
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
	t.Setenv("ICEBATH_TEST_SERVER", "https://chat.example.com")
	t.Setenv("ICEBATH_TEST_PORT", "22")
	t.Setenv("ICEBATH_TEST_TOKEN", "a-token-never-said")
	for name, value := range map[string]string{"server": "${ICEBATH_TEST_SERVER}/", "port": "${ICEBATH_TEST_PORT}",
		"token": "${ICEBATH_TEST_TOKEN}", "password": "a-password-never-said"} {
		if err := cfg.Set(key+"."+name, value); err != nil {
			t.Fatal(err)
		}
	}
	if got := cfg.GetString(key + ".server"); got != "https://chat.example.com/" {
		t.Fatalf("the connection reads the server as %q", got)
	}
	var told string
	link := Detached(t.Context(), cfg, platform, func(Message) {}, func(error) {}, func(text string) { told = text })
	link.Tell("Open https://chat.example.com/login on port 22, not 2022, with a-token-never-said and a-password-never-said.")
	want := "Open ${ICEBATH_TEST_SERVER}/login on port ${ICEBATH_TEST_PORT}, not 2022, with ${ICEBATH_TEST_TOKEN} and " + config.Hidden + "."
	if told != want {
		t.Fatalf("the connection told %q", told)
	}
	link.mu.Lock()
	link.fail(errors.New(`Get "https://chat.example.com/api": dial tcp: connection refused`))
	problem := link.problem
	link.mu.Unlock()
	if !strings.Contains(problem, `"${ICEBATH_TEST_SERVER}/api"`) || strings.Contains(problem, "chat.example.com") {
		t.Fatalf("the connection fell as %q", problem)
	}
	if got := link.Written(key + ".server"); got != "${ICEBATH_TEST_SERVER}/" {
		t.Fatalf("the server as written is %q", got)
	}
	// An error of a send is said the same way, and is still the error it was
	refused := Refuse(errors.New("Could not post to https://chat.example.com/hook"))
	said := link.sayErr(refused)
	if said.Error() != "Could not post to ${ICEBATH_TEST_SERVER}/hook" || !errors.Is(said, refused) {
		t.Fatalf("a send failed as %v", said)
	}
	if plain := errors.New("nothing of the settings"); link.sayErr(plain) != plain {
		t.Fatal("an error that says nothing of the settings was changed")
	}
	// What the connection logs says them the same way, in its message and in every field
	var logged bytes.Buffer
	logger := zerolog.New(logx.Rewritten(&logged, link.said)).With().Str("server", "https://chat.example.com/").Logger()
	logger.Warn().Err(errors.New("dial https://chat.example.com/: refused")).Strs("hosts", []string{"https://chat.example.com/"}).
		Str("token", "a-token-never-said").Int("count", 22).Msg("Could not reach https://chat.example.com/api")
	for _, never := range []string{"chat.example.com", "a-token-never-said"} {
		if strings.Contains(logged.String(), never) {
			t.Fatalf("the log says %s", logged.String())
		}
	}
	if !strings.Contains(logged.String(), "${ICEBATH_TEST_SERVER}/api") || !strings.Contains(logged.String(), `"count":22`) {
		t.Fatalf("the log says %s", logged.String())
	}
}

// /footer status names the details the line under each answer gives as the settings write them
func TestTheFooterIsToldAsWritten(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	session := talk(t, g, link, wrote(Chat{ID: "u1", Kind: Direct}, "u1", "hi"))
	t.Setenv("ICEBATH_TEST_FIELDS", gatewayconfig.FooterModel)
	key := gatewayconfig.Display(link.Platform.Name, gatewayconfig.LeafFooterFields)
	if err := cfg.Set(key, []string{"${ICEBATH_TEST_FIELDS}", gatewayconfig.FooterFolder}); err != nil {
		t.Fatal(err)
	}
	said, err := g.Footer(t.Context(), cfg, session, "status")
	if err != nil || !strings.Contains(said, "giving ${ICEBATH_TEST_FIELDS}, "+gatewayconfig.FooterFolder+".") {
		t.Fatalf("/footer status says %q, %v", said, err)
	}
}
