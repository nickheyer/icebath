package icebath

import (
	"maps"
	"os"
	"runtime"
	"strconv"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
)

// TestASessionLearnsTheShellWithoutASecret verifies, against a server in this process, that Environment keeps what changes how a
// session behaves, the toolchain and the names the profile passes through, and never a secret, an icebath variable or another variable;
// that it names this computer and finds the client on the server's computer; that any variable icebath stamps on the processes it starts
// marks the process as launched, even empty; that more variables than a session takes are all dropped; and that it fills the three
// requests a session starts with, each with a copy of its own.
func TestASessionLearnsTheShellWithoutASecret(t *testing.T) {
	dir := isolated(t)
	srv := serving(t, ServerOptions{Dir: dir, Private: true})
	ctx := timed(t)
	c := clientOf(t, srv)
	if _, err := configv1connect.NewConfigServiceClient(c.Conn()).Set(ctx, &configv1.SetRequest{Key: terminalconfig.ClientEnvPassthrough,
		Value: "[SAMPLE_PASSED, SAMPLE_PAßWORD, ICEBATH_SAMPLE]"}); err != nil {
		t.Fatal(err)
	}
	markers := []string{terminal.LineageEnv, tools.DelegatedMarker, terminal.SpawnEnv}
	for _, name := range markers {
		unset(t, name)
	}
	t.Setenv("ICEBATH_EPHEMERAL_SYSTEM_PROMPT", "Answer briefly.")
	t.Setenv("GOPATH", "/sample/go")
	t.Setenv("NODE_SAMPLE_OPTION", "kept by prefix")
	t.Setenv("SAMPLE_PASSED", "kept")
	t.Setenv("SAMPLE_OTHER", "left")
	t.Setenv("NODE_AUTH_TOKEN", "sample-secret")
	// Upper-cased by full Unicode rules the name says PASSWORD, so it is a secret although the profile passes it through.
	t.Setenv("SAMPLE_PAßWORD", "sample-secret")
	t.Setenv("ICEBATH_SAMPLE", "icebath's own")
	got, err := c.Environment(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"ICEBATH_EPHEMERAL_SYSTEM_PROMPT": "Answer briefly.", "GOPATH": "/sample/go",
		"NODE_SAMPLE_OPTION": "kept by prefix", "SAMPLE_PASSED": "kept"} {
		if got.Env[name] != want {
			t.Errorf("Environment() keeps %s = %q, want %q", name, got.Env[name], want)
		}
	}
	for _, name := range []string{"SAMPLE_OTHER", "NODE_AUTH_TOKEN", "SAMPLE_PAßWORD", "ICEBATH_SAMPLE"} {
		if _, kept := got.Env[name]; kept {
			t.Errorf("Environment() keeps %s", name)
		}
	}
	if want, _ := os.Hostname(); got.Host != want {
		t.Errorf("Environment() names the host %q, want %q", got.Host, want)
	}
	if !got.Local || got.Launched || got.Over {
		t.Errorf("Environment() = local %t, launched %t, over %t, want a local client icebath did not start, within the limits", got.Local,
			got.Launched, got.Over)
	}
	if err := tools.CheckClient(got.Env); err != nil {
		t.Errorf("Environment() keeps more than a session takes: %v", err)
	}

	send, create, run := &agentv1.SendRequest{}, &sessionsv1.CreateRequest{}, &agentv1.RunRequest{}
	got.Send(send)
	got.Create(create)
	got.Run(run)
	if !maps.Equal(send.GetClientEnv(), got.Env) || send.GetClientHost() != got.Host || send.GetLaunched() != got.Launched {
		t.Errorf("Send() filled %v, want the environment", send)
	}
	if !maps.Equal(create.GetClientEnv().GetValues(), got.Env) || create.GetClientHost() != got.Host {
		t.Errorf("Create() filled %v, want the environment", create)
	}
	if !maps.Equal(run.GetClientEnv(), got.Env) || run.GetClientHost() != got.Host || run.GetLaunched() != got.Launched {
		t.Errorf("Run() filled %v, want the environment", run)
	}
	send.ClientEnv["SAMPLE_ADDED"] = "changed"
	if _, shared := got.Env["SAMPLE_ADDED"]; shared {
		t.Error("a request filled by Send() shares its variables with the environment")
	}

	for _, name := range markers {
		t.Run("LaunchedBy"+name, func(t *testing.T) {
			t.Setenv(name, "")
			marked, err := c.Environment(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			if !marked.Launched {
				t.Errorf("Environment() with %s set says icebath did not start this process", name)
			}
		})
	}

	t.Run("TooManyVariables", func(t *testing.T) {
		for i := range tools.ClientMaxNames + 1 {
			t.Setenv("NODE_SAMPLE_"+strconv.Itoa(i), "kept by prefix")
		}
		over, err := c.Environment(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		if !over.Over || len(over.Env) != 0 {
			t.Errorf("Environment() with more variables than a session takes keeps %d, over %t, want none, over", len(over.Env), over.Over)
		}
	})
}

// TestTheRulesKeepWhatTheyName verifies how a client applies the rules a server gives: a behaviour variable is kept whatever its name
// says, a secret fragment or the icebath prefix drops any other name, a listed name or prefix keeps it, and an empty fragment or prefix
// matches nothing, with names compared exactly and in any letter case alike.
func TestTheRulesKeepWhatTheyName(t *testing.T) {
	rules := &toolsv1.ClientEnvRulesResponse{Local: true, Behaviour: []string{"ICEBATH_INFERENCE_PROVIDER", "SAMPLE_TOKEN_FILE"},
		Names: []string{"PATH", "SAMPLE_KEYRING"}, Prefixes: []string{"CONDA_", ""}, Secret: []string{"KEY", "TOKEN", ""}}
	for _, fold := range []bool{false, true} {
		for _, c := range []struct {
			name string
			kept bool
		}{
			{"ICEBATH_INFERENCE_PROVIDER", true},
			{"SAMPLE_TOKEN_FILE", true},
			{"PATH", true},
			{"CONDA_PREFIX", true},
			{"SAMPLE_KEYRING", false},
			{"CONDA_API_KEY", false},
			{"ICEBATH_HOME", false},
			{"HOME", false},
		} {
			if sent, kept := keptAs(rules, c.name, fold); kept != c.kept || kept && sent != c.name {
				t.Errorf("keptAs(%s) with folding %t = (%q, %t), want kept %t as it is", c.name, fold, sent, kept, c.kept)
			}
		}
	}
	if got := upperName("straße_key"); got != "STRASSE_KEY" {
		t.Errorf("upperName(straße_key) = %q, want STRASSE_KEY", got)
	}
}

// TestEachSpellingReachesTheSessionOnce verifies, with no Windows computer at hand, the four ways a client and a server compare
// variable names: on a client whose system takes names in any letter case (Windows), or on any client of a server that does (the rules'
// any_case), a variable the rules name reaches the session in any spelling, sent as the rules spell it, and of two spellings of one
// variable only one is sent, the one already spelled as it is sent or else the first in byte order. Where neither side folds, names are
// exact and two spellings are two variables. Whatever the client sends where the server compares names exactly, a server on this system
// keeps all of it.
func TestEachSpellingReachesTheSessionOnce(t *testing.T) {
	exact := &toolsv1.ClientEnvRulesResponse{Local: true, Behaviour: []string{"ICEBATH_INFERENCE_PROVIDER"}, Names: []string{"PATH"},
		Prefixes: []string{"NODE_"}, Secret: []string{"TOKEN"}}
	folding := proto.CloneOf(exact)
	folding.AnyCase = true
	// A system that folds names holds one spelling of each variable, and any spelling may be the one it holds.
	windows := map[string]string{"Path": `C:\bin`, "Node_Options": "--trace", "icebath_inference_provider": "acme",
		"icebath_home": `C:\icebath`, "Node_Auth_Token": "secret"}
	// A system that compares names exactly may hold two spellings of one name, which are two variables there.
	unix := map[string]string{"PATH": "/bin", "Path": "/other", "NODE_OPTIONS": "--trace", "Node_Options": "--other",
		"Node_Extra": "on", "icebath_inference_provider": "acme", "NODE_TOKEN": "secret"}
	for _, c := range []struct {
		name   string
		client bool
		rules  *toolsv1.ClientEnvRulesResponse
		env    map[string]string
		want   map[string]string
	}{
		{"ExactClientExactServer", false, exact, unix, map[string]string{"PATH": "/bin", "NODE_OPTIONS": "--trace"}},
		{"ExactClientFoldingServer", false, folding, unix, map[string]string{"PATH": "/bin", "NODE_OPTIONS": "--trace",
			"NODE_Extra": "on", "ICEBATH_INFERENCE_PROVIDER": "acme"}},
		{"FoldingClientExactServer", true, exact, windows, map[string]string{"PATH": `C:\bin`, "NODE_Options": "--trace",
			"ICEBATH_INFERENCE_PROVIDER": "acme"}},
		{"FoldingClientFoldingServer", true, folding, windows, map[string]string{"PATH": `C:\bin`, "NODE_Options": "--trace",
			"ICEBATH_INFERENCE_PROVIDER": "acme"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fold := foldsNames(c.client, c.rules)
			if fold != (c.client || c.rules.GetAnyCase()) {
				t.Errorf("foldsNames() = %t", fold)
			}
			got := keptEnv(c.rules, c.env, fold)
			if !maps.Equal(got, c.want) {
				t.Errorf("keptEnv() = %q, want %q", got, c.want)
			}
			if !c.rules.GetAnyCase() && !tools.FoldsNames() {
				server := tools.ClientRules(true, nil)
				if kept := server.Kept(got); !maps.Equal(kept, got) {
					t.Errorf("a server that compares names exactly keeps %q of %q", kept, got)
				}
			}
		})
	}
	if clientFolds != (runtime.GOOS == "windows") {
		t.Errorf("clientFolds = %t on %s", clientFolds, runtime.GOOS)
	}
}

// TestCodePointsCountAsTheServerCounts verifies that a client counts the characters of its environment as the server does: a rune
// once, a byte that is no UTF-8 once, and a lone surrogate in three bytes once, and that the limits hold at their edge.
func TestCodePointsCountAsTheServerCounts(t *testing.T) {
	for text, want := range map[string]int{"": 0, "abc": 3, "straße": 6, "日本": 2, "\xff\xfe": 2, "a\xed\xa0\x80b": 3} {
		if got := codePoints(text); got != want {
			t.Errorf("codePoints(%q) = %d, want %d", text, got, want)
		}
	}
	env := map[string]string{"AB": "cd", "E": "f"}
	if !withinLimits(env, 2, 6) || withinLimits(env, 1, 6) || withinLimits(env, 2, 5) {
		t.Error("withinLimits() does not hold the limits at their edge")
	}
}
