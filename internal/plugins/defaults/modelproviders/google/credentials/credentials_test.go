package credentials

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/codeassist"
	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/release"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

func TestAgysTokenIsReadNestedOrFlat(t *testing.T) {
	nested, ok := tokenJSON([]byte(`{"token":{"access_token":"ya29.n","token_type":"Bearer","refresh_token":"1//n","expiry":"2026-12-05T10:00:00Z",
		"expires_in":3599},"auth_method":"consumer","id_token_email":"me@example.com"}`))
	if !ok || nested.Access != "ya29.n" || nested.Refresh != "1//n" || nested.Email != "me@example.com" ||
		!nested.Expiry.Equal(time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("unexpected nested token: %+v, %v", nested, ok)
	}
	if flat, ok := tokenJSON([]byte(`{"refresh_token":"1//f"}`)); !ok || flat.Refresh != "1//f" {
		t.Errorf("unexpected flat token: %+v, %v", flat, ok)
	}
	if _, ok := tokenJSON([]byte(`{"token":{"access_token":"x"}}`)); ok {
		t.Error("expected error for token without refresh token")
	}
	raw := `{"refresh_token":"1//k"}`
	for _, wrapped := range []string{"go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(raw)),
		"go-keyring-encoded:" + hex.EncodeToString([]byte(raw)), raw} {
		if got := unwrapKeyring(wrapped); got != raw {
			t.Errorf("unwrapKeyring(%q) = %q, want %q", wrapped, got, raw)
		}
	}
}

// unifiedState encodes a protobuf unified state payload for tests.
func unifiedState(access, refresh string, expiry time.Time) string {
	var timestamp []byte
	timestamp = protowire.AppendTag(timestamp, 1, protowire.VarintType)
	timestamp = protowire.AppendVarint(timestamp, uint64(expiry.Unix()))
	var info []byte
	info = protowire.AppendTag(info, 1, protowire.BytesType)
	info = protowire.AppendString(info, access)
	info = protowire.AppendTag(info, 2, protowire.BytesType)
	info = protowire.AppendString(info, "Bearer")
	info = protowire.AppendTag(info, 3, protowire.BytesType)
	info = protowire.AppendString(info, refresh)
	info = protowire.AppendTag(info, 4, protowire.BytesType)
	info = protowire.AppendBytes(info, timestamp)
	var row []byte
	row = protowire.AppendTag(row, 1, protowire.BytesType)
	row = protowire.AppendString(row, base64.StdEncoding.EncodeToString(info))
	var other []byte
	other = protowire.AppendTag(other, 1, protowire.BytesType)
	other = protowire.AppendString(other, "someOtherKey")
	var entry []byte
	entry = protowire.AppendTag(entry, 1, protowire.BytesType)
	entry = protowire.AppendString(entry, sentinelKey)
	entry = protowire.AppendTag(entry, 2, protowire.BytesType)
	entry = protowire.AppendBytes(entry, row)
	var state []byte
	state = protowire.AppendTag(state, 1, protowire.BytesType)
	state = protowire.AppendBytes(state, other)
	state = protowire.AppendTag(state, 1, protowire.BytesType)
	state = protowire.AppendBytes(state, entry)
	return base64.StdEncoding.EncodeToString(state)
}

