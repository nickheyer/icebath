package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// memStore is an in-memory sessions.Store double for model settings and cooldown tests; drops=true simulates persistence failures.
type memStore struct {
	sessions.Store
	settings map[string]any
	until    time.Time
	failure  string
	drops    bool
	cleared  int
}

func newMemStore() *memStore {
	return &memStore{settings: map[string]any{}}
}

func (s *memStore) PatchAtTip(_ context.Context, id string, patch map[string]any) (string, error) {
	for key, value := range patch {
		if value == nil {
			delete(s.settings, key)
			continue
		}
		s.settings[key] = value
	}
	return id, nil
}

func (s *memStore) ConfigValue(_ context.Context, _, key string) (json.RawMessage, error) {
	value, ok := s.settings[key]
	if !ok {
		return nil, nil
	}
	return json.Marshal(value)
}

func (s *memStore) Counters(context.Context, string) (sessions.Counters, error) {
	return sessions.Counters{}, nil
}

func (s *memStore) RecordCooldown(_ context.Context, _ string, until time.Time, failure string) {
	if !s.drops {
		s.until, s.failure = until, failure
	}
}

func (s *memStore) ClearCooldown(context.Context, string) {
	s.until, s.failure = time.Time{}, ""
	s.cleared++
}

func (s *memStore) ActiveCooldown(_ context.Context, _ string, at time.Time) (time.Time, string, error) {
	if !s.until.After(at) {
		return time.Time{}, "", nil
	}
	return s.until, s.failure, nil
}

// roundsOf builds a transcript with a start user message, n tool rounds (20K-char outputs for indices in big), and a closing exchange.
func roundsOf(n int, big map[int]bool) []*sessionsv1.Message {
	out := []*sessionsv1.Message{userMessage(1, "u-start", "start")}
	for i := range n {
		id := fmt.Sprintf("call-%d", i)
		out = append(out, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: id, Name: "terminal",
			Arguments: `{"command":"ls"}`}}})
		body := "ok"
		if big[i] {
			body = strings.Repeat(string(rune('A'+i%26)), 20_000)
		}
		result := resultMessage(int64(100+i), id, body)
		result.ToolName = "terminal"
		out = append(out, result)
	}
	return append(out, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "done"}, userMessage(2, "u-next", "next"))
}

// bigRounds returns a set containing round indices [0, n).
func bigRounds(n int) map[int]bool {
	out := map[int]bool{}
	for i := range n {
		out[i] = true
	}
	return out
}

// fullResult matches the archive path embedded in a pruned tool output line.
var fullResult = regexp.MustCompile(`full result: (\S*cache/pruned/[A-Za-z0-9_.-]+)`)

// archivedFrom reads the archived tool output referenced by line, or returns empty string if missing.
func archivedFrom(t *testing.T, line string) string {
	t.Helper()
	match := fullResult.FindStringSubmatch(line)
	if match == nil {
		return ""
	}
	raw, err := os.ReadFile(filepath.FromSlash(match[1]))
	if err != nil {
		return ""
	}
	return string(raw)
}

