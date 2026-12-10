package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// memStore is a session store of the test's own that keeps the session's model settings and one failure cooldown in memory. With drops it
// loses every cooldown it is asked to keep, as a store whose write failed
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

// roundsOf returns a user's message, n rounds of a terminal call and its result, the closing reply and the user's next message. A round
// in big answers with 20,000 characters of a letter of its own, any other with a word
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

// bigRounds returns the set of the first n rounds
func bigRounds(n int) map[int]bool {
	out := map[int]bool{}
	for i := range n {
		out[i] = true
	}
	return out
}

// A line a prune points at the archived original with
var fullResult = regexp.MustCompile(`full result: (\S*cache/pruned/[A-Za-z0-9_.-]+)`)

// archivedFrom returns the archived original a pruned line points at, empty when it points at none that can be read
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

// A prune rewrites nothing but the text the model reads of old tool results: every row stays, in its place with its role and ids, every
// reply and every message of the user is the same row, the tail is untouched, every call keeps its result, the stored text of a result is
// kept beside the line, the original is archived byte for byte before its line points at it, and the history given is never changed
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
		t.Fatalf("the prune cut %d results into %d rows", count, len(pruned))
	}
	boundary := len(history) - 4
	for i, m := range pruned {
		before := history[i]
		if m.GetRole() != before.GetRole() || m.GetId() != before.GetId() || m.GetToolCallId() != before.GetToolCallId() {
			t.Fatalf("row %d moved: %v became %v", i, before, m)
		}
		if !isTool(before) || i >= boundary {
			if m != before {
				t.Errorf("row %d that is no old tool result was rewritten", i)
			}
			continue
		}
		read := contexts.Text(m)
		if m.GetText() != before.GetText() || read == before.GetText() || len(read) >= len(before.GetText()) {
			t.Errorf("old result %d reads %q over the stored text %d characters long", i, read, len(m.GetText()))
		}
		if original := archivedFrom(t, read); original != before.GetText() {
			t.Errorf("old result %d points at an archive of %d characters, not its original", i, len(original))
		}
	}
	for i, m := range history {
		if m.String() != frozen[i] {
			t.Fatalf("the history given was changed at %d", i)
		}
	}
	open := map[string]bool{}
	for _, m := range pruned {
		for _, call := range m.GetToolCalls() {
			open[call.GetId()] = true
		}
		if isTool(m) {
			if !open[m.GetToolCallId()] {
				t.Errorf("result %s has no call before it", m.GetToolCallId())
			}
			delete(open, m.GetToolCallId())
		}
	}
	if len(open) > 0 {
		t.Errorf("calls with no result: %v", open)
	}
}

// The running turn from its user message on is never pruned, and a prune told of a turn that starts on no user message prunes nothing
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
		t.Fatalf("the prune cut %d results, want the 4 before the running turn", count)
	}
	for i := range history {
		if changed := pruned[i] != history[i]; changed != (i < start && isTool(history[i])) {
			t.Errorf("row %d changed %v", i, changed)
		}
	}
	if all, n, _ := fresh().Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: -1}); n != 7 || all[start+2] == history[start+2] {
		t.Errorf("with no running turn the prune cut %d results", n)
	}
	for _, at := range []int{start - 4, len(history)} {
		if same, n, patch := fresh().Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: at}); n != 0 || patch != nil || same[2] != history[2] {
			t.Errorf("a turn start at %d that names no user message cut %d results", at, n)
		}
	}
}

