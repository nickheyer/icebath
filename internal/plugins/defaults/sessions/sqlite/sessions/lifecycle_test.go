package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func lifecycleMade(t *testing.T, st *store, id, source, key string, messages ...*sessionsv1.Message) {
	t.Helper()
	if _, err := st.Create(t.Context(), &sessionsv1.Session{Id: id, Profile: "default", Source: source, Peer: &sessionsv1.Peer{SessionKey: key}},
		messages...); err != nil {
		t.Fatal(err)
	}
}

// lifecycleChild inserts a child session row. Continuations inherit parent's conversation_id, source, and surface so deletes traverse them.
func lifecycleChild(t *testing.T, st *store, id, parent, relation string) {
	t.Helper()
	conversation, source, surface := id, "tui", ""
	if relation == sessions.RelationContinuation {
		conversation = fencedText(t, st, `SELECT conversation_id FROM sessions WHERE id = ?`, parent)
		source = fencedText(t, st, `SELECT source FROM sessions WHERE id = ?`, parent)
		surface = fencedText(t, st, `SELECT surface FROM sessions WHERE id = ?`, parent)
	}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, relation, conversation_id, parent_session_id, started_at)
		VALUES (?, 'default', ?, ?, ?, ?, ?, (SELECT started_at + 1 FROM sessions WHERE id = ?))`, id, source, surface, relation, conversation, parent,
		parent)
}

func lifecycleEnded(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT COALESCE(end_reason, '-') || ':' || (ended_at IS NOT NULL) FROM sessions WHERE id = ?`, id)
}

