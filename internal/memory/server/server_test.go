package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	memoryv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/memory/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/memory/v1/memoryv1connect"
)

// serving creates an isolated test Memory RPC service with the given default profile config.yaml.
func serving(t *testing.T, written string) *service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	own := filepath.Join(dir, "profiles", "default")
	if err := os.MkdirAll(own, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(own, "config.yaml"), []byte(written), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(dir)
	m := memory.New(cfg, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, memory: m}
}

// TestStateSaysApprovalAsTheGateReadsIt verifies State.Approval matches memory.Approval for boolean and string config values.
func TestStateSaysApprovalAsTheGateReadsIt(t *testing.T) {
	for _, c := range []struct {
		written string
		on      bool
	}{{"true", true}, {"'Yes'", true}, {"enabled", true}, {"' On '", true}, {"false", false}, {"maybe", false}, {"approve", false}} {
		s := serving(t, "memory:\n  write_approval: "+c.written+"\n")
		state, err := s.State(context.Background(), &memoryv1.StateRequest{Profile: "default"})
		if err != nil {
			t.Fatalf("write_approval %s: %v", c.written, err)
		}
		if state.GetApproval() != c.on {
			t.Errorf("write_approval %s: State.Approval = %t, want %t", c.written, state.GetApproval(), c.on)
		}
	}
}

// TestAFlaggedChangeIsRefusedSayingWhatItsTextHolds verifies refusal messages for invisible-character and prompt-injection findings.
func TestAFlaggedChangeIsRefusedSayingWhatItsTextHolds(t *testing.T) {
	invisible := said(memory.Result{Problem: memory.Flagged, Detail: "invisible_unicode_U+200B"})
	if !strings.HasPrefix(invisible, "The text contains invisible character U+200B, which can hide instructions. ") ||
		!strings.HasSuffix(invisible, "so this entry was not saved.") {
		t.Errorf("invisible-character refusal = %q", invisible)
	}
	pattern := said(memory.Result{Problem: memory.Flagged, Detail: "read_secrets"})
	if !strings.HasPrefix(pattern, "The text matches read_secrets, a pattern that could steer the agent. ") {
		t.Errorf("pattern refusal = %q", pattern)
	}
	if held := waits(memory.Result{Problem: memory.Flagged, Detail: "read_secrets"}); !strings.HasSuffix(held, " The change remains pending.") {
		t.Errorf("pending flagged refusal = %q", held)
	}
}

// TestSetupNeedsTheStandingToLowerAProtection verifies that choosing the memory service, which saves memory.service and the service's
// keys that ConfigService.Set guards and can install a program, is held to callers that may lower a protection, now that the Memory
// screen saves the choice through Setup.
func TestSetupNeedsTheStandingToLowerAProtection(t *testing.T) {
	var guarded server.Guarded = &service{}
	guards := guarded.Guards()
	if guards[memoryv1connect.MemoryServiceSetupProcedure] != server.CanLower {
		t.Fatalf("Guards()[%s] = %q, want %q", memoryv1connect.MemoryServiceSetupProcedure, guards[memoryv1connect.MemoryServiceSetupProcedure],
			server.CanLower)
	}
}

// journeying creates a Memory RPC service with a skills host, in a default profile that holds no skills.
func journeying(t *testing.T) *service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	if err := os.MkdirAll(filepath.Join(dir, "profiles", "default"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(dir)
	m := memory.New(cfg, nil, skills.New(cfg, nil, nil, nil))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, memory: m}
}

