package doctor

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// shelf offers a fixed set of tools.
type shelf []tools.Def

func (s shelf) Tools() []tools.Def { return s }

// away stands for an MCP server called github that is configured but not connected, whose tools may be any name it says is its.
type away struct{}

func (away) Tools() []tools.Def { return nil }

func (away) Absent(_ *config.Config, name string, sets bool) bool {
	return sets && name == "mcp-github" || strings.HasPrefix(name, "mcp__github__")
}

func (away) Asleep(*config.Config) ([]string, bool) { return []string{"mcp-github"}, false }

// TestReadyNeverTurnsADisabledToolBackOn checks that a disabled tool of an MCP server that is configured but not running is reported
// without a repair, so /doctor fix never takes it off the list and turns it on once its server runs; that a disabled name nothing
// configured could provide is taken off the list as the owner's repair does, references in the list kept; and that a disabled or
// debugged name written in another letter case is reported with a repair that writes it as the tool or toolset it names.
func TestReadyNeverTurnsADisabledToolBackOn(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	root := config.New(dir)
	host := tools.New(root, hooks.New(root))
	if err := root.Load(); err != nil {
		t.Fatal(err)
	}
	noop := func(context.Context, *tools.Call) string { return "" }
	host.Register(shelf{{Name: "read_file", Toolset: "files", Title: "Read file", Schema: tools.Schema("Read", nil, nil), Handler: noop}})
	host.Register(away{})
	cfg := root.In("default")
	away := "mcp__github__delete_repo"
	const typo, reference = "raed_file", "${ICEBATH_TEST_OFF}"
	t.Setenv("ICEBATH_TEST_OFF", "mcp__github__merge")
	if err := cfg.Set(toolsconfig.Disabled, []any{away, "Read_File", typo, reference}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(toolsconfig.Debug, []any{"FILES"}); err != nil {
		t.Fatal(err)
	}
	found, err := checks{tools: host}.ready(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]doctor.Finding{}
	for _, finding := range found {
		byKey[finding.Key] = finding
	}
	for _, kept := range []string{away, "mcp__github__merge"} {
		if gone, ok := byKey["unknown:"+kept]; !ok || gone.Repair != nil {
			t.Errorf("finding for %s = %+v, found %v, want one without a repair", kept, gone, ok)
		}
	}
	mistake, ok := byKey["unknown:"+typo]
	if !ok || mistake.Repair == nil || mistake.Text != "Disabled tools list includes unknown tool "+typo {
		t.Fatalf("finding for %s = %+v, found %v, want the owner's finding with a repair", typo, mistake, ok)
	}
	if said, err := mistake.Repair(context.Background()); err != nil || said != "Removed "+typo+" from disabled tools." {
		t.Fatalf("repair of %s = %q, %v", typo, said, err)
	}
	if written, _ := cfg.Written(toolsconfig.Disabled).([]any); slices.Contains(written, any(typo)) || !slices.Contains(written, any(reference)) ||
		!slices.Contains(written, any(away)) {
		t.Errorf("disabled tools written after removing %s = %v, want it gone and %s and %s kept", typo, written, reference, away)
	}
	for key, want := range map[string][]string{
		"spelled:" + toolsconfig.Disabled + ":Read_File": {toolsconfig.Disabled, "read_file"},
		"spelled:" + toolsconfig.Debug + ":FILES":        {toolsconfig.Debug, "files"},
	} {
		finding, ok := byKey[key]
		if !ok || finding.Repair == nil {
			t.Errorf("finding %s = %+v, found %v, want one with a repair", key, finding, ok)
			continue
		}
		if _, err := finding.Repair(context.Background()); err != nil {
			t.Fatalf("repair %s: %v", key, err)
		}
		if got := cfg.GetStringSlice(want[0]); !slices.Contains(got, want[1]) || slices.ContainsFunc(got, func(name string) bool {
			return name != want[1] && strings.EqualFold(name, want[1])
		}) {
			t.Errorf("%s after repair = %v, want %s written as such", want[0], got, want[1])
		}
	}
	if got := cfg.GetStringSlice(toolsconfig.Disabled); !slices.Contains(got, away) {
		t.Errorf("disabled tools after the repairs = %v, want %s still listed", got, away)
	}
}

// doctored returns a tools host with read_file (toolset files) and a server called github that is away, and the default profile's config.
func doctored(t *testing.T) (*tools.Tools, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	root := config.New(dir)
	host := tools.New(root, hooks.New(root))
	if err := root.Load(); err != nil {
		t.Fatal(err)
	}
	noop := func(context.Context, *tools.Call) string { return "" }
	host.Register(shelf{{Name: "read_file", Toolset: "files", Title: "Read file", Schema: tools.Schema("Read", nil, nil), Handler: noop}})
	host.Register(away{})
	return host, root.In("default")
}

// keyed returns findings by key.
func keyed(found []doctor.Finding) map[string]doctor.Finding {
	byKey := map[string]doctor.Finding{}
	for _, finding := range found {
		byKey[finding.Key] = finding
	}
	return byKey
}

// TestReadyJudgesTheDebugListAsTheDisabledOne checks that the debug logs list, which names tools and toolsets, gets the findings the
// disabled tools list gets: a name nothing listed or away could provide is reported with a repair that takes it off as written, keeping
// references, as the owner's settings check did before the list stopped judging names; a name of a server that is away is kept, since
// taking it off would stop recording its calls once it runs; a name only a variable holds is the variable's; and a listed toolset, tool or
// wildcard is no finding. The disabled tools list names tools only, so the toolset of a server that is away is a mistake there.
func TestReadyJudgesTheDebugListAsTheDisabledOne(t *testing.T) {
	host, cfg := doctored(t)
	t.Setenv("ICEBATH_TEST_DEBUGGED", "ghostly")
	const reference = "${ICEBATH_TEST_DEBUGGED}"
	if err := cfg.Set(toolsconfig.Debug, []any{"files", "read_file", "all", "mcp-github", "mcp__github__merge", "raed_fiel", reference}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(toolsconfig.Disabled, []any{"mcp-github", "mcp__github__merge"}); err != nil {
		t.Fatal(err)
	}
	found, err := checks{tools: host}.ready(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	byKey := keyed(found)
	for _, quiet := range []string{"files", "read_file", "all"} {
		if finding, ok := byKey["unknown:"+toolsconfig.Debug+":"+quiet]; ok {
			t.Errorf("debug logs listing %s, which is listed, has finding %+v", quiet, finding)
		}
	}
	for _, kept := range []string{"mcp-github", "mcp__github__merge", "ghostly"} {
		if finding, ok := byKey["unknown:"+toolsconfig.Debug+":"+kept]; !ok || finding.Repair != nil {
			t.Errorf("debug logs listing %s: finding %+v, found %t, want one without a repair", kept, finding, ok)
		}
	}
	if held := byKey["unknown:"+toolsconfig.Debug+":ghostly"]; !strings.Contains(held.Fix, "variable") {
		t.Errorf("fix for the debugged name only a variable holds = %q, want it to name the variable", held.Fix)
	}
	if kept := byKey["unknown:mcp__github__merge"]; kept.Repair != nil {
		t.Error("disabled tool of a server that is away has a repair, which would turn it on once the server runs")
	}
	toolset, ok := byKey["unknown:mcp-github"]
	if !ok || toolset.Repair == nil || toolset.Text != "Disabled tools list includes unknown tool mcp-github" {
		t.Fatalf("disabled toolset name of a server that is away: finding %+v, found %t, want the owner's finding with a repair", toolset, ok)
	}
	if said, err := toolset.Repair(context.Background()); err != nil || said != "Removed mcp-github from disabled tools." {
		t.Errorf("repair of mcp-github in disabled tools = %q, %v", said, err)
	}
	typo, ok := byKey["unknown:"+toolsconfig.Debug+":raed_fiel"]
	if !ok || typo.Repair == nil {
		t.Fatalf("debug logs listing raed_fiel: finding %+v, found %t, want one with a repair", typo, ok)
	}
	if said, err := typo.Repair(context.Background()); err != nil || said != "Removed raed_fiel from debug logs." {
		t.Errorf("repair of raed_fiel = %q, %v", said, err)
	}
	if written, _ := cfg.Written(toolsconfig.Debug).([]any); !slices.Equal(written, []any{"files", "read_file", "all", "mcp-github",
		"mcp__github__merge", reference}) {
		t.Errorf("debug logs written after the repair = %v, want raed_fiel gone and everything else as written", cfg.Written(toolsconfig.Debug))
	}
}

// TestToolsetMembersOfAServerThatIsAwayAreKept checks the members of a toolset of the person's own that no listed toolset or tool has: one
// of a server that is away is kept without a repair, since taking it out would take its tools out of the toolset once the server runs
// (turning them on in a place that turns the toolset off); one written in another letter case is written as the name it matches; one
// that names nothing is taken out as written, keeping references; one only a variable holds is the variable's. A toolset the code
// declares is never repaired.
func TestToolsetMembersOfAServerThatIsAwayAreKept(t *testing.T) {
	host, cfg := doctored(t)
	host.Register(declaring{})
	t.Setenv("ICEBATH_TEST_MEMBER", "ghostly")
	const reference = "${ICEBATH_TEST_MEMBER}"
	members := toolsconfig.Toolsets + ".risky." + toolsconfig.SetMembers
	// The person's toolset of the name of one the code declares is ignored, so a member it writes is no member of that toolset to repair.
	if err := cfg.Set(toolsconfig.Toolsets, map[string]any{"risky": map[string]any{toolsconfig.SetMembers: []any{"mcp__github__delete_repo",
		"mcp-github", "Read_File", "raed_fiel", reference}}, "declared": map[string]any{toolsconfig.SetMembers: []any{"ghost_tool",
		"Read_File"}}}); err != nil {
		t.Fatal(err)
	}
	found, err := checks{tools: host}.toolsets(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	byKey := keyed(found)
	for _, kept := range []string{"mcp__github__delete_repo", "mcp-github", "ghostly"} {
		if finding, ok := byKey["missing:risky:"+kept]; !ok || finding.Repair != nil {
			t.Errorf("member %s: finding %+v, found %t, want one without a repair", kept, finding, ok)
		}
	}
	for key, want := range map[string]string{"missing:risky:Read_File": "Wrote Read_File as read_file in risky.",
		"missing:risky:raed_fiel": "Removed raed_fiel from risky."} {
		finding, ok := byKey[key]
		if !ok || finding.Repair == nil {
			t.Errorf("%s: finding %+v, found %t, want one with a repair", key, finding, ok)
			continue
		}
		if said, err := finding.Repair(context.Background()); err != nil || said != want {
			t.Errorf("repair of %s = %q, %v, want %q", key, said, err, want)
		}
	}
	if written, _ := cfg.Written(members).([]any); !slices.Equal(written, []any{"mcp__github__delete_repo", "mcp-github", "read_file", reference}) {
		t.Errorf("members of risky written after the repairs = %v", cfg.Written(members))
	}
	for _, key := range []string{"missing:declared:Read_File", "missing:declared:ghost_tool"} {
		if finding, ok := byKey[key]; !ok || finding.Repair != nil {
			t.Errorf("%s, a member of a toolset the code declares: finding %+v, found %t, want one without a repair", key, finding, ok)
		}
	}
}

// declaring declares a toolset whose members name a tool in another letter case and a tool nothing has.
type declaring struct{}

func (declaring) Tools() []tools.Def { return nil }

func (declaring) Toolsets() []tools.Toolset {
	return []tools.Toolset{{Name: "declared", Members: []string{"Read_File", "ghost_tool"}}}
}

// TestRespellingKeepsReferences checks that writing a name typed in another letter case as the tool it names keeps every ${NAME}
// reference of the list as written, and that a name only a reference's variable holds is reported with no repair, as the variable is
// what to change.
func TestRespellingKeepsReferences(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_TEST_DEBUGGED", "READ_FILE")
	root := config.New(dir)
	host := tools.New(root, hooks.New(root))
	if err := root.Load(); err != nil {
		t.Fatal(err)
	}
	noop := func(context.Context, *tools.Call) string { return "" }
	host.Register(shelf{{Name: "read_file", Toolset: "files", Title: "Read file", Schema: tools.Schema("Read", nil, nil), Handler: noop}})
	cfg := root.In("default")
	const reference = "${ICEBATH_TEST_DEBUGGED}"
	for _, key := range []string{toolsconfig.Debug, toolsconfig.Disabled} {
		if err := cfg.Set(key, []any{reference, "FILES"}); err != nil {
			t.Fatal(err)
		}
	}
	found, err := checks{tools: host}.ready(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]doctor.Finding{}
	for _, finding := range found {
		byKey[finding.Key] = finding
	}
	for _, key := range []string{toolsconfig.Debug, toolsconfig.Disabled} {
		held, ok := byKey["spelled:"+key+":READ_FILE"]
		if !ok || held.Repair != nil || !strings.Contains(held.Fix, "variable") {
			t.Errorf("%s: finding for the name the variable holds = %+v, found %v, want one without a repair that names the variable", key,
				held, ok)
		}
	}
	typed, ok := byKey["spelled:"+toolsconfig.Debug+":FILES"]
	if !ok || typed.Repair == nil {
		t.Fatalf("finding for FILES typed in the debug list = %+v, found %v, want one with a repair", typed, ok)
	}
	if _, err := typed.Repair(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := cfg.Written(toolsconfig.Debug).([]any); !slices.Equal(got, []any{reference, "files"}) {
		t.Errorf("debug list written after the repair = %v, want [%s files]", cfg.Written(toolsconfig.Debug), reference)
	}
}