// Verify that Prune rewrites only model-facing text on eligible old tool results, preserves row order/IDs/stored text, archives originals, and leaves inputs untouched.
func TestAPruneRewritesOnlyTheTextOfOldToolResults(t *testing.T) {
	ctx := t.Context()
	env := &contexts.Env{Session: "s1", Config: config.New(t.TempDir()).In("default")}
	c := &compressor{s: settings{pruneTokens: 50_000, protectLast: 4, pruneMinChars: 200, pruneMinReclaim: 100}, store: newMemStore(),
		session: "s1"}
	history := roundsOf(8, bigRounds(8))
	frozen := make([]string, len(history))
	for i, m := range history {
		frozen[i] = m.String()
	}
	pruned, count, _ := c.Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: -1})
	if count != 7 || len(pruned) != len(history) {
		t.Fatalf("prune cut %d results into %d rows, want 7", count, len(pruned))
	}
	boundary := len(history) - 4
	for i, m := range pruned {
		before := history[i]
		if m.GetRole() != before.GetRole() || m.GetId() != before.GetId() || m.GetToolCallId() != before.GetToolCallId() {
			t.Fatalf("row %d metadata changed: %v -> %v", i, before, m)
		}
		if !isTool(before) || i >= boundary {
			if m != before {
				t.Errorf("non-prunable row %d was modified", i)
			}
			continue
		}
		read := contexts.Text(m)
		if m.GetText() != before.GetText() || read == before.GetText() || len(read) >= len(before.GetText()) {
			t.Errorf("pruned row %d sent text %q did not shrink stored text (%d chars)", i, read, len(m.GetText()))
		}
		if original := archivedFrom(t, read); original != before.GetText() {
			t.Errorf("pruned row %d archive length=%d, want original length=%d", i, len(original), len(before.GetText()))
		}
	}
	for i, m := range history {
		if m.String() != frozen[i] {
			t.Fatalf("prune mutated input history at %d", i)
		}
	}
	open := map[string]bool{}
	for _, m := range pruned {
		for _, call := range m.GetToolCalls() {
			open[call.GetId()] = true
		}
		if isTool(m) {
			if !open[m.GetToolCallId()] {
				t.Errorf("tool result %s missing preceding call", m.GetToolCallId())
			}
			delete(open, m.GetToolCallId())
		}
	}
	if len(open) > 0 {
		t.Errorf("unanswered tool calls: %v", open)
	}
}

// Verify that Prune leaves the running turn untouched and aborts if TurnStart does not point to a user message.
func TestTheRunningTurnIsNeverPruned(t *testing.T) {
	ctx := t.Context()
	env := &contexts.Env{Session: "s1", Config: config.New(t.TempDir()).In("default")}
	old := roundsOf(4, bigRounds(4))
	running := roundsOf(4, map[int]bool{0: true, 1: true, 2: true, 3: true})
	for _, m := range running[1:9] {
		for _, call := range m.GetToolCalls() {
			call.Id = "run-" + call.GetId()
		}
		if isTool(m) {
			m.ToolCallId = "run-" + m.GetToolCallId()
			m.Text = strings.ToLower(m.GetText())
		}
	}
	history := append(append(old[:9:9], userMessage(3, "u-now", "now")), running[1:9]...)
	start := 9
	fresh := func() *compressor {
		return &compressor{s: settings{pruneTokens: 50_000, protectLast: 2, pruneMinChars: 200, pruneMinReclaim: 100}, store: newMemStore(),
			session: "s1"}
	}
	pruned, count, _ := fresh().Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: start})
	if count != 4 {
		t.Fatalf("prune cut %d results, want 4", count)
	}
	for i := range history {
		if changed := pruned[i] != history[i]; changed != (i < start && isTool(history[i])) {
			t.Errorf("row %d changed=%v", i, changed)
		}
	}
	if all, n, _ := fresh().Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: -1}); n != 7 || all[start+2] == history[start+2] {
		t.Errorf("unbounded prune cut %d results, want 7", n)
	}
	for _, at := range []int{start - 4, len(history)} {
		if same, n, patch := fresh().Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: at}); n != 0 || patch != nil || same[2] != history[2] {
			t.Errorf("invalid TurnStart %d still cut %d results", at, n)
		}
	}
}