func lifecycleArchived(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT archived || ':' || auto_archived FROM sessions WHERE id = ?`, id)
}

func lifecycleMarked(t *testing.T, st *store, id, text, metadata string) {
	t.Helper()
	fencedExec(t, st, `UPDATE messages SET display_metadata = ? WHERE session_id = ? AND content = ?`, metadata, id, text)
}

func lifecycleTold(t *testing.T, changes <-chan []string) []string {
	t.Helper()
	select {
	case ids := <-changes:
		return ids
	default:
		t.Fatal("expected watch notification, got nothing")
		return nil
	}
}

func lifecycleGone(t *testing.T, st *store, id, what string) {
	t.Helper()
	if _, err := st.Get(t.Context(), id); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("%s: Get(%s) = %v, want ErrNotFound", what, id, err)
	}
}

// TestEndAndPromoteMoveTheChatGenerationOnce verifies first-end preservation, reason validation, and single reset generation increments
// (upstream t3, t4, t9, t11, t12 of test_sessions_contract.py and _end_and_bump).
func TestEndAndPromoteMoveTheChatGenerationOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	generation := func() string {
		t.Helper()
		return fencedText(t, st, `SELECT COALESCE((SELECT generation FROM conversation_generations WHERE source = 'telegram'
			AND session_key = 'chat-key'), 0)`)
	}
	stamp := func(id string) string {
		t.Helper()
		return fencedText(t, st, `SELECT ended_at FROM sessions WHERE id = ?`, id)
	}

	lifecycleMade(t, st, "reset", "telegram", "chat-key")
	if err := st.End(ctx, "reset", sessions.EndReset); err != nil {
		t.Fatal(err)
	}
	if lifecycleEnded(t, st, "reset") != sessions.EndReset+":1" || generation() != "1" {
		t.Fatalf("after reset: ended=%q gen=%s", lifecycleEnded(t, st, "reset"), generation())
	}
	first := stamp("reset")
	if err := st.End(ctx, "reset", sessions.EndIdle); err != nil {
		t.Fatal(err)
	}
	if lifecycleEnded(t, st, "reset") != sessions.EndReset+":1" || stamp("reset") != first || generation() != "1" {
		t.Fatalf("second End overwrote ended=%q stamp=%s gen=%s", lifecycleEnded(t, st, "reset"), stamp("reset"), generation())
	}
	for _, reason := range []string{sessions.EndNewSession, sessions.EndImported} {
		lifecycleMade(t, st, reason, "telegram", "chat-key")
		if err := st.End(ctx, reason, reason); err != nil {
			t.Fatal(err)
		}
		if lifecycleEnded(t, st, reason) != reason+":1" || generation() != "1" {
			t.Fatalf("End(%s): ended=%q gen=%s", reason, lifecycleEnded(t, st, reason), generation())
		}
	}
	lifecycleMade(t, st, "open", "telegram", "chat-key")
	refusedWith(t, st.End(ctx, "open", "tui_close"), fault.ReasonInvalidParams, "End with non-boundary reason")
	if lifecycleEnded(t, st, "open") != "-:0" {
		t.Fatalf("refused End changed ended state to %q", lifecycleEnded(t, st, "open"))
	}

	promote := func(id, reason string) bool {
		t.Helper()
		ended, err := st.Promote(ctx, id, reason)
		if err != nil {
			t.Fatalf("Promote(%q, %q): %v", id, reason, err)
		}
		return ended
	}
	if !promote("open", "") || lifecycleEnded(t, st, "open") != sessions.EndReset+":1" || generation() != "2" {
		t.Fatalf("Promote(open): ended=%q gen=%s", lifecycleEnded(t, st, "open"), generation())
	}
	promoted := stamp("open")
	if promote("open", sessions.EndIdle) || lifecycleEnded(t, st, "open") != sessions.EndReset+":1" || stamp("open") != promoted ||
		generation() != "2" {
		t.Fatal("second Promote overwrote first end")
	}
	lifecycleMade(t, st, "idle", "telegram", "chat-key")
	if !promote("idle", sessions.EndIdle) || lifecycleEnded(t, st, "idle") != sessions.EndIdle+":1" || generation() != "3" {
		t.Fatalf("Promote(idle): ended=%q gen=%s", lifecycleEnded(t, st, "idle"), generation())
	}
	for _, kept := range []string{sessions.EndNewSession, sessions.EndImported} {
		if promote(kept, "") || lifecycleEnded(t, st, kept) != kept+":1" {
			t.Fatalf("Promote(%s) modified ended=%q", kept, lifecycleEnded(t, st, kept))
		}
	}
	if promote("missing", "") || promote("", "") || generation() != "3" {
		t.Fatal("Promote modified state for missing or empty ID")
	}
	lifecycleGone(t, st, "missing", "Promote(missing)")
	lifecycleMade(t, st, "refused", "telegram", "chat-key")
	for _, reason := range []string{"tui_close", sessions.EndImported, sessions.EndCompression} {
		_, err := st.Promote(ctx, "refused", reason)
		refusedWith(t, err, fault.ReasonInvalidParams, "Promote("+reason+")")
	}
	if lifecycleEnded(t, st, "refused") != "-:0" || generation() != "3" {
		t.Fatal("refused Promote modified ended state or generation")
	}

	other, _ := openTestStore(t, dir)
	lifecycleMade(t, other, "theirs", "telegram", "chat-key")
	if _, err := st.Promote(ctx, "theirs", ""); !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("Promote on live remote session = %v, want *sessions.Elsewhere", err)
	}
	if err := st.End(ctx, "theirs", sessions.EndReset); !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("End on live remote session = %v, want *sessions.Elsewhere", err)
	}
	if lifecycleEnded(t, st, "theirs") != "-:0" || generation() != "3" {
		t.Fatal("refused End on remote session modified state")
	}
}

// TestRetireQueuedTakesOnlyUndrainedPrompts verifies RetireQueued deactivates only active queued user messages (upstream
// retire_undrained_queue_rows).
func TestRetireQueuedTakesOnlyUndrainedPrompts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	user := func(text string) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text}
	}
	lifecycleMade(t, st, "queue", "tui", "", user("first"), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "answer"},
		user("queued"), user("drained"), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "marked answer"}, user("rewound"))
	lifecycleMarked(t, st, "queue", "first", "not json")
	lifecycleMarked(t, st, "queue", "queued", `{"_queued_prompt":true,"error_surface":"x"}`)
	lifecycleMarked(t, st, "queue", "drained", `{"_queued_prompt":false}`)
	lifecycleMarked(t, st, "queue", "marked answer", `{"_queued_prompt":true}`)
	lifecycleMarked(t, st, "queue", "rewound", `{"_queued_prompt":true}`)
	fencedExec(t, st, `UPDATE messages SET active = 0 WHERE session_id = 'queue' AND content = 'rewound'`)
	if err := st.End(ctx, "queue", sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	taken, err := st.RetireQueued(ctx, "queue")
	if err != nil || taken != 1 {
		t.Fatalf("RetireQueued = %d, %v, want 1, nil", taken, err)
	}
	active := fencedText(t, st, `SELECT group_concat(content, '|') FROM (SELECT content FROM messages WHERE session_id = 'queue' AND active = 1
		ORDER BY id)`)
	if active != "first|answer|drained|marked answer" {
		t.Fatalf("active messages = %q", active)
	}
	if stored := fencedText(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = 'queue'`); stored != "6" {
		t.Fatalf("stored message count = %s, want 6", stored)
	}
	if count := fencedText(t, st, `SELECT message_count FROM sessions WHERE id = 'queue'`); count != "4" {
		t.Fatalf("message_count = %s, want 4", count)
	}
	if lifecycleEnded(t, st, "queue") != sessions.EndNewSession+":1" {
		t.Fatalf("RetireQueued altered ended state to %q", lifecycleEnded(t, st, "queue"))
	}
	if again, err := st.RetireQueued(ctx, "queue"); err != nil || again != 0 {
		t.Fatalf("second RetireQueued = %d, %v, want 0, nil", again, err)
	}
	if count, err := st.RetireQueued(ctx, "missing"); err != nil || count != 0 {
		t.Fatalf("RetireQueued(missing) = %d, %v, want 0, nil", count, err)
	}

	other, _ := openTestStore(t, dir)
	lifecycleMade(t, other, "theirs", "tui", "", user("waiting"))
	lifecycleMarked(t, st, "theirs", "waiting", `{"_queued_prompt":true}`)
	if _, err := st.RetireQueued(ctx, "theirs"); !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("RetireQueued on live remote session = %v, want *sessions.Elsewhere", err)
	}
	if left := fencedText(t, st, `SELECT active FROM messages WHERE session_id = 'theirs'`); left != "1" {
		t.Fatal("refused RetireQueued deactivated message")
	}
}

