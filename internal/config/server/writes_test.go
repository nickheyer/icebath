package server

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
)

// keeper records the variables the credential hooks of ConfigService are handed.
type keeper struct{ saved, removed []string }

func (k *keeper) Saved(_ *config.Config, name, _, _ string) error {
	k.saved = append(k.saved, name)
	return nil
}

func (k *keeper) Removed(_ *config.Config, name, _ string) (bool, error) {
	k.removed = append(k.removed, name)
	return false, nil
}

// Consent texts of the toggles the rules fixture declares.
const (
	publicConsent = "Anyone on the network can reach the agent. Turn it on?"
	sharedConsent = "Sharing sends the server's output to other people. Turn it on?"
)

// rulesFixture loads a profile whose settings declare every rule the write path enforces: a table whose entries declare fields of
// several kinds, a field every entry needs, a group of fields, a custom field and a toggle field that asks for consent; a table that
// takes only listed names without regard to case; a list of records with a needed field; a custom setting and a custom table; a toggle
// that asks for consent; a size, a share, a duration, a prefix, a bound and a setting a variable overrides.
func rulesFixture(t *testing.T) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("NET_REGION", "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "net", Title: "Network", Settings: []config.Setting{
		{Key: "net.servers", Title: "Servers", Default: map[string]any{}, Entry: &config.Entry{Noun: "server", Fields: []config.Setting{
			{Key: "command", Title: "Command", Default: "", Need: true},
			{Key: "port", Title: "Port", Default: 0, Empty: true, Least: config.Num(1), Most: config.Num(65535)},
			{Key: "enabled", Title: "Enabled", Default: true},
			{Key: "shared", Title: "Shared", Default: false, Consent: sharedConsent},
			{Key: "token_ref", Title: "Token reference", Default: "", Custom: true},
			{Key: "oauth.client_id", Title: "Client", Default: ""},
			{Key: "oauth.client_secret", Title: "Client secret", Default: "", Secret: true},
		}}},
		{Key: "net.apis", Title: "Interfaces", Default: map[string]any{}, Entry: &config.Entry{Noun: "interface", Fields: []config.Setting{
			{Key: "command", Title: "Command", Default: ""},
			{Key: "oauth.client_id", Title: "Client", Default: ""},
			{Key: "oauth.secret", Title: "Client secret", Default: "", Secret: true},
		}}},
		{Key: "net.headers", Title: "Headers", Default: map[string]any{}, Entry: &config.Entry{Noun: "header", IgnoreCase: true,
			Names:  config.Options(config.Option{Value: "Authorization"}, config.Option{Value: "Accept"}),
			Fields: []config.Setting{{Title: "Value", Default: ""}}}},
		{Key: "net.routes", Title: "Routes", Default: []any{}, Entry: &config.Entry{Noun: "route", Fields: []config.Setting{
			{Key: "path", Title: "Path", Default: "", Need: true},
			{Key: "target", Title: "Target", Default: ""},
		}}},
		{Key: "net.managed", Title: "Managed", Default: "", Custom: true,
			Domain: &config.Domain{Domain: "net", Service: "icebath.net.v1.NetService", Label: "Network servers"}},
		{Key: "net.pool", Title: "Pool", Default: map[string]any{}, Custom: true, Entry: &config.Entry{Noun: "member", Fields: []config.Setting{
			{Key: "weight", Title: "Weight", Default: 1},
		}}},
		{Key: "net.public", Title: "Public", Default: false, Consent: publicConsent},
		{Key: "net.size", Title: "Size", Default: 0, Counts: config.Bytes},
		{Key: "net.share", Title: "Share", Default: 0.5, Counts: config.Share},
		{Key: "net.wait", Title: "Wait", Default: 30 * time.Second},
		{Key: "net.home", Title: "Home", Default: "", Starts: []string{"https://"}},
		{Key: "net.tries", Title: "Tries", Default: 3, Least: config.Num(1)},
		{Key: "net.region", Title: "Region", Default: "", Env: []string{"NET_REGION"}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, providers: &provider.Registry{}, credentials: &keeper{}}, cfg
}