// Verify warm and cold prune admission gates (pruneTokens, pruneRearm, pruneMinReclaim, coldPruneReclaim, and cold credit).
func TestTheColdAndWarmGates(t *testing.T) {
	ctx := t.Context()
	env := &contexts.Env{Session: "s1", Config: config.New(t.TempDir()).In("default")}
	many, one := roundsOf(10, bigRounds(5)), roundsOf(10, bigRounds(1))
	cases := []struct {
		name                string
		trim, least, runway int
		credit              int
		history             []*sessionsv1.Message
		tokens              int
		cold                bool
		cut                 int
	}{
		{"warm prune with pruneTokens=0", 0, 4_096, 0, 0, many, 500_000, false, 0},
		{"cold prune with pruneTokens=0", 0, 4_096, 0, 0, many, 500_000, true, 5},
		{"cold prune below floor", 0, 4_096, 0, 0, one, 500_000, true, 0},
		{"warm prune below pruneMinReclaim", 64_000, 64_000, 0, 0, many, 100_000, false, 0},
		{"cold prune below warm pruneMinReclaim", 64_000, 64_000, 0, 0, many, 100_000, true, 5},
		{"warm prune admitted via cold credit", 64_000, 64_000, 0, 45_000, many, 100_000, false, 5},
		{"warm prune with insufficient cold credit", 64_000, 64_000, 0, 30_000, many, 100_000, false, 0},
		{"cold prune with lower pruneMinReclaim", 64_000, 4_096, 0, 0, one, 100_000, true, 1},
		{"warm prune below pruneTokens", 64_000, 100, 0, 0, many, 40_000, false, 0},
		{"cold prune below pruneTokens", 64_000, 100, 0, 0, many, 40_000, true, 5},
		{"warm prune below pruneRearm", 64_000, 100, 10_000_000, 0, many, 100_000, false, 0},
		{"cold prune below pruneRearm", 64_000, 100, 10_000_000, 0, many, 100_000, true, 5},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := newMemStore()
			image := (&compressor{}).imageTokens()
			if c.credit > 0 {
				store.settings[pruneCreditKey] = contexts.Sized{Tokens: c.credit, Image: image}
			}
			engine := &compressor{s: settings{pruneTokens: c.trim, protectLast: 4, pruneMinChars: 200, pruneMinReclaim: c.least},
				store: store, session: "s1", pruneRearm: contexts.Sized{Tokens: c.runway, Image: image}}
			pruned, count, patch := engine.Prune(ctx, env, c.history, c.tokens, contexts.Pruning{Cold: c.cold, TurnStart: -1})
			if count != c.cut {
				t.Fatalf("cut %d results, want %d", count, c.cut)
			}
			if count == 0 {
				if patch != nil || pruned[2] != c.history[2] || engine.pendingRearm != (contexts.Sized{}) {
					t.Errorf("no-op prune returned patch=%v pendingRearm=%v", patch, engine.pendingRearm)
				}
				return
			}
			freed := engine.weigh(c.history, image) - engine.weigh(pruned, image)
			if c.cold {
				credit := contexts.Sized{Tokens: c.credit + freed, Pictures: contexts.Pictures(c.history) - contexts.Pictures(pruned), Image: image}
				if patch[pruneRearmKey] != engine.pruneRearm || patch[pruneCreditKey] != credit || engine.pendingRearm != (contexts.Sized{}) {
					t.Errorf("cold prune patch=%v freed=%d", patch, freed)
				}
				return
			}
			gate := max(freed, c.trim, c.least)
			runway := contexts.Sized{Tokens: engine.weigh(pruned, image) + gate, Pictures: contexts.Pictures(pruned), Image: image}
			if gate == freed {
				runway.Pictures = contexts.Pictures(c.history)
			}
			if patch[pruneCreditKey] != (contexts.Sized{}) || patch[pruneRearmKey] != runway || engine.pendingRearm != runway {
				t.Errorf("warm prune patch=%v freed=%d", patch, freed)
			}
		})
	}
}

// Verify that dedupeResults replaces older duplicate tool outputs while leaving the newest copy, short outputs, and user messages intact.
func TestOlderDuplicateResultsPointAtTheNewest(t *testing.T) {
	t.Parallel()
	same := strings.Repeat("the same listing\n", 20)
	messages := []*sessionsv1.Message{
		userMessage(1, "u1", same),
		resultMessage(2, "c1", same),
		resultMessage(3, "c2", "short"),
		resultMessage(4, "c3", same),
		resultMessage(5, "c4", "short"),
		userMessage(6, "u6", same),
		resultMessage(7, "c5", same),
	}
	given := append([]*sessionsv1.Message(nil), messages...)
	if n := dedupeResults(messages); n != 2 {
		t.Fatalf("deduplicated %d results, want 2", n)
	}
	for i, m := range messages {
		noted := strings.HasPrefix(contexts.Text(m), "[Duplicate tool output")
		if noted != (i == 1 || i == 3) {
			t.Errorf("row %d deduplicated=%v", i, noted)
		}
		if noted && (m.GetToolCallId() != given[i].GetToolCallId() || given[i].GetSent() != "") {
			t.Errorf("row %d lost ToolCallId or mutated input", i)
		}
	}
	if messages[6] != given[6] {
		t.Error("newest duplicate copy was modified")
	}
}