// TestReopenTakesBackQueuedRowsAndTheSweptArchive checks Reopen behavior on non-compression closes, queued prompts, and auto-archives
// (upstream reopen_session, t5, t6).
func TestReopenTakesBackQueuedRowsAndTheSweptArchive(t *testing.T) {
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	lifecycleMade(t, st, "left", "tui", "", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "queued"})
	lifecycleMarked(t, st, "left", "queued", `{"_queued_prompt":true}`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, conversation_id, started_at, archived, auto_archived)
		VALUES ('left-older', 'default', 'tui', 'left', 0.5, 1, 1)`)
	if err := st.End(ctx, "left", sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET archived = 1, auto_archived = 1 WHERE id = 'left'`)
	changes, stop := st.Subscribe()
	defer stop()
	if err := st.Reopen(ctx, "left"); err != nil {
		t.Fatal(err)
	}
	if notified := lifecycleTold(t, changes); !slices.Equal(notified, []string{"left", "left-older"}) {
		t.Fatalf("notifications = %v, want [left left-older]", notified)
	}
	if lifecycleEnded(t, st, "left") != "-:0" {
		t.Fatalf("Reopen left ended state %q", lifecycleEnded(t, st, "left"))
	}
	if active := fencedText(t, st, `SELECT active FROM messages WHERE session_id = 'left'`); active != "0" {
		t.Fatal("Reopen left queued prompt active")
	}
	for _, id := range []string{"left", "left-older"} {
		if marks := lifecycleArchived(t, st, id); marks != "0:0" {
			t.Fatalf("Reopen left %s archive flags %s", id, marks)
		}
	}

	lifecycleMade(t, st, "saved", "tui", "")
	if err := st.End(ctx, "saved", sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET archived = 1, auto_archived = 0 WHERE id = 'saved'`)
	if err := st.Reopen(ctx, "saved"); err != nil {
		t.Fatal(err)
	}
	if lifecycleEnded(t, st, "saved") != "-:0" || lifecycleArchived(t, st, "saved") != "1:0" {
		t.Fatalf("Reopen on manually archived session: ended=%q archived=%s", lifecycleEnded(t, st, "saved"),
			lifecycleArchived(t, st, "saved"))
	}

	lifecycleMade(t, st, "summarized", "tui", "")
	fencedExec(t, st, `UPDATE sessions SET ended_at = 5, end_reason = ? WHERE id = 'summarized'`, sessions.EndCompression)
	if err := st.Reopen(ctx, "summarized"); err != nil {
		t.Fatal(err)
	}
	if lifecycleEnded(t, st, "summarized") != sessions.EndCompression+":1" {
		t.Fatal("Reopen cleared compression end state")
	}

	lifecycleMade(t, st, "live", "tui", "")
	before := fencedText(t, st, `SELECT COALESCE(ended_at, '') || ':' || archived || ':' || transcript_revision || ':' || runtime_revision
		FROM sessions WHERE id = 'live'`)
	for len(changes) > 0 {
		<-changes
	}
	if err := st.Reopen(ctx, "live"); err != nil {
		t.Fatal(err)
	}
	after := fencedText(t, st, `SELECT COALESCE(ended_at, '') || ':' || archived || ':' || transcript_revision || ':' || runtime_revision
		FROM sessions WHERE id = 'live'`)
	if after != before || len(changes) != 0 {
		t.Fatalf("Reopen on live session changed %q to %q, notifications=%d", before, after, len(changes))
	}
	if err := st.Reopen(ctx, "missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("Reopen(missing) = %v, want ErrNotFound", err)
	}
}

// TestReopenClosedClearsOnlyAnEndChosenOnPurpose checks explicit close clearing, boundary/continuation exclusions, contention patience, and
// ownership (upstream reopen_if_explicitly_closed).
func TestReopenClosedClearsOnlyAnEndChosenOnPurpose(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	closed := func(id string, reason any) {
		t.Helper()
		if fencedText(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id) == "0" {
			lifecycleMade(t, st, id, "tui", "")
		}
		fencedExec(t, st, `UPDATE sessions SET ended_at = 5, end_reason = ? WHERE id = ?`, reason, id)
	}
	reopen := func(id string, patience time.Duration) (string, bool) {
		t.Helper()
		reason, reopened, err := st.ReopenClosed(ctx, id, "test", patience)
		if err != nil {
			t.Fatalf("ReopenClosed(%q): %v", id, err)
		}
		return reason, reopened
	}

	for _, reason := range []string{"tui_close", "custom_reason", sessions.EndImported, sessions.EndSupersededByRepair, ""} {
		id := "closed-" + reason
		closed(id, reason)
		if got, ok := reopen(id, time.Second); !ok || got != reason || lifecycleEnded(t, st, id) != "-:0" {
			t.Fatalf("ReopenClosed(%q) = %q, %v, ended=%q", reason, got, ok, lifecycleEnded(t, st, id))
		}
		if got, ok := reopen(id, time.Second); ok || got != "" {
			t.Fatalf("second ReopenClosed(%q) = %q, %v", reason, got, ok)
		}
	}
	closed("no-reason", nil)
	if got, ok := reopen("no-reason", time.Second); !ok || got != "" || lifecycleEnded(t, st, "no-reason") != "-:0" {
		t.Fatalf("ReopenClosed(NULL reason) = %q, %v", got, ok)
	}
	for _, reason := range []string{sessions.EndNewSession, sessions.EndReset, sessions.EndSwitch, sessions.EndIdle, sessions.EndDaily,
		sessions.EndSuspended, sessions.EndResumeExpired, sessions.EndCompression} {
		id := "saved-" + reason
		closed(id, reason)
		if got, ok := reopen(id, time.Second); ok || got != "" || lifecycleEnded(t, st, id) != reason+":1" {
			t.Fatalf("ReopenClosed(%s) = %q, %v, ended=%q", reason, got, ok, lifecycleEnded(t, st, id))
		}
	}
	lifecycleMade(t, st, "open", "tui", "")
	for _, id := range []string{"open", "missing", ""} {
		if got, ok := reopen(id, time.Second); ok || got != "" {
			t.Fatalf("ReopenClosed(%q) = %q, %v", id, got, ok)
		}
	}
	lifecycleGone(t, st, "missing", "ReopenClosed(missing)")

	closed("parent", "tui_close")
	for _, relation := range []string{sessions.RelationBranch, sessions.RelationSubagent, sessions.RelationFork, sessions.RelationSpawned} {
		lifecycleChild(t, st, "parent-"+relation, "parent", relation)
	}
	if got, ok := reopen("parent", time.Second); !ok || got != "tui_close" {
		t.Fatalf("non-continuation child blocked ReopenClosed: %q, %v", got, ok)
	}
	closed("parent", "tui_close")
	lifecycleChild(t, st, "parent-next", "parent", sessions.RelationContinuation)
	if got, ok := reopen("parent", time.Second); ok || got != "" || lifecycleEnded(t, st, "parent") != "tui_close:1" {
		t.Fatalf("ReopenClosed with continuation = %q, %v", got, ok)
	}

	for _, patience := range []time.Duration{0, -time.Second} {
		closed("patient", "cli_close")
		if got, ok := reopen("patient", patience); !ok || got != "cli_close" {
			t.Fatalf("ReopenClosed(patience=%s) = %q, %v", patience, got, ok)
		}
	}

	closed("contended", "cli_close")
	inside, release, held := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var entered sync.Once
	go func() {
		held <- st.write(ctx, func(tx *sql.Tx) error {
			entered.Do(func() { close(inside) })
			<-release
			return nil
		})
	}()
	<-inside
	_, reopened, err := st.ReopenClosed(ctx, "contended", "test", 0)
	close(release)
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	if reopened || !errors.Is(err, fault.ErrContention) {
		t.Fatalf("ReopenClosed under contention = %v, %v, want ErrContention", reopened, err)
	}
	if lifecycleEnded(t, st, "contended") != "cli_close:1" {
		t.Fatal("timed-out ReopenClosed cleared ended state")
	}

	for round := range 5 {
		id := "raced-" + string(rune('a'+round))
		closed(id, "cli_close")
		var wins sync.WaitGroup
		results := make([]string, 2)
		for i := range results {
			wins.Go(func() {
				reason, ok, err := st.ReopenClosed(ctx, id, "test", time.Minute)
				switch {
				case err != nil:
					results[i] = "error " + err.Error()
				case ok:
					results[i] = reason
				default:
					results[i] = "empty"
				}
			})
		}
		wins.Wait()
		slices.Sort(results)
		if !slices.Equal(results, []string{"cli_close", "empty"}) {
			t.Fatalf("concurrent ReopenClosed round %d = %v, want [cli_close empty]", round, results)
		}
	}

	other, _ := openTestStore(t, dir)
	lifecycleMade(t, other, "theirs", "tui", "")
	fencedExec(t, st, `UPDATE sessions SET ended_at = 5, end_reason = 'tui_close' WHERE id = 'theirs'`)
	if _, _, err := st.ReopenClosed(ctx, "theirs", "test", time.Second); !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("ReopenClosed on live remote session = %v, want *sessions.Elsewhere", err)
	}
	if lifecycleEnded(t, st, "theirs") != "tui_close:1" {
		t.Fatal("refused ReopenClosed cleared ended state")
	}
}

// TestCreateExclusiveWritesTheBareSessionOnce verifies atomic session creation, ID/retired/title conflicts, and ended-session title
// reclamation (upstream create_exclusive).
func TestCreateExclusiveWritesTheBareSessionOnce(t *testing.T) {
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	config := `{"_model_lock":{"provider":"vendor","model":"model-a"}}`
	created, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: "ex1", Profile: "default", Source: " API_Server ", Model: "model-a",
		ModelConfig: config, Title: "  Ops\tboard  "}, "be brief")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := st.Get(ctx, "ex1"); err != nil || !proto.Equal(got, created) {
		t.Fatalf("Get(ex1) = %v, %v, want %v", got, err, created)
	}
	if created.GetId() != "ex1" || created.GetSource() != "api_server" || created.GetSurface() != "api_server" ||
		created.GetModel() != "model-a" || created.GetModelConfig() != config || created.GetProfile() != "default" {
		t.Fatalf("created = %v", created)
	}
	if created.GetTitle() != "Ops board" || created.GetTitleSource() != sessions.TitleUser || created.GetHidden() ||
		created.GetEnded() != nil || created.GetMessages() != 0 || created.GetParentId() != "" {
		t.Fatalf("created = %v", created)
	}
	if prompt, err := st.SystemPrompt(ctx, "ex1"); err != nil || prompt != "be brief" {
		t.Fatalf("SystemPrompt = %q, %v", prompt, err)
	}
	_, err = st.CreateExclusive(ctx, &sessionsv1.Session{Id: "ex1", Profile: "default", Source: "other", Title: "Other"}, "")
	if conflict, ok := errors.AsType[*fault.Conflict](err); !ok || conflict.ID != "ex1" || !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("duplicate CreateExclusive = %v, want *fault.Conflict", err)
	}
	if got, err := st.Get(ctx, "ex1"); err != nil || !proto.Equal(got, created) {
		t.Fatal("refused CreateExclusive modified existing session")
	}

	if bare, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: "ex2", Profile: "default", Source: "bot_room", Title: "   ",
		ModelConfig: "{}"}, ""); err != nil || bare.GetTitle() != "" || bare.GetTitleSource() != "" || bare.GetModelConfig() != "" {
		t.Fatalf("blank title/empty config CreateExclusive = %v, %v", bare, err)
	}
	if prompt, err := st.SystemPrompt(ctx, "ex2"); err != nil || prompt != "" {
		t.Fatalf("unexpected prompt stored: %q, %v", prompt, err)
	}
	if _, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: "ex4", Profile: "default", Source: "cli",
		Title: strings.Repeat("x", sessions.MaxTitle+1)}, ""); err == nil {
		t.Fatal("oversized title CreateExclusive succeeded")
	}
	lifecycleGone(t, st, "ex4", "oversized title CreateExclusive")
	_, err = st.CreateExclusive(ctx, &sessionsv1.Session{Id: "ex5", Profile: "default", Source: "cli", ModelConfig: "[1]"}, "")
	refusedWith(t, err, fault.ReasonInvalidParams, "non-object model_config")
	lifecycleGone(t, st, "ex5", "non-object model_config")
	minted, err := st.CreateExclusive(ctx, &sessionsv1.Session{Profile: "default", Source: "cli"}, "")
	if err != nil || minted.GetId() == "" {
		t.Fatalf("CreateExclusive without ID = %v, %v", minted, err)
	}

	if _, err := st.Create(ctx, &sessionsv1.Session{Id: "holder", Profile: "default", Source: "cli", Title: "Group: r1"}); err != nil {
		t.Fatal(err)
	}
	_, err = st.CreateExclusive(ctx, &sessionsv1.Session{Id: "late", Profile: "default", Source: "bot_room", Title: " Group:  r1 "}, "")
	if conflict, ok := errors.AsType[*sessions.TitleConflict](err); !ok || conflict.Title != "Group: r1" || conflict.Holder != "holder" ||
		!errors.Is(err, fault.ErrConflict) {
		t.Fatalf("title conflict CreateExclusive = %v", err)
	}
	lifecycleGone(t, st, "late", "title conflict CreateExclusive")
	_, err = st.CreateExclusive(ctx, &sessionsv1.Session{Id: "holder", Profile: "default", Source: "cli", Title: "Group: r1"}, "")
	if _, ok := errors.AsType[*fault.Conflict](err); !ok {
		t.Fatalf("ID conflict before title conflict = %v, want *fault.Conflict", err)
	}

	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES ('gone', ?, 0)`, now())
	_, err = st.CreateExclusive(ctx, &sessionsv1.Session{Id: "gone", Profile: "default", Source: "cli"}, "")
	if _, ok := errors.AsType[*fault.Retired](err); !ok || !errors.Is(err, fault.ErrRetired) {
		t.Fatalf("retired ID CreateExclusive = %v, want *fault.Retired", err)
	}
	refusedWith(t, err, fault.ReasonSessionDeleted, "retired ID CreateExclusive")
	lifecycleGone(t, st, "gone", "retired ID CreateExclusive")
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES ('aged', 1, 1)`)
	if _, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: "aged", Profile: "default", Source: "cli"}, ""); err != nil {
		t.Fatalf("expired retirement marker blocked CreateExclusive: %v", err)
	}

	if _, err := st.Create(ctx, &sessionsv1.Session{Id: "ghost", Profile: "default", Source: "cli", Title: "Draft"}); err != nil {
		t.Fatal(err)
	}
	if err := st.End(ctx, "ghost", sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	changes, stop := st.Subscribe()
	defer stop()
	taker, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: "taker", Profile: "default", Source: "cli", Title: "Draft"}, "")
	if err != nil || taker.GetTitle() != "Draft" {
		t.Fatalf("reclaiming title from ended session = %v, %v", taker, err)
	}
	if notified := lifecycleTold(t, changes); !slices.Equal(notified, []string{"taker", "ghost"}) {
		t.Fatalf("notifications = %v, want [taker ghost]", notified)
	}
	if title := fencedText(t, st, `SELECT title FROM sessions WHERE id = 'ghost'`); title != "" {
		t.Fatalf("ended session retained reclaimed title %q", title)
	}
}

// TestDiscardUnadmittedRemovesWithoutRetiring checks deleting an unused session without writing a retirement marker (upstream
// test_discard_unadmitted.py and test_discard_unadmitted_removes_row_and_transcript_without_retiring).
func TestDiscardUnadmittedRemovesWithoutRetiring(t *testing.T) {
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	if _, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: "seed", Profile: "default", Source: "cli"}, "only for the seed"); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('seed', 'user', 'seed copy', 1, 'u1')`)
	lifecycleChild(t, st, "seed-branch", "seed", sessions.RelationBranch)
	changes, stop := st.Subscribe()
	defer stop()
	removed, err := st.DiscardUnadmitted(ctx, "seed")
	if err != nil || !slices.Equal(removed, []string{"seed"}) {
		t.Fatalf("DiscardUnadmitted = %v, %v, want [seed]", removed, err)
	}
	if notified := lifecycleTold(t, changes); !slices.Equal(notified, []string{"seed", "seed-branch"}) {
		t.Fatalf("notifications = %v, want [seed seed-branch]", notified)
	}
	lifecycleGone(t, st, "seed", "DiscardUnadmitted")
	for query, want := range map[string]string{
		`SELECT COUNT(*) FROM messages WHERE session_id = 'seed'`:                           "0",
		`SELECT COUNT(*) FROM retired_sessions WHERE session_id IN ('seed', 'seed-branch')`: "0",
		`SELECT COUNT(*) FROM system_prompts WHERE prompt = 'only for the seed'`:            "0",
		`SELECT COALESCE(parent_session_id, '') FROM sessions WHERE id = 'seed-branch'`:     "",
		`SELECT runtime_revision FROM sessions WHERE id = 'seed-branch'`:                    "1",
	} {
		if got := fencedText(t, st, query); got != want {
			t.Fatalf("%s = %q, want %q", query, got, want)
		}
	}
	for _, id := range []string{"seed", "ghost", ""} {
		if again, err := st.DiscardUnadmitted(ctx, id); err != nil || len(again) != 0 {
			t.Fatalf("DiscardUnadmitted(%q) = %v, %v, want empty", id, again, err)
		}
	}
	if _, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: "seed", Profile: "default", Source: "cli"}, ""); err != nil {
		t.Fatalf("recreating discarded session failed: %v", err)
	}
}