func database(t *testing.T, path string, rows map[string]string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	uri, err := sqlitex.URI(path, "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)"); err != nil {
		t.Fatal(err)
	}
	for key, value := range rows {
		if _, err := db.Exec("INSERT INTO ItemTable (key, value) VALUES (?, ?)", key, value); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTheIDEsStateIsReadWithoutChangingIt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.vscdb")
	expiry := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	database(t, path, map[string]string{unifiedKey: unifiedState("ya29.ide", "1//ide", expiry)})
	before, _ := os.Stat(path)
	imported, ok := ideState(path)
	if !ok || imported.Access != "ya29.ide" || imported.Refresh != "1//ide" || !imported.Expiry.Equal(expiry) {
		t.Errorf("unexpected IDE sign-in: %+v, %v", imported, ok)
	}
	if after, _ := os.Stat(path); !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Error("reading IDE state modified the file")
	}
	var tokenMessage []byte
	tokenMessage = protowire.AppendTag(tokenMessage, 3, protowire.BytesType)
	tokenMessage = protowire.AppendString(tokenMessage, "1//legacy")
	var legacy []byte
	legacy = protowire.AppendTag(legacy, 6, protowire.BytesType)
	legacy = protowire.AppendBytes(legacy, tokenMessage)
	old := filepath.Join(dir, "old", "state.vscdb")
	database(t, old, map[string]string{legacyKey: base64.StdEncoding.EncodeToString(legacy)})
	if imported, ok := ideState(old); !ok || imported.Refresh != "1//legacy" {
		t.Errorf("unexpected pre-1.16.5 IDE sign-in: %+v, %v", imported, ok)
	}
	if _, ok := ideState(filepath.Join(dir, "none.vscdb")); ok {
		t.Error("expected false for missing state file")
	}
	// Paths containing ?, #, or %20 must open the exact file rather than truncating at # or query delimiters.
	name := "a#b%20c"
	if runtime.GOOS != "windows" {
		name += "?d"
	}
	odd := filepath.Join(dir, name, "state.vscdb")
	database(t, odd, map[string]string{unifiedKey: unifiedState("ya29.odd", "1//odd", expiry)})
	if imported, ok := ideState(odd); !ok || imported.Access != "ya29.odd" || imported.Refresh != "1//odd" {
		t.Errorf("unexpected IDE sign-in from %s: %+v, %v", filepath.Dir(odd), imported, ok)
	}
	if _, err := os.Lstat(filepath.Join(dir, "a")); err == nil {
		t.Error("SQLite created a truncated file at #")
	}
}