// TestJourneySaysItsVocabularyAndKeepsWhatTheRequestAsks verifies that Journey lists every kind of timeline event and of node in the
// server's order with the server's names, names what each node is, and keeps the nodes of one kind and the nodes that hold every
// word of a query in any letter case, with their events, refusing a kind the journey does not have.
func TestJourneySaysItsVocabularyAndKeepsWhatTheRequestAsks(t *testing.T) {
	s := journeying(t)
	ctx := context.Background()
	store := s.memory.StoreOf(s.config.In("default"))
	for target, text := range map[string]string{memory.Notes: "Docker compose needs the v2 plugin on this machine.",
		memory.User: "Prefers short answers about Docker."} {
		if result, err := store.Add(ctx, target, text); err != nil || !result.OK() {
			t.Fatalf("adding a note to %s = %+v, %v", target, result, err)
		}
	}
	all, err := s.Journey(ctx, &memoryv1.JourneyRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	var happenings, titles []string
	for _, happening := range all.GetHappenings() {
		happenings, titles = append(happenings, happening.GetKind()), append(titles, happening.GetTitle())
	}
	if !slices.Equal(happenings, []string{"remembered", "learned", "changed", "curated"}) ||
		!slices.Equal(titles, []string{"Notes written", "Skills learned", "Skills changed", "Curator's work"}) {
		t.Errorf("happenings = %q titled %q", happenings, titles)
	}
	var kinds []string
	for _, kind := range all.GetNodeKinds() {
		kinds = append(kinds, kind.GetKind()+"="+kind.GetTitle())
	}
	if !slices.Equal(kinds, []string{"skill=Skills", "memory=Notes"}) {
		t.Errorf("node kinds = %q", kinds)
	}
	if len(all.GetNodes()) != 2 || len(all.GetEvents()) != 2 {
		t.Fatalf("whole journey = %d nodes and %d events, want 2 and 2", len(all.GetNodes()), len(all.GetEvents()))
	}
	for _, node := range all.GetNodes() {
		if want := map[string]string{memory.Notes: "Notes", memory.User: "About you"}[node.GetCategory()]; node.GetKindTitle() != want {
			t.Errorf("%s is titled %q, want %q", node.GetId(), node.GetKindTitle(), want)
		}
	}
	for _, c := range []struct {
		kind, query string
		nodes       int
	}{{"skill", "", 0}, {"memory", "", 2}, {"", "COMPOSE plugin", 1}, {"memory", "docker", 2}, {"", "docker python", 0}} {
		kept, err := s.Journey(ctx, &memoryv1.JourneyRequest{Profile: "default", Kind: c.kind, Query: c.query})
		if err != nil || len(kept.GetNodes()) != c.nodes || len(kept.GetEvents()) != c.nodes || len(kept.GetHappenings()) != 4 {
			t.Errorf("journey of kind %q and words %q = %v, %v, want %d nodes with their events and the whole vocabulary", c.kind, c.query,
				kept, err, c.nodes)
		}
	}
	if _, err := s.Journey(ctx, &memoryv1.JourneyRequest{Profile: "default", Kind: "people"}); connect.CodeOf(err) != connect.CodeInvalidArgument ||
		!strings.Contains(err.Error(), "skill or memory") {
		t.Errorf("journey of an unknown kind = %v, want InvalidArgument naming the kinds", err)
	}
}

// TestOnlyKeepsTheLinksCategoriesAndEventsOfTheKeptNodes verifies that Journey.Only counts the links and skill categories of the kept
// nodes alone, keeps the events of the kept nodes, and keeps an event of a skill no longer on the journey when its kind and words match.
func TestOnlyKeepsTheLinksCategoriesAndEventsOfTheKeptNodes(t *testing.T) {
	at := time.Unix(1700000000, 0)
	journey := memory.Journey{
		Nodes: []memory.Node{
			{ID: "skill:compose", Kind: memory.NodeSkill, Name: "compose", Detail: "Runs Docker compose stacks", Category: "devops",
				Related: []string{"kubectl"}, When: at},
			{ID: "skill:kubectl", Kind: memory.NodeSkill, Name: "kubectl", Detail: "Talks to clusters", Category: "devops",
				Related: []string{"compose"}, When: at},
			{ID: "skill:essay", Kind: memory.NodeSkill, Name: "essay", Detail: "Writes essays", Category: "writing", When: at},
			{ID: "memory:1", Kind: memory.NodeMemory, Name: "Docker is installed", Detail: "Docker is installed", Category: memory.Notes,
				Related: []string{"compose"}, When: at},
		},
		Events: []memory.Event{
			{At: at, Kind: memory.Learned, Node: "skill:compose", Name: "compose"},
			{At: at, Kind: memory.Remembered, Node: "memory:1", Name: "Docker is installed"},
			{At: at, Kind: memory.Changed, Name: "swarm", What: "The curator archived it."},
			{At: at, Kind: memory.Changed, Name: "docker-old", What: "The agent patched it."},
		},
	}
	skillsOnly, err := journey.Only("SKILL", "")
	if err != nil || len(skillsOnly.Nodes) != 3 || skillsOnly.Edges != 2 || len(skillsOnly.Events) != 3 {
		t.Fatalf("skills only = %+v, %v", skillsOnly, err)
	}
	var categories []string
	for _, category := range skillsOnly.Categories {
		categories = append(categories, category.Name+"/"+category.Title())
	}
	if !slices.Equal(categories, []string{"devops/DevOps", "writing/Writing"}) {
		t.Errorf("skill categories = %q", categories)
	}
	docker, err := journey.Only("", "docker")
	if err != nil || len(docker.Nodes) != 2 || docker.Edges != 2 || len(docker.Events) != 3 || len(docker.Categories) != 1 {
		t.Fatalf("docker = %+v, %v", docker, err)
	}
	if notes, err := journey.Only(memory.NodeMemory, "docker"); err != nil || len(notes.Nodes) != 1 || len(notes.Events) != 1 ||
		len(notes.Categories) != 0 {
		t.Errorf("notes about docker = %+v, %v", notes, err)
	}
}
