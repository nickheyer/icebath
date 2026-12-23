package sessions

import (
	"encoding/json"
	"errors"
	"maps"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

const (
	// retryDerivedSaved is an owner-resolved alias create with derived route fields.
	retryDerivedSaved = `{"base_url":"http://endpoint-1.invalid/v1","model":"resolved-1","model_requested":"alias-key","provider":"custom",` +
		`"route_derived":["base_url","provider"],"source":"cli"}`
	// retryRotated is the same alias create after the alias moved to another endpoint and model.
	retryRotated = `{"base_url":"http://endpoint-2.invalid/v1","model":"resolved-2","model_requested":"alias-key","provider":"custom",` +
		`"route_derived":["base_url","provider"],"source":"cli"}`
	// retryPathRules retains PATH and treats TOKEN names as credentials.
	retryPathRules = `{"behaviour":[],"names":["PATH"],"prefixes":[],"secret":["TOKEN"]}`
)

// retryFrozen constructs a Frozen value from non-empty request, env, and rules JSON strings.
func retryFrozen(request, env, rules string) Frozen {
	saved := Frozen{Request: request}
	if env != "" {
		saved.Env = &env
	}
	if rules != "" {
		saved.Rules = &rules
	}
	return saved
}

// retryDecoded parses text via jsonx.DecodeLoose, failing the test on error.
func retryDecoded(t *testing.T, text string) any {
	t.Helper()
	decoded, err := jsonx.DecodeLoose([]byte(text))
	if err != nil {
		t.Fatalf("DecodeLoose(%q): %v", text, err)
	}
	return decoded
}

// retryRefused fails the test unless err is a storage_unavailable refusal.
func retryRefused(t *testing.T, err error, label string) {
	t.Helper()
	var refusal *fault.Refusal
	if !errors.As(err, &refusal) || refusal.Reason != fault.ReasonStorageUnavailable {
		t.Errorf("%s: err = %v, want storage_unavailable refusal", label, err)
	}
}

// TestSameCreateRequestAsTheClientSentIt verifies request matching, route_derived stripping, and Python JSON equality.
func TestSameCreateRequestAsTheClientSentIt(t *testing.T) {
	for _, c := range []struct {
		label, saved, retry string
		want                bool
	}{
		{"desktop mark and resolved model", `{"model":"resolved","model_requested":"alias","base_url":"https://a","desktop_local":true}`,
			`{"model":"other","model_requested":"alias","base_url":"https://b"}`, true},
		{"identical request", `{"kind":"launch","n":1}`, `{"kind":"launch","n":1}`, true},
		{"changed request", `{"kind":"launch","n":1}`, `{"kind":"launch","n":2}`, false},
		{"key order and Python equality", `{"n":1,"flags":[1.0,true],"x":{"a":0}}`, `{"x":{"a":false},"flags":[1,1],"n":1.0}`, true},
		{"nested NaN", `{"x":[NaN]}`, `{"x":[NaN]}`, true},
		{"plain model keeps model and base_url", `{"model":"model-a","base_url":"https://a"}`, `{"model":"model-a","base_url":"https://b"}`,
			false},
		{"different plain model", `{"model":"model-a","source":"cli"}`, `{"model":"model-b","source":"cli"}`, false},
		{"endpoint rotation under route_derived", retryDerivedSaved, retryRotated, true},
		{"client adds a route field", retryDerivedSaved, `{"base_url":"http://endpoint-1.invalid/v1","model":"resolved-1",` +
			`"model_requested":"alias-key","provider":"custom","route_derived":["provider"],"source":"cli"}`, false},
		{"different alias", retryDerivedSaved, strings.Replace(retryDerivedSaved, `"model_requested":"alias-key"`,
			`"model_requested":"other-alias"`, 1), false},
		{"route_derived order counts", retryDerivedSaved, strings.Replace(retryDerivedSaved, `["base_url","provider"]`,
			`["provider","base_url"]`, 1), false},
		{"receipt from before route_derived", `{"base_url":"http://endpoint-1.invalid/v1","model":"resolved-1",` +
			`"model_requested":"alias-key","provider":"custom","source":"cli"}`, retryRotated, true},
		{"same-name receipt from before model_requested", `{"base_url":"http://endpoint-1.invalid/v1","model":"same-name","source":"cli"}`,
			`{"base_url":"http://endpoint-1.invalid/v1","model":"same-name","model_requested":"same-name","route_derived":["base_url"],` +
				`"source":"cli"}`, true},
		{"same-name retry with another endpoint", `{"base_url":"http://endpoint-1.invalid/v1","model":"same-name","source":"cli"}`,
			`{"base_url":"http://endpoint-2.invalid/v1","model":"same-name","model_requested":"same-name","route_derived":["base_url"],` +
				`"source":"cli"}`, false},
		{"same-name fallback against the full saved text", `{"desktop_local":true,"model":"same-name"}`,
			`{"model":"same-name","model_requested":"same-name"}`, false},
		{"plain receipt and a same-name retry", `{"model":"same-name"}`, `{"model":"same-name","model_requested":"same-name"}`, true},
		{"route_derived text splits into characters", `{"model":"m-1","model_requested":"a","route_derived":"xy","x":1,"y":2,"z":3}`,
			`{"model":"m-2","model_requested":"a","route_derived":"xy","x":5,"y":6,"z":3}`, true},
		{"route_derived object gives its keys", `{"model":"m-1","model_requested":"a","route_derived":{"x":0},"x":1}`,
			`{"model":"m-2","model_requested":"a","route_derived":{"x":0},"x":2}`, true},
		{"route_derived list skips numbers and null", `{"model":"m-1","model_requested":"a","route_derived":["x",1,null],"x":1}`,
			`{"model":"m-2","model_requested":"a","route_derived":["x",1,null],"x":2}`, true},
		{"route_derived without model_requested compares as a field", `{"route_derived":1,"x":1}`, `{"route_derived":1,"x":1}`, true},
	} {
		got, err := SameCreateRequest(c.saved, c.retry)
		if err != nil || got != c.want {
			t.Errorf("%s: SameCreateRequest = %v, %v, want %v", c.label, got, err, c.want)
		}
	}
}

// TestSameCreateRequestRefusesUnreadableText verifies storage_unavailable refusals on malformed JSON or invalid route_derived.
func TestSameCreateRequestRefusesUnreadableText(t *testing.T) {
	for _, c := range []struct{ label, saved, retry string }{
		{"saved text is not JSON", `{`, `{}`},
		{"saved text is a list", `[]`, `{}`},
		{"retry text is not an object", `{}`, `"text"`},
		{"retry text is not JSON", `{}`, `{"a":`},
		{"route_derived number with model_requested", `{"model":"m","model_requested":"a","route_derived":1}`,
			`{"model":"m","model_requested":"a","route_derived":1}`},
		{"route_derived bool with model_requested in retry only", `{"route_derived":true}`, `{"model_requested":"a"}`},
		{"route_derived list with list item", `{"model":"m","model_requested":"a","route_derived":[["x"]]}`, `{}`},
		{"route_derived list with object item", `{"model":"m","model_requested":"a","route_derived":[{"x":1}]}`, `{}`},
	} {
		got, err := SameCreateRequest(c.saved, c.retry)
		if got {
			t.Errorf("%s: SameCreateRequest = true", c.label)
		}
		retryRefused(t, err, c.label)
	}
}

// TestSameClientEnvFrozenRules verifies client_env matching against frozen filtering rules.
func TestSameClientEnvFrozenRules(t *testing.T) {
	saved := retryFrozen(`{}`, `{"PATH":"/bin"}`, retryPathRules)
	for _, c := range []struct {
		label   string
		request any
		want    bool
	}{
		{"same map", retryDecoded(t, `{"client_env":{"PATH":"/bin"}}`), true},
		{"dropped names", retryDecoded(t, `{"client_env":{"PATH":"/bin","API_TOKEN":"dropped","OTHER":"dropped"}}`), true},
		{"Go map parameters", map[string]any{"client_env": map[string]any{"PATH": "/bin", "API_TOKEN": "dropped"}}, true},
		{"Go text map", map[string]any{"client_env": map[string]string{"PATH": "/bin"}}, true},
		{"changed value", retryDecoded(t, `{"client_env":{"PATH":"/usr/bin"}}`), false},
		{"missing name", retryDecoded(t, `{"client_env":{}}`), false},
		{"no client_env", retryDecoded(t, `{}`), false},
		{"nil parameters", nil, false},
		{"client_env list", retryDecoded(t, `{"client_env":["PATH"]}`), false},
		{"client_env null", retryDecoded(t, `{"client_env":null}`), false},
		{"value that is not text", retryDecoded(t, `{"client_env":{"PATH":1}}`), false},
	} {
		got, err := SameClientEnv(saved, c.request)
		if err != nil || got != c.want {
			t.Errorf("%s: SameClientEnv = %v, %v, want %v", c.label, got, err, c.want)
		}
	}
}

// TestSameClientEnvPresence verifies empty vs absent client_env matching.
func TestSameClientEnvPresence(t *testing.T) {
	none := retryFrozen(`{}`, "", "")
	empty := retryFrozen(`{}`, `{}`, retryPathRules)
	for _, c := range []struct {
		label   string
		saved   Frozen
		request any
		want    bool
	}{
		{"no environment and nil parameters", none, nil, true},
		{"no environment and no client_env", none, retryDecoded(t, `{"title":"x"}`), true},
		{"no environment and empty client_env", none, retryDecoded(t, `{"client_env":{}}`), false},
		{"no environment and null client_env", none, retryDecoded(t, `{"client_env":null}`), false},
		{"empty environment and empty client_env", empty, retryDecoded(t, `{"client_env":{}}`), true},
		{"empty environment and only dropped names", empty, retryDecoded(t, `{"client_env":{"OTHER":"x"}}`), true},
		{"empty environment and no client_env", empty, retryDecoded(t, `{}`), false},
	} {
		got, err := SameClientEnv(c.saved, c.request)
		if err != nil || got != c.want {
			t.Errorf("%s: SameClientEnv = %v, %v, want %v", c.label, got, err, c.want)
		}
	}
}

// TestSameClientEnvWithoutRules verifies full comparison without rules and mismatch on undecodable rules.
func TestSameClientEnvWithoutRules(t *testing.T) {
	for _, rules := range []string{"", "null"} {
		saved := retryFrozen(`{}`, `{"A":"1"}`, rules)
		if got, err := SameClientEnv(saved, retryDecoded(t, `{"client_env":{"A":"1"}}`)); err != nil || !got {
			t.Errorf("rules %q: identical map gave %v, %v", rules, got, err)
		}
		if got, err := SameClientEnv(saved, retryDecoded(t, `{"client_env":{"A":"1","B":"2"}}`)); err != nil || got {
			t.Errorf("rules %q: extra key gave %v, %v", rules, got, err)
		}
	}
	for _, rules := range []string{`{`, `{"behaviour":[1e`, strings.Repeat("9", 4301)} {
		saved := retryFrozen(`{}`, `{"PATH":"/bin"}`, rules)
		if got, err := SameClientEnv(saved, retryDecoded(t, `{"client_env":{"PATH":"/bin"}}`)); err != nil || got {
			t.Errorf("undecodable rules %.20q: SameClientEnv = %v, %v, want false", rules, got, err)
		}
	}
}

// TestSameClientEnvLimits verifies variable count (256) and character (262144) limits before rule filtering.
func TestSameClientEnvLimits(t *testing.T) {
	many := map[string]any{}
	for i := range 257 {
		many["V"+strconv.Itoa(i)] = "x"
	}
	stored, err := json.Marshal(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	saved := retryFrozen(`{}`, string(stored), retryPathRules)
	if got, err := SameClientEnv(saved, map[string]any{"client_env": many}); err != nil || got {
		t.Errorf("257 dropped names: SameClientEnv = %v, %v, want false", got, err)
	}
	delete(many, "V0")
	if got, err := SameClientEnv(saved, map[string]any{"client_env": many}); err != nil || !got {
		t.Errorf("256 dropped names: SameClientEnv = %v, %v, want true", got, err)
	}
	for _, c := range []struct {
		label, value string
		want         bool
	}{
		{"ASCII at the limit", strings.Repeat("x", 262143), true},
		{"ASCII past the limit", strings.Repeat("x", 262144), false},
		{"two-byte characters at the limit", strings.Repeat("é", 262143), true},
		{"two-byte characters past the limit", strings.Repeat("é", 262144), false},
	} {
		text, err := json.Marshal(map[string]string{"A": c.value})
		if err != nil {
			t.Fatal(err)
		}
		saved := retryFrozen(`{}`, string(text), "")
		got, err := SameClientEnv(saved, map[string]any{"client_env": map[string]any{"A": c.value}})
		if err != nil || got != c.want {
			t.Errorf("%s: SameClientEnv = %v, %v, want %v", c.label, got, err, c.want)
		}
	}
	surrogates := `{"A":"` + strings.Repeat(`\ud800`, 262143) + `"}`
	saved = retryFrozen(`{}`, surrogates, "")
	if got, err := SameClientEnv(saved, retryDecoded(t, `{"client_env":`+surrogates+`}`)); err != nil || !got {
		t.Errorf("lone surrogates at the limit: SameClientEnv = %v, %v, want true", got, err)
	}
}

// TestSameClientEnvSecretRules verifies frozen credential fragment matching, null fallback, behaviour exceptions, and prefixes.
func TestSameClientEnvSecretRules(t *testing.T) {
	for _, c := range []struct {
		label, rules, stored, sent string
		want                       bool
	}{
		{"null secret uses current list", `{"behaviour":[],"names":["MY_PAßWORD","PATH"],"prefixes":[],"secret":null}`,
			`{"PATH":"/bin"}`, `{"PATH":"/bin","MY_PAßWORD":"x"}`, true},
		{"empty secret keeps token name", `{"behaviour":[],"names":["API_TOKEN"],"prefixes":[],"secret":[]}`, `{"API_TOKEN":"t"}`,
			`{"API_TOKEN":"t"}`, true},
		{"empty secret counts token name", `{"behaviour":[],"names":["API_TOKEN"],"prefixes":[],"secret":[]}`, `{}`,
			`{"API_TOKEN":"t"}`, false},
		{"frozen list without KEY", `{"behaviour":[],"names":["API_KEY"],"prefixes":[],"secret":["TOKEN"]}`, `{"API_KEY":"k"}`,
			`{"API_KEY":"k"}`, true},
		{"behaviour name matching credential", `{"behaviour":["ICEBATH_X_TOKEN"],"names":[],"prefixes":[],"secret":["TOKEN"]}`,
			`{"ICEBATH_X_TOKEN":"v"}`, `{"ICEBATH_X_TOKEN":"v"}`, true},
		{"listed ICEBATH_ name", `{"behaviour":[],"names":["ICEBATH_HOME"],"prefixes":[],"secret":[]}`, `{}`,
			`{"ICEBATH_HOME":"/h"}`, true},
		{"prefix with credential", `{"behaviour":[],"names":[],"prefixes":["NODE_"],"secret":["TOKEN"]}`, `{"NODE_PATH":"/n"}`,
			`{"NODE_PATH":"/n","NODE_AUTH_TOKEN":"t"}`, true},
		{"lowercase fragment matches nothing", `{"behaviour":[],"names":["API_TOKEN"],"prefixes":[],"secret":["token"]}`,
			`{"API_TOKEN":"t"}`, `{"API_TOKEN":"t"}`, true},
	} {
		saved := retryFrozen(`{}`, c.stored, c.rules)
		got, err := SameClientEnv(saved, retryDecoded(t, `{"client_env":`+c.sent+`}`))
		if err != nil || got != c.want {
			t.Errorf("%s: SameClientEnv = %v, %v, want %v", c.label, got, err, c.want)
		}
	}
}

// TestSameClientEnvRefusesDamagedRecords verifies storage_unavailable refusals on corrupt frozen records or invalid parameters.
func TestSameClientEnvRefusesDamagedRecords(t *testing.T) {
	sent := retryDecoded(t, `{"client_env":{"PATH":"/bin"}}`)
	for _, c := range []struct {
		label   string
		saved   Frozen
		request any
	}{
		{"stored environment is not JSON", retryFrozen(`{}`, `{`, retryPathRules), sent},
		{"rules are an empty object", retryFrozen(`{}`, `{"PATH":"/bin"}`, `{}`), sent},
		{"rules are a list", retryFrozen(`{}`, `{"PATH":"/bin"}`, `[]`), sent},
		{"rules without secret", retryFrozen(`{}`, `{"PATH":"/bin"}`, `{"behaviour":[],"names":["PATH"],"prefixes":[]}`), sent},
		{"rules with null names", retryFrozen(`{}`, `{"PATH":"/bin"}`, `{"behaviour":[],"names":null,"prefixes":[],"secret":[]}`), sent},
		{"rules with number name", retryFrozen(`{}`, `{"PATH":"/bin"}`, `{"behaviour":[],"names":[1],"prefixes":[],"secret":[]}`), sent},
		{"rules nested too deep", retryFrozen(`{}`, `{"PATH":"/bin"}`, strings.Repeat("[", 10001)), sent},
		{"parameters are a list", retryFrozen(`{}`, `{"PATH":"/bin"}`, retryPathRules), []any{}},
		{"parameters are text", retryFrozen(`{}`, `{"PATH":"/bin"}`, retryPathRules), "client_env"},
	} {
		got, err := SameClientEnv(c.saved, c.request)
		if got {
			t.Errorf("%s: SameClientEnv = true", c.label)
		}
		retryRefused(t, err, c.label)
	}
	saved := retryFrozen(`{}`, `{}`, `{}`)
	if got, err := SameClientEnv(saved, retryDecoded(t, `{"client_env":{}}`)); err != nil || !got {
		t.Errorf("empty map under empty rules: SameClientEnv = %v, %v, want true", got, err)
	}
}

// TestSameCreateRetry verifies combined request and client_env matching and short-circuiting on request mismatch.
func TestSameCreateRetry(t *testing.T) {
	saved := retryFrozen(`{"model":"model-a"}`, `{"PATH":"/bin"}`, retryPathRules)
	for _, c := range []struct {
		label, retry, request string
		want                  bool
	}{
		{"both halves match", `{"model":"model-a"}`, `{"client_env":{"PATH":"/bin","OTHER":"x"}}`, true},
		{"request differs", `{"model":"model-b"}`, `{"client_env":{"PATH":"/bin"}}`, false},
		{"environment differs", `{"model":"model-a"}`, `{"client_env":{"PATH":"/usr/bin"}}`, false},
	} {
		got, err := SameCreateRetry(saved, c.retry, retryDecoded(t, c.request))
		if err != nil || got != c.want {
			t.Errorf("%s: SameCreateRetry = %v, %v, want %v", c.label, got, err, c.want)
		}
	}
	damaged := retryFrozen(`{"model":"model-a"}`, `{`, retryPathRules)
	if got, err := SameCreateRetry(damaged, `{"model":"model-b"}`, nil); err != nil || got {
		t.Errorf("differing request with corrupt environment: SameCreateRetry = %v, %v, want false", got, err)
	}
	got, err := SameCreateRetry(damaged, `{"model":"model-a"}`, retryDecoded(t, `{"client_env":{"PATH":"/bin"}}`))
	if got {
		t.Error("matching request with corrupt environment: SameCreateRetry = true")
	}
	retryRefused(t, err, "matching request with corrupt environment")
}

// TestNormaliseClientEnv verifies type validation, limits, and rule filtering in NormaliseClientEnv.
func TestNormaliseClientEnv(t *testing.T) {
	for _, value := range []any{nil, "PATH", []any{"PATH"}, (*jsonx.Object)(nil), map[string]any{"PATH": 1}, map[string]any{"PATH": nil}} {
		if _, err := NormaliseClientEnv(value, nil); !errors.Is(err, ErrClientEnv) {
			t.Errorf("NormaliseClientEnv(%#v) error = %v, want ErrClientEnv", value, err)
		}
	}
	if _, err := NormaliseClientEnv(map[string]any{"A": strings.Repeat("x", 262144)}, nil); !errors.Is(err, tools.ErrClient) {
		t.Errorf("oversized map error = %v, want tools.ErrClient", err)
	}
	rules := &tools.Client{Behaviour: []string{"ICEBATH_EPHEMERAL_SYSTEM_PROMPT"}, Names: []string{"PATH"}, Prefixes: []string{"NODE_"},
		Secret: []string{"TOKEN"}}
	got, err := NormaliseClientEnv(retryDecoded(t, `{"PATH":"/bin","NODE_AUTH_TOKEN":"t","NODE_PATH":"/n","HOME":"/h",`+
		`"ICEBATH_EPHEMERAL_SYSTEM_PROMPT":"p","ICEBATH_HOME":"/i"}`), rules)
	want := map[string]string{"PATH": "/bin", "NODE_PATH": "/n", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "p"}
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("NormaliseClientEnv = %v, %v, want %v", got, err, want)
	}
	all, err := NormaliseClientEnv(map[string]string{"A": "1", "API_TOKEN": "t"}, nil)
	if err != nil || len(all) != 2 {
		t.Errorf("NormaliseClientEnv(nil rules) = %v, %v, want both keys", all, err)
	}
}

// TestSecretEnvName verifies Unicode case-folding, partial matches, and invalid UTF-8 bytes in SecretEnvName.
func TestSecretEnvName(t *testing.T) {
	for name, want := range map[string]bool{
		"API_KEY": true, "github_token": true, "MY_PAßWORD": true, "ſecret_file": true, "NODE_AUTH_TOKEN": true, "SENTRY_DSN": true,
		"x\xffKEY": true, "PATH": false, "BYPASS_CACHE": false, "COMPASS_DIR": false, "PASSENGER_HOST": false, "pass_word": false,
		"K\xffEY": false,
	} {
		if got := tools.SecretEnvName(name); got != want {
			t.Errorf("SecretEnvName(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestFreezeClientRulesJudgeTheRetry verifies FreezeClient filtering for local/remote clients and JSON round-tripping with SameClientEnv.
func TestFreezeClientRulesJudgeTheRetry(t *testing.T) {
	variables := map[string]string{"PATH": "/client/bin", "NODE_PATH": "/n", "NODE_AUTH_TOKEN": "t", "API_KEY": "k", "EXTRA": "e",
		"ICEBATH_HOME": "/h", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "p", "ICEBATH_PREFILL_MESSAGES_FILE": "/f", "OTHER": "o"}
	local, err := tools.FreezeClient(variables, true, []string{" EXTRA "})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"PATH": "/client/bin", "NODE_PATH": "/n", "EXTRA": "e", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "p",
		"ICEBATH_PREFILL_MESSAGES_FILE": "/f"}
	if !maps.Equal(local.Env, want) {
		t.Errorf("local.Env = %v, want %v", local.Env, want)
	}
	remote, err := tools.FreezeClient(variables, false, []string{"EXTRA"})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "p"}; !maps.Equal(remote.Env, want) {
		t.Errorf("remote.Env = %v, want %v", remote.Env, want)
	}
	env, err := json.Marshal(local.Env)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := json.Marshal(local)
	if err != nil {
		t.Fatal(err)
	}
	saved := retryFrozen(`{}`, string(env), string(rules))
	retried := map[string]any{}
	for name, value := range variables {
		retried[name] = value
	}
	if got, err := SameClientEnv(saved, map[string]any{"client_env": retried}); err != nil || !got {
		t.Errorf("matching shell: SameClientEnv = %v, %v, want true", got, err)
	}
	retried["GOPATH"] = "/go"
	if got, err := SameClientEnv(saved, map[string]any{"client_env": retried}); err != nil || got {
		t.Errorf("added toolchain variable: SameClientEnv = %v, %v, want false", got, err)
	}
	many := map[string]string{}
	for i := range 257 {
		many["V"+strconv.Itoa(i)] = "x"
	}
	if _, err := tools.FreezeClient(many, true, nil); !errors.Is(err, tools.ErrClient) {
		t.Errorf("257 variables: FreezeClient error = %v, want tools.ErrClient", err)
	}
}

// TestClientToolchain verifies Client.Toolchain and Client.Tools merging and credential scrubbing for local and remote clients.
func TestClientToolchain(t *testing.T) {
	base := map[string]string{"PATH": "/srv/bin", "GOPATH": "/srv/go", "NODE_OPTIONS": "x", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "srv",
		"ICEBATH_PREFILL_MESSAGES_FILE": "/srv/f", "HOME": "/h", "MY_TOKEN": "srv"}
	local := &tools.Client{Local: true, Names: []string{"GOPATH", "MY_TOKEN", "PATH"}, Prefixes: []string{"NODE_"},
		Env: map[string]string{"PATH": "/client/bin", "NODE_PATH": "/n", "ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "p"}}
	want := map[string]string{"PATH": "/client/bin", "NODE_PATH": "/n", "HOME": "/h", "MY_TOKEN": "srv"}
	if got := local.Toolchain(base); !maps.Equal(got, want) {
		t.Errorf("local Toolchain = %v, want %v", got, want)
	}
	if got, want := local.Tools(), map[string]string{"PATH": "/client/bin", "NODE_PATH": "/n"}; !maps.Equal(got, want) {
		t.Errorf("local Tools = %v, want %v", got, want)
	}
	local.Secret = []string{}
	if _, ok := local.Toolchain(base)["MY_TOKEN"]; ok {
		t.Error("MY_TOKEN was kept in base under an empty secret list")
	}
	pathless := &tools.Client{Local: true, Env: map[string]string{}, Names: []string{"PATH"}}
	if got := pathless.Toolchain(base)["PATH"]; got != "/srv/bin" {
		t.Errorf("client without PATH got PATH = %q, want /srv/bin", got)
	}
	remote := &tools.Client{Env: map[string]string{"ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "p"}, Names: []string{"GOPATH"}}
	got := remote.Toolchain(base)
	if _, ok := got["ICEBATH_EPHEMERAL_SYSTEM_PROMPT"]; ok || got["ICEBATH_PREFILL_MESSAGES_FILE"] != "/srv/f" || got["GOPATH"] != "/srv/go" {
		t.Errorf("remote Toolchain = %v", got)
	}
	if remote.Tools() != nil || (*tools.Client)(nil).Tools() != nil {
		t.Error("Tools returned non-nil map for remote or nil client")
	}
}