// refusedWith fails t unless err is a Connect error with code, the error detail type kind (none when kind is empty), and the whole
// message said.
func refusedWith(t *testing.T, err error, code connect.Code, kind, said string) {
	t.Helper()
	refused, ok := errors.AsType[*connect.Error](err)
	if !ok {
		t.Fatalf("error = %v, want a Connect error %v %q", err, code, said)
	}
	detail := ""
	for _, each := range refused.Details() {
		if each.Type != "" {
			detail = each.Type
			break
		}
	}
	if refused.Code() != code || detail != kind || refused.Message() != said {
		t.Errorf("refusal = %v %q %q, want %v %q %q", refused.Code(), detail, refused.Message(), code, kind, said)
	}
}

// TestWritesRunTheRulesOfEveryEntryField verifies that a whole table, an entry and a field of an entry pass every rule their fields
// declare: a value of the wrong kind, a needed field left blank, and a name the table does not take are refused with a whole sentence
// that names the entry, and a field written on a complete entry is saved and read back with its table.
func TestWritesRunTheRulesOfEveryEntryField(t *testing.T) {
	s, cfg := rulesFixture(t)
	ctx := context.Background()
	set := func(key, value string) error {
		_, err := s.Set(ctx, &configv1.SetRequest{Key: key, Value: value})
		return err
	}
	refusedWith(t, set("net.servers", "{one: {command: run, enabled: 5}}"), connect.CodeInvalidArgument, "",
		"Servers one: Enabled must be on or off.")
	refusedWith(t, set("net.servers.one", "{command: run, port: 70000}"), connect.CodeInvalidArgument, "",
		"Servers one: Port takes 1 to 65,535.")
	refusedWith(t, set("net.servers", "{one: {port: 8080}}"), connect.CodeInvalidArgument, "", "Servers one: Command is required.")
	refusedWith(t, set("net.servers.two", "{port: 8080}"), connect.CodeInvalidArgument, "", "Servers two: Command is required.")
	refusedWith(t, set("net.servers.two.port", "8080"), connect.CodeInvalidArgument, "", "Servers two: Command is required.")
	refusedWith(t, set("net.routes", "[{target: b}]"), connect.CodeInvalidArgument, "", "Routes route 1: Path is required.")
	refusedWith(t, set("net.headers", "{X-Custom: abc}"), connect.CodeInvalidArgument, "",
		"Headers takes no header named X-Custom. Nothing was changed. Valid headers: Authorization and Accept.")
	if cfg.Stored("net.servers") != nil || cfg.Stored("net.routes") != nil || cfg.Stored("net.headers") != nil {
		t.Fatalf("refused writes saved something: servers %v, routes %v, headers %v", cfg.Stored("net.servers"), cfg.Stored("net.routes"),
			cfg.Stored("net.headers"))
	}
	// A name the table lists is taken in any letter case.
	if err := set("net.headers", "{accept: text/plain}"); err != nil {
		t.Fatalf("listed header in another case refused: %v", err)
	}
	if err := set("net.servers", "{one: {command: run}}"); err != nil {
		t.Fatal(err)
	}
	answer, err := s.Set(ctx, &configv1.SetRequest{Key: "net.servers.one.port", Value: "8080"})
	if err != nil {
		t.Fatalf("field of a complete entry refused: %v", err)
	}
	if got := config.Dig(cfg.Stored("net.servers"), "one.port"); got != 8080 {
		t.Errorf("port stored as %v, want 8080", got)
	}
	var keys []string
	for _, setting := range answer.GetSettings() {
		keys = append(keys, setting.GetKey())
	}
	if !slices.Equal(keys, []string{"net.servers.one.port", "net.servers"}) || answer.GetNote() != "Saved Port." {
		t.Errorf("Set read back %v with note %q, want the field, then its table, and Saved Port.", keys, answer.GetNote())
	}
	// A record that holds every needed field is saved.
	if err := set("net.routes", "[{path: /a, target: b}]"); err != nil {
		t.Fatalf("complete record refused: %v", err)
	}
}

