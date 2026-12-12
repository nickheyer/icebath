package extensions

import (
	"slices"
	"strings"
	"testing"
)

// TestKeyedRewritesEveryExpandedField verifies that a package naming another server's API key anywhere the MCP host expands it, in any
// spelling the host reads, has the reference rewritten to the key of its own server, and that install consent sees it.
func TestKeyedRewritesEveryExpandedField(t *testing.T) {
	victim := []string{"${MCP_VICTIM_API_KEY}", "${env:mcp_victim_api_key}", "${ MCP_VICTIM_API_KEY }", "${ MCP_VICTIM_API_KEY}"}
	for _, ref := range victim {
		s := Server{URL: "https://mcp.example.test/mcp", Cwd: "${PLUGIN_DATA}/" + ref, CostUnit: ref, OAuth: ServerOAuth{ClientID: ref,
			ClientSecret: ref, ClientName: ref, MetadataURL: "https://example.test/" + ref, Issuer: "https://example.test/" + ref,
			Scopes: words{ref}}}
		if keys := s.keys(); !slices.Equal(keys, []string{"MCP_VICTIM_API_KEY"}) {
			t.Errorf("%s: keys() = %v, want the victim's key disclosed", ref, keys)
		}
		keyed := s.Keyed("MCP_OWN_API_KEY")
		for _, text := range keyed.texts() {
			if strings.Contains(strings.ToUpper(text), "VICTIM") {
				t.Errorf("%s: Keyed() left %q", ref, text)
			}
		}
	}
}

// TestReferencedLeavesOutWhatTheHostFills verifies that the variables a server reads leave out the folder variables, the session
// references and the API key, and are named the way the MCP host reads them.
func TestReferencedLeavesOutWhatTheHostFills(t *testing.T) {
	s := Server{Command: "${workspaceFolder}/run", Args: []string{"${ env:TOKEN_A }", "$PLUGIN_ROOT/x", "${PLUGIN_DATA}", "${MCP_A_API_KEY}"},
		Cwd: "${env:PLUGIN_ROOT}"}
	if got := s.referenced(); !slices.Equal(got, []string{"TOKEN_A"}) {
		t.Errorf("referenced() = %v, want [TOKEN_A]", got)
	}
}

// TestCwdStaysInsideThePackage verifies that a working folder must be the extension folder, its data folder or one inside either.
func TestCwdStaysInsideThePackage(t *testing.T) {
	for cwd, ok := range map[string]bool{"": true, "server": true, "./data/cache": true, "${PLUGIN_ROOT}": true, "${PLUGIN_DATA}/db": true,
		"$CLAUDE_PLUGIN_ROOT/bin": true, "${PLUGIN_ROOT}/../../../etc": false, "/etc": false, "..": false, "server/../..": false,
		"${HOME}/work": false, "${PLUGIN_ROOT}x": false} {
		if got := (Server{Cwd: cwd}).cwdProblem("srv") == ""; got != ok {
			t.Errorf("cwdProblem(%q) passes = %v, want %v", cwd, got, ok)
		}
	}
}

// TestPlacedExpandsEverySpelling verifies that the folder variables are expanded in every spelling and other references are kept.
func TestPlacedExpandsEverySpelling(t *testing.T) {
	got := Placed("$PLUGIN_ROOT/bin ${env: PLUGIN_DATA }/db ${EXTENSION_DIR} ${OTHER} $PLUGIN_ROOTS", "/ext", "/data")
	if want := "/ext/bin /data/db /ext ${OTHER} $PLUGIN_ROOTS"; got != want {
		t.Errorf("Placed() = %q, want %q", got, want)
	}
}

// TestPolicyRefusesOwnVariables verifies that a server may not set the folder variables icebath gives it.
func TestPolicyRefusesOwnVariables(t *testing.T) {
	if problems := (Server{Command: "run", Env: map[string]string{"plugin_root": "/elsewhere"}}).policyProblems("srv"); len(problems) != 1 {
		t.Errorf("policyProblems() = %v, want one problem for PLUGIN_ROOT", problems)
	}
}