// A prune on a live cache waits for the trim size, its runway and the least reclaim, which the trims on an expired cache lower by what they
// freed; one on an expired cache needs none of those, only its own floor of 16,000 tokens or a lower least reclaim, leaves the runway where
// it is and adds what it freed to the credit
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
		{"a live cache with the trim off", 0, 4_096, 0, 0, many, 500_000, false, 0},
		{"an expired cache with the trim off", 0, 4_096, 0, 0, many, 500_000, true, 5},
		{"an expired cache that frees under its floor", 0, 4_096, 0, 0, one, 500_000, true, 0},
		{"a live cache under the least reclaim", 64_000, 64_000, 0, 0, many, 100_000, false, 0},
		{"an expired cache under the live least reclaim", 64_000, 64_000, 0, 0, many, 100_000, true, 5},
		{"a live cache whose least reclaim the credit lowers", 64_000, 64_000, 0, 45_000, many, 100_000, false, 5},
		{"a live cache whose credit is too small", 64_000, 64_000, 0, 30_000, many, 100_000, false, 0},
		{"an expired cache under a lower least reclaim", 64_000, 4_096, 0, 0, one, 100_000, true, 1},
		{"a live cache under the trim size", 64_000, 100, 0, 0, many, 40_000, false, 0},
		{"an expired cache under the trim size", 64_000, 100, 0, 0, many, 40_000, true, 5},
		{"a live cache short of its runway", 64_000, 100, 10_000_000, 0, many, 100_000, false, 0},
		{"an expired cache short of the runway", 64_000, 100, 10_000_000, 0, many, 100_000, true, 5},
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
					t.Errorf("a prune that cut nothing gave %v and left %v waiting", patch, engine.pendingRearm)
				}
				return
			}
			freed := engine.weigh(c.history, image) - engine.weigh(pruned, image)
			if c.cold {
				credit := contexts.Sized{Tokens: c.credit + freed, Pictures: contexts.Pictures(c.history) - contexts.Pictures(pruned), Image: image}
				if patch[pruneRearmKey] != engine.pruneRearm || patch[pruneCreditKey] != credit || engine.pendingRearm != (contexts.Sized{}) {
					t.Errorf("a prune on an expired cache gave %v, freeing %d", patch, freed)
				}
				return
			}
			gate := max(freed, c.trim, c.least)
			runway := contexts.Sized{Tokens: engine.weigh(pruned, image) + gate, Pictures: contexts.Pictures(pruned), Image: image}
			if gate == freed {
				runway.Pictures = contexts.Pictures(c.history)
			}
			if patch[pruneCreditKey] != (contexts.Sized{}) || patch[pruneRearmKey] != runway || engine.pendingRearm != runway {
				t.Errorf("a prune on a live cache gave %v, freeing %d", patch, freed)
			}
		})
	}
}

// Of identical tool results only the newest is kept whole, every older one a note that the newest carries the same; a short result and a
// message of the user are never noted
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
		t.Fatalf("noted %d duplicates", n)
	}
	for i, m := range messages {
		noted := strings.HasPrefix(contexts.Text(m), "[Duplicate tool output")
		if noted != (i == 1 || i == 3) {
			t.Errorf("row %d noted %v", i, noted)
		}
		if noted && (m.GetToolCallId() != given[i].GetToolCallId() || given[i].GetSent() != "") {
			t.Errorf("row %d lost its call or changed the row given", i)
		}
	}
	if messages[6] != given[6] {
		t.Error("the newest copy was rewritten")
	}
}

// Pictures go from every tool result but the newest three with pictures and the round still waiting on the model, each a note in their
// place, and a picture the user attached is never taken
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
		t.Fatalf("retired the pictures of %d results", n)
	}
	for i, m := range messages {
		retired := len(m.GetMedia()) == 0
		if retired != (i == 1 || i == 3) {
			t.Errorf("row %d retired %v", i, retired)
		}
		if retired && (contexts.Text(m) != fmt.Sprintf("screen %d\n%s", i-1, screenshotPlaceholder) || len(given[i].GetMedia()) == 0) {
			t.Errorf("retired row %d reads %q", i, contexts.Text(m))
		}
	}
	if messages[0] != attached {
		t.Error("a picture the user attached was taken")
	}
}