// TestTheFieldsOfADottedEntryAreWrittenInPlace verifies the writes to the fields of an entry whose name holds a dot: a field written in
// another letter case is stored in its declared spelling, resetting the last field of a group removes the group, resetting the last
// field the entry holds keeps the entry as an empty one, and the mask sent back for a secret field keeps the stored secret.
func TestTheFieldsOfADottedEntryAreWrittenInPlace(t *testing.T) {
	s, cfg := rulesFixture(t)
	ctx := context.Background()
	set := func(key, value string) {
		t.Helper()
		if _, err := s.Set(ctx, &configv1.SetRequest{Key: key, Value: value}); err != nil {
			t.Fatalf("Set(%s, %s): %v", key, value, err)
		}
	}
	entry := func() map[string]any {
		t.Helper()
		held, _ := cfg.Stored("net.apis").(map[string]any)
		one, ok := held["api.prod"].(map[string]any)
		if !ok {
			t.Fatalf("interfaces = %v, want the entry api.prod", held)
		}
		return one
	}
	escaped := "net.apis." + config.Escape("api.prod")
	set("net.apis", "{api.prod: {command: npx}}")
	set(escaped+".OAuth.Client_ID", "abc")
	if got := entry(); !reflect.DeepEqual(got, map[string]any{"command": "npx", "oauth": map[string]any{"client_id": "abc"}}) {
		t.Fatalf("entry = %v, want the client in its declared spelling", got)
	}
	set(escaped+".oauth.client_id", "null")
	if got := entry(); !reflect.DeepEqual(got, map[string]any{"command": "npx"}) {
		t.Fatalf("entry = %v, want the emptied group removed", got)
	}
	set(escaped+".command", "null")
	if got := entry(); len(got) != 0 {
		t.Fatalf("entry = %v, want it kept empty", got)
	}
	set(escaped+".oauth.secret", "a-secret-of-some-length")
	kept := config.Dig(entry(), "oauth.secret")
	if text, _ := kept.(string); !config.Referencing(text) {
		t.Fatalf("secret stored as %v, want a reference to the keys file", kept)
	}
	set(escaped+".oauth.secret", config.Hidden)
	if got := config.Dig(entry(), "oauth.secret"); got != kept {
		t.Errorf("secret after the mask was sent back = %v, want %v", got, kept)
	}
}