// Verify that retireImages preserves only the newest keepToolImages tool outputs and any spared round, leaving user attachments untouched.
func TestOnlyTheNewestToolPicturesStay(t *testing.T) {
	t.Parallel()
	picture := []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{1, 2, 3}}}
	var messages []*sessionsv1.Message
	attached := userMessage(1, "u1", "look")
	attached.Media = picture
	messages = append(messages, attached)
	for i := range 6 {
		shot := resultMessage(int64(10+i), fmt.Sprintf("shot-%d", i), fmt.Sprintf("screen %d", i))
		shot.Media = picture
		messages = append(messages, shot)
	}
	given := append([]*sessionsv1.Message(nil), messages...)
	if n := retireImages(messages, keepToolImages, 2, 3); n != 2 {
		t.Fatalf("stripped images from %d results, want 2", n)
	}
	for i, m := range messages {
		retired := len(m.GetMedia()) == 0
		if retired != (i == 1 || i == 3) {
			t.Errorf("row %d stripped=%v", i, retired)
		}
		if retired && (contexts.Text(m) != fmt.Sprintf("screen %d\n%s", i-1, screenshotPlaceholder) || len(given[i].GetMedia()) == 0) {
			t.Errorf("stripped row %d text = %q", i, contexts.Text(m))
		}
	}
	if messages[0] != attached {
		t.Error("user image attachment was stripped")
	}
}

// Verify that recently loaded or tail-referenced skills and fitting pending tool rounds are spared during pruning.
func TestASkillInUseAndTheWaitingRoundAreSpared(t *testing.T) {
	t.Parallel()
	skill := func(id, name string) []*sessionsv1.Message {
		return []*sessionsv1.Message{
			{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: id, Name: "skill_view",
				Arguments: `{"name":"` + name + `"}`}}},
			resultMessage(0, id, strings.Repeat("step of "+name+"\n", 100)),
		}
	}
	filler := roundsOf(6, nil)
	var messages []*sessionsv1.Message
	messages = append(messages, skill("s-old", "old-skill")...)
	messages = append(messages, skill("s-named", "named-skill")...)
	messages = append(messages, filler...)
	messages = append(messages, userMessage(9, "u9", "use the named-skill again"))
	messages = append(messages, skill("s-new", "new-skill")...)
	c := &compressor{}
	pruned, _ := c.pruneResults(messages, 3, 0, 200)
	for i, m := range messages {
		if !isTool(m) || len(contexts.Text(m)) < 200 {
			continue
		}
		cut := contexts.Text(pruned[i]) != contexts.Text(m)
		if want := m.GetToolCallId() == "s-old"; cut != want {
			t.Errorf("skill %s pruned=%v, want %v", m.GetToolCallId(), cut, want)
		}
	}
	waiting := roundsOf(3, bigRounds(3))
	waiting = waiting[:len(waiting)-2]
	tight := &compressor{}
	if cut, _ := tight.pruneResults(waiting, 0, 0, 200); contexts.Text(cut[len(cut)-1]) == contexts.Text(waiting[len(waiting)-1]) {
		t.Error("oversized waiting round was unexpectedly spared")
	}
	roomy := &compressor{window: 200_000}
	cut, _ := roomy.pruneResults(waiting, 0, 0, 200)
	if contexts.Text(cut[len(cut)-1]) != contexts.Text(waiting[len(waiting)-1]) || contexts.Text(cut[2]) == contexts.Text(waiting[2]) {
		t.Error("fitting waiting round was pruned or older round was spared")
	}
}