// TestDiscardUnadmittedLeavesASessionInUseToDelete checks live-work guards and fallback to fenced Delete for sessions in use (upstream
// test_discard_admitted_row_takes_the_fenced_delete_path).
func TestDiscardUnadmittedLeavesASessionInUseToDelete(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	kept := func(id string, err error, what string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: DiscardUnadmitted succeeded, want error", what)
		}
		if _, err := st.Get(ctx, id); err != nil {
			t.Fatalf("%s: Get(%s) after refused discard = %v", what, id, err)
		}
	}

	lifecycleMade(t, st, "busy", "cli", "")
	ledgerInsert(t, st, "busy-input", "busy", "[]", "queued", "", 1, nil)
	_, err := st.DiscardUnadmitted(ctx, "busy")
	refusedWith(t, err, fault.ReasonSessionBusy, "discard with queued input")
	kept("busy", err, "queued input")

	lifecycleMade(t, st, "unknown", "cli", "")
	ledgerInsert(t, st, "unknown-input", "unknown", "[]", "unknown", "", 1, 1)
	_, err = st.DiscardUnadmitted(ctx, "unknown")
	refusedWith(t, err, fault.ReasonUnknownExecution, "discard with unknown execution")
	kept("unknown", err, "unknown execution")

	lifecycleMade(t, st, "leased", "cli", "")
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES ('leased', ?, 1, ?)`,
		st.self()+":turn", now()+3600)
	_, err = st.DiscardUnadmitted(ctx, "leased")
	if !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Fatalf("discard with turn lease = %v, want ErrTurnLeaseLost", err)
	}
	kept("leased", err, "turn lease")

	for _, relation := range []string{sessions.RelationSubagent, sessions.RelationContinuation} {
		parent := "made-" + relation
		lifecycleMade(t, st, parent, "cli", "")
		lifecycleChild(t, st, parent+"-child", parent, relation)
		if relation == sessions.RelationContinuation {
			fencedExec(t, st, `UPDATE sessions SET ended_at = 5, end_reason = ? WHERE id = ?`, sessions.EndCompression, parent)
		}
		removed, err := st.DiscardUnadmitted(ctx, parent)
		if err != nil || !slices.Equal(removed, []string{parent, parent + "-child"}) {
			t.Fatalf("DiscardUnadmitted(%s) = %v, %v, want [%s %s-child]", relation, removed, err, parent, parent)
		}
		lifecycleGone(t, st, parent, "DiscardUnadmitted->Delete")
		lifecycleGone(t, st, parent+"-child", "DiscardUnadmitted->Delete")
	}

	other, _ := openTestStore(t, dir)
	lifecycleMade(t, other, "theirs", "cli", "")
	_, err = st.DiscardUnadmitted(ctx, "theirs")
	if !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("DiscardUnadmitted on live remote session = %v, want *sessions.Elsewhere", err)
	}
	kept("theirs", err, "remote owner")
}

// TestUnarchiveTakesOffOnlyTheSweptArchive checks clearing idle-sweep archives across a lineage (upstream _unarchive_auto_archived_lineage).
func TestUnarchiveTakesOffOnlyTheSweptArchive(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	unarchive := func(id string) bool {
		t.Helper()
		changed, err := st.Unarchive(ctx, id)
		if err != nil {
			t.Fatalf("Unarchive(%q): %v", id, err)
		}
		return changed
	}

	lifecycleMade(t, st, "swept", "cli", "")
	lifecycleChild(t, st, "swept-next", "swept", sessions.RelationContinuation)
	fencedExec(t, st, `UPDATE sessions SET archived = 1, auto_archived = 1 WHERE id IN ('swept', 'swept-next')`)
	if !unarchive("swept-next") {
		t.Fatal("Unarchive on swept lineage returned false")
	}
	for _, id := range []string{"swept", "swept-next"} {
		if marks := lifecycleArchived(t, st, id); marks != "0:0" {
			t.Fatalf("Unarchive left %s archive flags %s", id, marks)
		}
	}
	if unarchive("swept") {
		t.Fatal("second Unarchive returned true")
	}

	lifecycleMade(t, st, "mixed", "cli", "")
	lifecycleChild(t, st, "mixed-next", "mixed", sessions.RelationContinuation)
	fencedExec(t, st, `UPDATE sessions SET archived = 1, auto_archived = 1 WHERE id = 'mixed'`)
	fencedExec(t, st, `UPDATE sessions SET archived = 1, auto_archived = 0 WHERE id = 'mixed-next'`)
	if unarchive("mixed") || lifecycleArchived(t, st, "mixed") != "1:1" || lifecycleArchived(t, st, "mixed-next") != "1:0" {
		t.Fatal("Unarchive modified manually archived lineage")
	}
	lifecycleMade(t, st, "shown", "cli", "")
	if unarchive("shown") || unarchive("missing") {
		t.Fatal("Unarchive returned true on unarchived or missing session")
	}

	other, _ := openTestStore(t, dir)
	lifecycleMade(t, other, "theirs", "cli", "")
	fencedExec(t, st, `UPDATE sessions SET archived = 1, auto_archived = 1 WHERE id = 'theirs'`)
	if _, err := st.Unarchive(ctx, "theirs"); !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("Unarchive on live remote session = %v, want *sessions.Elsewhere", err)
	}
	if lifecycleArchived(t, st, "theirs") != "1:1" {
		t.Fatal("refused Unarchive modified archive state")
	}
}

// TestDeleteEmptyTakesOnlyEndedEmptySessions verifies delete_empty filters, dry-run output, and Unneeded reporting (upstream
// count_empty_sessions, delete_empty_sessions, test_delete_empty_pinned_contract.py, test_empty_sweep_archived_transcript.py).
func TestDeleteEmptyTakesOnlyEndedEmptySessions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	kept := []string{"empty-open", "empty-archived", "empty-pinned", "empty-rewound", "empty-populated", "pin-root"}
	for _, id := range append([]string{"empty-plain"}, kept...) {
		storedSession(t, st, &sessionsv1.Session{Id: id})
	}
	for _, id := range []string{"empty-rewound", "empty-populated", "pin-root"} {
		storedMessages(t, st, id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "message in " + id})
	}
	storedExec(t, st, `UPDATE sessions SET message_count = CASE WHEN id = 'empty-rewound' THEN 0 ELSE 1 END
		WHERE id IN ('empty-rewound', 'empty-populated', 'pin-root')`)
	storedExec(t, st, `UPDATE sessions SET archived = 1 WHERE id = 'empty-archived'`)
	storedExec(t, st, `UPDATE sessions SET pinned = 1 WHERE id IN ('empty-pinned', 'pin-root')`)
	storedExec(t, st, `UPDATE sessions SET ended_at = started_at, end_reason = 'compression' WHERE id = 'pin-root'`)
	storedExec(t, st, `INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at)
		VALUES ('pin-tip', 'default', 'app', 'continuation', 'pin-root', 'pin-root', 50)`)
	kept = append(kept, "pin-tip")
	storedExec(t, st, `UPDATE sessions SET ended_at = 60, end_reason = 'new_session' WHERE id IN ('empty-plain', 'empty-archived', 'empty-pinned',
		'empty-rewound', 'empty-spoken', 'pin-tip')`)
	var lines []string
	progress := func(line string, _ sessions.Tone) { lines = append(lines, line) }
	if err := st.deleteEmpty(ctx, &sessionsv1.MaintainRequest{DryRun: true}, progress); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "would delete 1 empty ended session") {
		t.Errorf("dry-run output = %q, want 1 candidate", lines)
	}
	if _, err := st.Get(ctx, "empty-plain"); err != nil {
		t.Fatalf("dry run deleted empty-plain: %v", err)
	}
	lines = nil
	if err := st.deleteEmpty(ctx, &sessionsv1.MaintainRequest{}, progress); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "Deleted 1 empty ended session") {
		t.Errorf("deleteEmpty output = %q, want 1 deleted", lines)
	}
	if _, err := st.Get(ctx, "empty-plain"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("empty-plain error = %v, want ErrNotFound", err)
	}
	for _, id := range kept {
		if _, err := st.Get(ctx, id); err != nil {
			t.Errorf("%s error = %v, want retained", id, err)
		}
	}
	if _, unneeded := errors.AsType[*sessions.Unneeded](st.deleteEmpty(ctx, &sessionsv1.MaintainRequest{}, progress)); !unneeded {
		t.Error("expected *sessions.Unneeded when no empty sessions remain")
	}
	if _, unneeded := errors.AsType[*sessions.Unneeded](st.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_DELETE_EMPTY},
		progress)); !unneeded {
		t.Error("Maintain(TASK_DELETE_EMPTY) did not return *sessions.Unneeded")
	}
}