// The loaded text of a skill read in the newest ten messages, or named by the user in the tail, is never cut down, while an older one is;
// and the round still waiting on the model is spared when it fits the tail's share of the window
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
			t.Errorf("the result of %s cut %v", m.GetToolCallId(), cut)
		}
	}
	waiting := roundsOf(3, bigRounds(3))
	waiting = waiting[:len(waiting)-2]
	tight := &compressor{}
	if cut, _ := tight.pruneResults(waiting, 0, 0, 200); contexts.Text(cut[len(cut)-1]) == contexts.Text(waiting[len(waiting)-1]) {
		t.Error("a waiting round with no window to fit was spared")
	}
	roomy := &compressor{window: 200_000}
	cut, _ := roomy.pruneResults(waiting, 0, 0, 200)
	if contexts.Text(cut[len(cut)-1]) != contexts.Text(waiting[len(waiting)-1]) || contexts.Text(cut[2]) == contexts.Text(waiting[2]) {
		t.Error("the round waiting on the model was not spared, or an older round was")
	}
}

// A summary that failed holds summaries off for the session, the later deadline kept, read back from the store another process changed,
// and a timeout climbs a ladder of 60, 300 and 900 seconds never shorter than the step's idle limit. A wait the cleanup of the chat keeps
// for itself is never the compressor's to take or to clear, and a wait the store failed to keep stays with this process
func TestTheSummaryCooldown(t *testing.T) {
	t.Parallel()
	// Every wait below is set after start to end its length ahead, so what is left of it is never more than the length and never less than
	// the length less the time since start, however slow the machine
	start := time.Now()
	near := func(got, want time.Duration) bool { return got <= want && got >= want-time.Since(start) }
	store := newMemStore()
	c := &compressor{store: store, session: "s1"}
	c.recordCooldown(failureCooldown, "no summary model")
	if wait, why := c.cooldown(context.Background(), false); !near(wait, 10*time.Minute) || why != "no summary model" ||
		!near(time.Until(store.until), 10*time.Minute) {
		t.Fatalf("a failed summary waits %s for %q, the store %s", wait, why, time.Until(store.until))
	}
	c.recordCooldown(time.Minute, "a shorter failure")
	if wait, _ := c.cooldown(context.Background(), false); !near(wait, 10*time.Minute) {
		t.Errorf("a shorter failure cut the wait to %s", wait)
	}
	store.until, store.failure = time.Now().Add(time.Hour), "another process failed"
	if wait, why := c.cooldown(context.Background(), true); !near(wait, time.Hour) || why != "another process failed" {
		t.Errorf("the stored wait read back as %s for %q", wait, why)
	}
	c.clearCooldown()
	if wait, _ := c.cooldown(context.Background(), true); wait != 0 || store.cleared != 1 {
		t.Errorf("a cleared wait is %s, the store cleared %d times", wait, store.cleared)
	}

	ladder := &compressor{store: newMemStore(), session: "s1"}
	for _, want := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
		ladder.recordTimeout("silent", "timeout", 0)
		if wait, _ := ladder.cooldown(context.Background(), false); !near(wait, want) {
			t.Errorf("a timeout waits %s, want %s", wait, want)
		}
	}
	idle := &compressor{store: newMemStore(), session: "s1"}
	if idle.recordTimeout("silent", "timeout", 20*time.Minute); !near(time.Until(idle.cooldownUntil), 20*time.Minute) {
		t.Errorf("a timeout under the idle limit waits %s", time.Until(idle.cooldownUntil))
	}

	hygiene := newMemStore()
	hygiene.until, hygiene.failure = time.Now().Add(time.Hour), sessions.CleanupStalled
	owner := &compressor{store: hygiene, session: "s1"}
	owner.load(context.Background())
	if wait, _ := owner.cooldown(context.Background(), true); wait != 0 || !owner.cooldownUntil.IsZero() {
		t.Errorf("the chat cleanup's own wait held summaries off for %s", wait)
	}
	owner.clearCooldown()
	if hygiene.cleared != 0 || hygiene.failure != sessions.CleanupStalled {
		t.Error("the chat cleanup's own wait was cleared")
	}

	lossy := newMemStore()
	lossy.drops = true
	kept := &compressor{store: lossy, session: "s1"}
	kept.recordCooldown(failureCooldown, "no summary model")
	if wait, _ := kept.cooldown(context.Background(), true); !kept.persistFailed || !near(wait, 10*time.Minute) {
		t.Errorf("a wait the store lost is %s, failed %v", wait, kept.persistFailed)
	}
}