// Verify cooldown recording, monotonic deadline retention, timeout ladder (60s/300s/900s), hygiene isolation, and persistence-failure fallback.
func TestTheSummaryCooldown(t *testing.T) {
	t.Parallel()
	// Bound remaining duration checks relative to test start to avoid timing flakes on slow hosts.
	start := time.Now()
	near := func(got, want time.Duration) bool { return got <= want && got >= want-time.Since(start) }
	store := newMemStore()
	c := &compressor{store: store, session: "s1"}
	c.recordCooldown(failureCooldown, "no summary model")
	if wait, why := c.cooldown(context.Background(), false); !near(wait, 10*time.Minute) || why != "no summary model" ||
		!near(time.Until(store.until), 10*time.Minute) {
		t.Fatalf("cooldown=(%s, %q) stored=%s", wait, why, time.Until(store.until))
	}
	c.recordCooldown(time.Minute, "a shorter failure")
	if wait, _ := c.cooldown(context.Background(), false); !near(wait, 10*time.Minute) {
		t.Errorf("shorter failure reduced cooldown to %s", wait)
	}
	store.until, store.failure = time.Now().Add(time.Hour), "another process failed"
	if wait, why := c.cooldown(context.Background(), true); !near(wait, time.Hour) || why != "another process failed" {
		t.Errorf("refreshed cooldown=(%s, %q)", wait, why)
	}
	c.clearCooldown()
	if wait, _ := c.cooldown(context.Background(), true); wait != 0 || store.cleared != 1 {
		t.Errorf("cleared cooldown=%s cleared=%d", wait, store.cleared)
	}

	ladder := &compressor{store: newMemStore(), session: "s1"}
	for _, want := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
		ladder.recordTimeout("silent", "timeout", 0)
		if wait, _ := ladder.cooldown(context.Background(), false); !near(wait, want) {
			t.Errorf("timeout ladder cooldown=%s, want %s", wait, want)
		}
	}
	idle := &compressor{store: newMemStore(), session: "s1"}
	if idle.recordTimeout("silent", "timeout", 20*time.Minute); !near(time.Until(idle.cooldownUntil), 20*time.Minute) {
		t.Errorf("idle-floored timeout cooldown=%s, want ~20m", time.Until(idle.cooldownUntil))
	}

	hygiene := newMemStore()
	hygiene.until, hygiene.failure = time.Now().Add(time.Hour), sessions.CleanupStalled
	owner := &compressor{store: hygiene, session: "s1"}
	owner.load(context.Background())
	if wait, _ := owner.cooldown(context.Background(), true); wait != 0 || !owner.cooldownUntil.IsZero() {
		t.Errorf("cleanup-owned cooldown blocked compressor for %s", wait)
	}
	owner.clearCooldown()
	if hygiene.cleared != 0 || hygiene.failure != sessions.CleanupStalled {
		t.Error("compressor cleared cleanup-owned cooldown")
	}

	lossy := newMemStore()
	lossy.drops = true
	kept := &compressor{store: lossy, session: "s1"}
	kept.recordCooldown(failureCooldown, "no summary model")
	if wait, _ := kept.cooldown(context.Background(), true); !kept.persistFailed || !near(wait, 10*time.Minute) {
		t.Errorf("unpersisted cooldown=%s persistFailed=%v", wait, kept.persistFailed)
	}
}

// Verify that loadedSkills reads auto-loaded, bundled, and invoked skill messages, and that demoted spots a demotion marker.
func TestLoadedSkillsAndDemotionMarkers(t *testing.T) {
	for _, c := range []struct {
		text string
		want []string
	}{
		{`[IMPORTANT: The "alpha" skill is auto-loaded for this task.]` + "\n" + `[IMPORTANT: The "beta" skill is auto-loaded too.]`, []string{"alpha", "beta"}},
		{"[The user loaded a skill bundle, shown below.]\nSkills loaded: one, two ,\n\nbody", []string{"one", "two"}},
		{`[IMPORTANT: The user has invoked the "gamma" skill. The full skill content is loaded below.]` + "\n\nbody", []string{"gamma"}},
		{`[IMPORTANT: The user has invoked the "gamma" skill.]` + "\n\nbody", nil},
		{"plain message", nil},
	} {
		if got := loadedSkills(c.text); !slices.Equal(got, c.want) {
			t.Errorf("loadedSkills(%q) = %q, want %q", c.text, got, c.want)
		}
	}
	if !demoted("[terminal output demoted at compaction: 12,345 chars preserved in session history.]") {
		t.Error("demoted missed a demotion marker")
	}
	if demoted("terminal output demoted at compaction") || demoted("[terminal output demoted at compaction: 12,345 chars preserved in session history."+
		strings.Repeat(" more", 200)+"]") {
		t.Error("demoted accepted text that is not a short demotion marker")
	}
}