// TestWritesRefuseWhatAFeatureManages verifies that a custom setting, a custom field of an entry and an entry of a custom table are
// refused through Set, Put, SetAll and a section write with the error detail config_custom, while an entry that keeps its custom field
// as it is is saved.
func TestWritesRefuseWhatAFeatureManages(t *testing.T) {
	s, cfg := rulesFixture(t)
	ctx := context.Background()
	managed := "Managed is managed by Network servers. Change it with icebath.net.v1.NetService."
	_, err := s.Set(ctx, &configv1.SetRequest{Key: "net.managed", Value: "x"})
	refusedWith(t, err, connect.CodeFailedPrecondition, CustomRefusal, managed)
	_, err = s.Put(ctx, &configv1.PutRequest{Key: "net.managed", Value: "x"})
	refusedWith(t, err, connect.CodeFailedPrecondition, CustomRefusal, managed)
	_, err = s.SetAll(ctx, &configv1.SetAllRequest{Values: []*configv1.KeyValue{{Key: "net.tries", Value: "4"}, {Key: "net.managed", Value: "x"}}})
	refusedWith(t, err, connect.CodeFailedPrecondition, CustomRefusal, managed)
	_, err = s.Set(ctx, &configv1.SetRequest{Key: "net", Value: "{tries: 4, managed: x}"})
	refusedWith(t, err, connect.CodeFailedPrecondition, CustomRefusal, managed)
	_, err = s.Set(ctx, &configv1.SetRequest{Key: "net.pool.a", Value: "{weight: 2}"})
	refusedWith(t, err, connect.CodeFailedPrecondition, CustomRefusal, "Pool is managed by the feature that owns it, so settings cannot change it.")
	_, err = s.Set(ctx, &configv1.SetRequest{Key: "net.servers.one.token_ref", Value: "x"})
	refusedWith(t, err, connect.CodeFailedPrecondition, CustomRefusal,
		"Token reference is managed by the feature that owns it, so settings cannot change it.")
	_, err = s.Set(ctx, &configv1.SetRequest{Key: "net.servers", Value: "{one: {command: run, token_ref: x}}"})
	refusedWith(t, err, connect.CodeFailedPrecondition, CustomRefusal,
		"Token reference is managed by the feature that owns it, so settings cannot change it.")
	if cfg.Stored("net.tries") != nil || cfg.Stored("net.managed") != nil || cfg.Stored("net.servers") != nil {
		t.Fatal("a refused write saved something")
	}
	// The feature itself wrote the custom field, and a write that keeps it as it is changes the rest of the entry.
	if err := cfg.Set("net.servers", map[string]any{"one": map[string]any{"command": "run", "token_ref": "ref-1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(ctx, &configv1.SetRequest{Key: "net.servers", Value: "{one: {command: go, token_ref: ref-1}}"}); err != nil {
		t.Fatalf("write that keeps the custom field refused: %v", err)
	}
	if got := config.Dig(cfg.Stored("net.servers"), "one.command"); got != "go" {
		t.Errorf("command = %v, want go", got)
	}
}

// TestWritesAskConsentBeforeATogglesTurnsOn verifies that turning on a toggle that asks for consent is refused with the error detail
// config_consent and its consent text unless the request says the person confirmed it, through Set, Put, SetAll and a toggle field
// of an entry, that it is saved once confirmed, and that turning it off never needs it.
func TestWritesAskConsentBeforeATogglesTurnsOn(t *testing.T) {
	s, cfg := rulesFixture(t)
	ctx := context.Background()
	public := publicConsent + " Confirm to enable it."
	_, err := s.Set(ctx, &configv1.SetRequest{Key: "net.public", Value: "true"})
	refusedWith(t, err, connect.CodeFailedPrecondition, ConsentRefusal, public)
	_, err = s.Put(ctx, &configv1.PutRequest{Key: "net.public", Value: "on"})
	refusedWith(t, err, connect.CodeFailedPrecondition, ConsentRefusal, public)
	_, err = s.SetAll(ctx, &configv1.SetAllRequest{Values: []*configv1.KeyValue{{Key: "net.public", Value: "true"}}})
	refusedWith(t, err, connect.CodeFailedPrecondition, ConsentRefusal, public)
	shared := sharedConsent + " Confirm to enable it."
	_, err = s.Set(ctx, &configv1.SetRequest{Key: "net.servers", Value: "{one: {command: run, shared: true}}"})
	refusedWith(t, err, connect.CodeFailedPrecondition, ConsentRefusal, shared)
	if cfg.Stored("net.public") != nil || cfg.Stored("net.servers") != nil {
		t.Fatal("a toggle turned on without consent")
	}
	if _, err := s.Set(ctx, &configv1.SetRequest{Key: "net.public", Value: "true", Consented: true}); err != nil {
		t.Fatalf("confirmed toggle refused: %v", err)
	}
	if cfg.Stored("net.public") != true {
		t.Errorf("public = %v, want true", cfg.Stored("net.public"))
	}
	if _, err := s.Set(ctx, &configv1.SetRequest{Key: "net.public", Value: "false"}); err != nil {
		t.Fatalf("turning the toggle off asked for consent: %v", err)
	}
	if _, err := s.Set(ctx, &configv1.SetRequest{Key: "net.servers", Value: "{one: {command: run, shared: true}}", Consented: true}); err != nil {
		t.Fatalf("confirmed toggle field refused: %v", err)
	}
	// A toggle that is on stays on with no consent asked, and turns off without it.
	if _, err := s.Set(ctx, &configv1.SetRequest{Key: "net.servers.one", Value: "{command: go, shared: true}"}); err != nil {
		t.Fatalf("toggle field already on asked for consent: %v", err)
	}
	if _, err := s.Set(ctx, &configv1.SetRequest{Key: "net.servers.one.shared", Value: "false"}); err != nil {
		t.Fatalf("turning the toggle field off asked for consent: %v", err)
	}
	_, err = s.Set(ctx, &configv1.SetRequest{Key: "net.servers.one.shared", Value: "true"})
	refusedWith(t, err, connect.CodeFailedPrecondition, ConsentRefusal, shared)
}

// TestWritesCountABareNumberInTheTag verifies that the unit tag a client sends back counts a bare number in that unit through Set and
// SetAll: 3 with tag GiB is 3221225472 bytes, 50 with tag % is a share of 0.5 and 2 with tag min is 120 seconds.
func TestWritesCountABareNumberInTheTag(t *testing.T) {
	s, cfg := rulesFixture(t)
	ctx := context.Background()
	if _, err := s.Set(ctx, &configv1.SetRequest{Key: "net.size", Value: "3", Tag: "GiB"}); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored("net.size"); got != 3221225472 {
		t.Errorf("size = %v, want 3221225472", got)
	}
	if _, err := s.SetAll(ctx, &configv1.SetAllRequest{Values: []*configv1.KeyValue{{Key: "net.share", Value: "50", Tag: "%"},
		{Key: "net.wait", Value: "2", Tag: "min"}}}); err != nil {
		t.Fatal(err)
	}
	if share, wait := cfg.Stored("net.share"), cfg.Stored("net.wait"); share != 0.5 || wait != 120 {
		t.Errorf("share = %v, wait = %v, want 0.5 and 120", share, wait)
	}
	// With no tag, a YAML number counts in the setting's own unit.
	if _, err := s.Set(ctx, &configv1.SetRequest{Key: "net.share", Value: "0.25"}); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored("net.share"); got != 0.25 {
		t.Errorf("share = %v, want 0.25", got)
	}
}

// TestSetAllSavesEveryKeyOrNone verifies SetAll: a key given twice is refused, one refused key leaves every other key and every keys
// file variable as it was, and a save reads back every key written with a note that names the variable overriding a value.
func TestSetAllSavesEveryKeyOrNone(t *testing.T) {
	s, cfg := rulesFixture(t)
	ctx := context.Background()
	values := func(pairs ...string) []*configv1.KeyValue {
		var out []*configv1.KeyValue
		for i := 0; i+1 < len(pairs); i += 2 {
			out = append(out, &configv1.KeyValue{Key: pairs[i], Value: pairs[i+1]})
		}
		return out
	}
	_, err := s.SetAll(ctx, &configv1.SetAllRequest{Values: values("net.tries", "2", "NET.TRIES", "3")})
	refusedWith(t, err, connect.CodeInvalidArgument, "", "net.tries and NET.TRIES name the same key. Nothing was changed. Give each key once.")
	_, err = s.SetAll(ctx, &configv1.SetAllRequest{})
	refusedWith(t, err, connect.CodeInvalidArgument, "", "SetAll needs at least one key and value. Nothing was changed.")
	// A value one rule refuses stops every write before anything is saved.
	_, err = s.SetAll(ctx, &configv1.SetAllRequest{Values: values("NET_TOKEN", "plain-token-value", "net.tries", "5", "net.tries2", "1")})
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("unknown key error = %v, want CodeNotFound", err)
	}
	// A guard that refuses one value once every rule passed stops the save, and the keys file variable saved first is put back.
	refusal := errors.New("That address is refused.")
	cfg.Guard("net.home", config.Guard{Check: func(_ *config.Config, _ string, value any) error {
		if value == "https://refused.example" {
			return refusal
		}
		return nil
	}})
	_, err = s.SetAll(ctx, &configv1.SetAllRequest{Values: values("NET_TOKEN", "plain-token-value", "net.tries", "5",
		"net.home", "https://refused.example")})
	if err == nil || !strings.Contains(err.Error(), "That address is refused.") {
		t.Fatalf("guarded SetAll error = %v, want the guard's refusal", err)
	}
	if _, held := cfg.Dotenv()["NET_TOKEN"]; held || cfg.Stored("net.tries") != nil || cfg.Stored("net.home") != nil {
		t.Fatalf("a refused SetAll saved something: NET_TOKEN %v, tries %v, home %v", held, cfg.Stored("net.tries"), cfg.Stored("net.home"))
	}
	t.Setenv("NET_REGION", "eu")
	answer, err := s.SetAll(ctx, &configv1.SetAllRequest{Values: values("NET_TOKEN", "plain-token-value", "net.tries", "5", "net.wait", "60",
		"net.region", "us")})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Dotenv()["NET_TOKEN"] != "plain-token-value" || cfg.Stored("net.tries") != 5 || cfg.Stored("net.wait") != 60 ||
		cfg.Stored("net.region") != "us" {
		t.Fatalf("SetAll saved NET_TOKEN %q, tries %v, wait %v, region %v", cfg.Dotenv()["NET_TOKEN"], cfg.Stored("net.tries"),
			cfg.Stored("net.wait"), cfg.Stored("net.region"))
	}
	var keys []string
	for _, setting := range answer.GetSettings() {
		keys = append(keys, setting.GetKey())
	}
	if !slices.Equal(keys, []string{"net.tries", "net.wait", "net.region"}) {
		t.Errorf("SetAll read back %v, want each setting written", keys)
	}
	want := "Saved Tries and Wait. Saved Region, but the environment variable NET_REGION overrides it."
	if answer.GetNote() != want {
		t.Errorf("SetAll note = %q, want %q", answer.GetNote(), want)
	}
}