func TestAntigravitysSignInIsFoundWhereItsProgramsKeepIt(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(dir, "no-bus"))
	getenv := func(name string) string {
		return map[string]string{"HOME": dir, "XDG_CONFIG_HOME": filepath.Join(dir, "config"), "APPDATA": filepath.Join(dir, "appdata")}[name]
	}
	if _, ok := read(getenv); ok {
		t.Fatal("expected no sign-in in empty home")
	}
	cli := filepath.Join(dir, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(cli, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cli, "antigravity-oauth-token"), []byte(`{"token":{"refresh_token":"1//legacy-file"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gemini", "google_accounts.json"), []byte(`{"active":"me@example.com"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	imported, ok := read(getenv)
	if !ok || imported.Refresh != "1//legacy-file" || imported.Email != "me@example.com" || !strings.HasSuffix(imported.Where, "antigravity-oauth-token") {
		t.Errorf("unexpected CLI sign-in: %+v, %v", imported, ok)
	}
	if err := os.WriteFile(filepath.Join(cli, "jetski-standalone-oauth-token"), []byte(`{"token":{"refresh_token":"1//current"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if imported, _ := read(getenv); imported.Refresh != "1//current" {
		t.Errorf("primary token file did not take precedence: %+v", imported)
	}
	if runtime.GOOS == "linux" {
		ide := filepath.Join(dir, "config", "Antigravity", "User", "globalStorage", "state.vscdb")
		if got := databases(getenv); len(got) != 2 || got[0] != ide {
			t.Errorf("unexpected IDE state paths: %v", got)
		}
	}
	if places := places(getenv); len(places) < 4 || !strings.HasPrefix(places[0], "the keyring entry gemini/antigravity") {
		t.Errorf("unexpected places: %v", places)
	}
}

func TestRequestsCarryAntigravitysUserAgent(t *testing.T) {
	previous := latestRelease
	t.Cleanup(func() { latestRelease = previous })
	identity := release.Identity{Version: "3.0.0", Changelist: "2000000000"}
	calls := 0
	latestRelease = func(context.Context, httpx.Env) release.Identity { calls++; return identity }
	agent := UserAgent(context.Background(), nil, "")
	if agent != "antigravity/hub/3.0.0 (aidev_client; os_type="+runtime.GOOS+"; arch="+runtime.GOARCH+"; cl=2000000000)" {
		t.Errorf("unexpected user agent: %q", agent)
	}
	if got := UserAgent(context.Background(), nil, " antigravity/hub/9.9.9 (x) "); got != "antigravity/hub/9.9.9 (x)" {
		t.Errorf("unexpected explicit user agent: %q", got)
	}
	if calls != 1 {
		t.Fatal("explicit user agent triggered release discovery")
	}
	api := API("", "")
	identity = release.Identity{Version: "3.1.0", Changelist: "2000000001"}
	for _, headers := range []map[string]string{Client().RequestHeaders(context.Background(), nil), api.RequestHeaders(context.Background(), nil)} {
		if !strings.Contains(headers["User-Agent"], "hub/3.1.0 ") || !strings.Contains(headers["User-Agent"], "cl=2000000001)") {
			t.Fatalf("client headers used stale release info: %v", headers)
		}
	}
}

func TestSignInReadsTheSameUserAgentOverridesAsAPIRequests(t *testing.T) {
	for _, test := range []struct{ dedicated, extra, want string }{
		{"", "", ""},
		{`""`, "{}", ""},
		{"", "{user-agent: generic/1}", "generic/1"},
		{`""`, `{"USER-AGENT":"generic/2"}`, "generic/2"},
		{`" dedicated/3 "`, "{User-Agent: generic/1}", "dedicated/3"},
		{"dedicated/4", "{User-Agent: generic/1}", "dedicated/4"},
	} {
		values := map[string]string{googleconfig.UserAgent: test.dedicated, providerconfig.ExtraHeaders: test.extra}
		agent := signInAgent(values)
		if agent != test.want {
			t.Fatalf("sign-in settings %+v gave %q, wanted %q", values, agent, test.want)
		}
		if agent != "" {
			client := oauthClient(agent)
			if got := client.RequestHeaders(context.Background(), nil)["User-Agent"]; got != test.want {
				t.Fatalf("OAuth client ignored sign-in User-Agent override: %q", got)
			}
		}
	}
}

func TestGoogleAccountsResolveByAccountTypeWithoutOverlap(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(googleconfig.GoogleAPIKeyEnv, "env-google-key")
	t.Setenv(googleconfig.GeminiAPIKeyEnv, "")

	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	registry := &credentials.Registry{}
	Register(registry)

	instance := provider.Instance{
		ID:       googleconfig.Name,
		Spec:     provider.Spec{Name: googleconfig.Name, BaseURL: googleconfig.BaseURL, Auth: provider.AuthAPIKey},
		Settings: cfg.View("providers.google"),
	}

	// API-key account uses its saved API key.
	if err := cfg.Set("providers.google.accounts.studio."+providerconfig.APIKeyField, "saved-studio-key"); err != nil {
		t.Fatal(err)
	}
	// Code Assist account uses the Code Assist endpoint and ignores env API keys.
	for k, v := range map[string]any{
		googleconfig.AccountType: googleconfig.TypeCodeAssist,
		codeassist.AccessToken:   "ca-token",
		codeassist.Project:       "ca-project",
	} {
		if err := cfg.Set("providers.google.accounts.ca."+k, v); err != nil {
			t.Fatal(err)
		}
	}
	// Antigravity account uses the Antigravity endpoint.
	for k, v := range map[string]any{
		googleconfig.AccountType: googleconfig.TypeAntigravity,
		codeassist.AccessToken:   "ag-token",
		codeassist.Project:       "ag-project",
	} {
		if err := cfg.Set("providers.google.accounts.ag."+k, v); err != nil {
			t.Fatal(err)
		}
	}
	// Vertex AI service account uses AuthGCPOAuth and VertexBaseURL.
	saRaw, err := json.Marshal(map[string]any{
		"type":           "service_account",
		"project_id":     "proj-vertex",
		"private_key_id": "key-1",
		"private_key":    ecKey(t),
		"client_email":   "sa@proj-vertex.iam.gserviceaccount.com",
		"token_uri":      "https://oauth2.googleapis.com/token",
	})
	if err != nil {
		t.Fatal(err)
	}
	saFile := filepath.Join(dir, "sa.json")
	if err := os.WriteFile(saFile, saRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]any{
		googleconfig.AccountType:     googleconfig.TypeVertex,
		googleconfig.CredentialsPath: saFile,
	} {
		if err := cfg.Set("providers.google.accounts.vx."+k, v); err != nil {
			t.Fatal(err)
		}
	}

	studio, ok := registry.Credential(credentials.Of(instance, "studio"))
	if !ok || studio.APIKey != "saved-studio-key" || studio.BaseURL != "" {
		t.Fatalf("studio credential = (%+v, %v), want saved API key with default base URL", studio, ok)
	}
	ca, ok := registry.Credential(credentials.Of(instance, "ca"))
	if !ok || ca.APIKey != "ca-token" || ca.Auth != provider.AuthOAuth || ca.BaseURL != googleconfig.CodeAssistBaseURL || ca.Project != "ca-project" {
		t.Fatalf("codeassist credential = (%+v, %v), want Code Assist OAuth at %q", ca, ok, googleconfig.CodeAssistBaseURL)
	}
	ag, ok := registry.Credential(credentials.Of(instance, "ag"))
	if !ok || ag.APIKey != "ag-token" || ag.Auth != provider.AuthOAuth || ag.BaseURL != googleconfig.AntigravityBaseURL || ag.Project != "ag-project" {
		t.Fatalf("antigravity credential = (%+v, %v), want Antigravity OAuth at %q", ag, ok, googleconfig.AntigravityBaseURL)
	}
	vx, ok := registry.Credential(credentials.Of(instance, "vx"))
	wantVertexURL := VertexBaseURL("proj-vertex", googleconfig.DefaultRegion)
	if !ok || vx.Auth != provider.AuthGCPOAuth || vx.BaseURL != wantVertexURL || vx.Sign == nil {
		t.Fatalf("vertex credential = (%+v, %v), want AuthGCPOAuth signer at %q", vx, ok, wantVertexURL)
	}
}

// TestARouteIsAntigravitysExactlyWhenItsAccountIs verifies that a route belongs to Antigravity exactly when the credential sources classify
// the account it was resolved for as Antigravity, whatever address the route carries, that a profile whose provider has no accounts of
// its own reads the default profile's account it borrows, and that only a route without a stored account goes by the Antigravity host.
func TestARouteIsAntigravitysExactlyWhenItsAccountIs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	keyFile := filepath.Join(dir, "key.json")
	if err := os.WriteFile(keyFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	accounts := map[string]struct {
		fields      map[string]any
		antigravity bool
	}{
		"typed":    {map[string]any{googleconfig.AccountType: " Antigravity "}, true},
		"assist":   {map[string]any{googleconfig.AccountType: googleconfig.TypeCodeAssist, codeassist.RefreshToken: "1//assist"}, false},
		"borrowed": {map[string]any{providerconfig.Program: googleconfig.AntigravityProgram}, true},
		"tokens":   {map[string]any{codeassist.RefreshToken: "1//tokens"}, true},
		"vertex":   {map[string]any{googleconfig.CredentialsPath: keyFile}, false},
		"keyed":    {map[string]any{providerconfig.APIKeyField: "key-a"}, false},
	}
	for name, account := range accounts {
		for key, value := range account.fields {
			if err := cfg.Set("providers.google.accounts."+name+"."+key, value); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.MkdirAll(cfg.ProfileDir("work"), 0o700); err != nil {
		t.Fatal(err)
	}
	own, work := cfg.View("providers.google"), cfg.In("work").View("providers.google")
	if names := work.View(providerconfig.Accounts).Names(); len(names) != 0 {
		t.Fatalf("the work profile's provider has accounts of its own: %v", names)
	}
	instance := provider.Instance{ID: googleconfig.Name, Spec: provider.Spec{Name: googleconfig.Name}, Settings: own}
	addresses := []string{googleconfig.AntigravityBaseURL, googleconfig.CodeAssistBaseURL, "https://proxy.example.test"}
	for name, account := range accounts {
		if got := accountKind(credentials.Of(instance, name)) == googleconfig.TypeAntigravity; got != account.antigravity {
			t.Fatalf("the credential sources classify account %s as Antigravity: %v, want %v", name, got, account.antigravity)
		}
		for _, address := range addresses {
			route := provider.Route{Provider: googleconfig.Name, Account: name, Auth: provider.AuthOAuth, BaseURL: address}
			for profile, settings := range map[string]config.View{"default": own, "work": work} {
				if got := IsAntigravityRoute(settings, route); got != account.antigravity {
					t.Errorf("account %s at %s in the %s profile is Antigravity's: %v, want %v", name, address, profile, got,
						account.antigravity)
				}
			}
		}
	}
	for _, settings := range []config.View{own, work, {}} {
		for address, want := range map[string]bool{googleconfig.AntigravityBaseURL: true, googleconfig.CodeAssistBaseURL: false,
			"https://proxy.example.test": false} {
			for _, name := range []string{"", "gone"} {
				route := provider.Route{Provider: googleconfig.Name, Account: name, Auth: provider.AuthOAuth, BaseURL: address}
				if got := IsAntigravityRoute(settings, route); got != want {
					t.Errorf("a route at %s without the stored account %q is Antigravity's: %v, want %v", address, name, got, want)
				}
			}
		}
	}
}
