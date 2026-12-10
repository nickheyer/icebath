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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// lifecycleMade creates the session with the id on the profile default, from the source, with the chat key and the messages
func lifecycleMade(t *testing.T, st *store, id, source, key string, messages ...*sessionsv1.Message) {
	t.Helper()
	if _, err := st.Create(t.Context(), &sessionsv1.Session{Id: id, Profile: "default", Source: source, Peer: &sessionsv1.Peer{SessionKey: key}},
		messages...); err != nil {
		t.Fatal(err)
	}
}

// lifecycleChild inserts a session of the relation made from the parent, in its own conversation unless the relation is a continuation,
// which shares the conversation of its parent and, as a summary's continuation does, its source and surface, so the delete walk takes it
// as the same history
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

// lifecycleEnded returns the end reason of the session, - for none, a colon and 1 when it has an end stamp or 0 when it has none
func lifecycleEnded(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT COALESCE(end_reason, '-') || ':' || (ended_at IS NOT NULL) FROM sessions WHERE id = ?`, id)
}

// lifecycleArchived returns the archived and auto archived marks of the session, joined by a colon
func lifecycleArchived(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT archived || ':' || auto_archived FROM sessions WHERE id = ?`, id)
}

// lifecycleMarked sets the display metadata of the rows of the session with the text
func lifecycleMarked(t *testing.T, st *store, id, text, metadata string) {
	t.Helper()
	fencedExec(t, st, `UPDATE messages SET display_metadata = ? WHERE session_id = ? AND content = ?`, metadata, id, text)
}

// lifecycleTold returns the ids of the oldest change the watchers were told of that the test has not read, and fails the test when
// there is none
func lifecycleTold(t *testing.T, changes <-chan []string) []string {
	t.Helper()
	select {
	case ids := <-changes:
		return ids
	default:
		t.Fatal("the watchers were not told of a change")
		return nil
	}
}

// lifecycleGone fails the test unless the store does not have the session
func lifecycleGone(t *testing.T, st *store, id, what string) {
	t.Helper()
	if _, err := st.Get(t.Context(), id); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("%s: the session %s reads %v, want it gone", what, id, err)
	}
}

// End keeps the first end a session gets and refuses a reason that ends no conversation; Promote ends a session that has not ended with
// the reset reason, or the boundary it is given, keeps the first end of one that has, and reports false for a session the store does not
// have. Only an end that was written for a reset reason moves the conversation generation of the chat, once (upstream t3, t4, t9, t11,
// t12 of test_sessions_contract.py and _end_and_bump)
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
		t.Fatalf("the reset ended %q with the generation %s", lifecycleEnded(t, st, "reset"), generation())
	}
	first := stamp("reset")
	if err := st.End(ctx, "reset", sessions.EndIdle); err != nil {
		t.Fatal(err)
	}
	if lifecycleEnded(t, st, "reset") != sessions.EndReset+":1" || stamp("reset") != first || generation() != "1" {
		t.Fatalf("a second end left %q at %s with the generation %s", lifecycleEnded(t, st, "reset"), stamp("reset"), generation())
	}
	for _, reason := range []string{sessions.EndNewSession, sessions.EndImported} {
		lifecycleMade(t, st, reason, "telegram", "chat-key")
		if err := st.End(ctx, reason, reason); err != nil {
			t.Fatal(err)
		}
		if lifecycleEnded(t, st, reason) != reason+":1" || generation() != "1" {
			t.Fatalf("the end for %s left %q with the generation %s", reason, lifecycleEnded(t, st, reason), generation())
		}
	}
	lifecycleMade(t, st, "open", "telegram", "chat-key")
	refusedWith(t, st.End(ctx, "open", "tui_close"), fault.ReasonInvalidParams, "an end for a reason that ends no conversation")
	if lifecycleEnded(t, st, "open") != "-:0" {
		t.Fatalf("a refused end left %q", lifecycleEnded(t, st, "open"))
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
		t.Fatalf("the promotion of a live session left %q with the generation %s", lifecycleEnded(t, st, "open"), generation())
	}
	promoted := stamp("open")
	if promote("open", sessions.EndIdle) || lifecycleEnded(t, st, "open") != sessions.EndReset+":1" || stamp("open") != promoted ||
		generation() != "2" {
		t.Fatal("a second promotion wrote over the first end")
	}
	lifecycleMade(t, st, "idle", "telegram", "chat-key")
	if !promote("idle", sessions.EndIdle) || lifecycleEnded(t, st, "idle") != sessions.EndIdle+":1" || generation() != "3" {
		t.Fatalf("the promotion for an idle start left %q with the generation %s", lifecycleEnded(t, st, "idle"), generation())
	}
	for _, kept := range []string{sessions.EndNewSession, sessions.EndImported} {
		if promote(kept, "") || lifecycleEnded(t, st, kept) != kept+":1" {
			t.Fatalf("the promotion of a session that ended for %s left %q", kept, lifecycleEnded(t, st, kept))
		}
	}
	if promote("missing", "") || promote("", "") || generation() != "3" {
		t.Fatal("a promotion without a session ended something")
	}
	lifecycleGone(t, st, "missing", "a promotion of an id the store does not have")
	lifecycleMade(t, st, "refused", "telegram", "chat-key")
	for _, reason := range []string{"tui_close", sessions.EndImported, sessions.EndCompression} {
		_, err := st.Promote(ctx, "refused", reason)
		refusedWith(t, err, fault.ReasonInvalidParams, "a promotion for "+reason)
	}
	if lifecycleEnded(t, st, "refused") != "-:0" || generation() != "3" {
		t.Fatal("a refused promotion wrote an end")
	}

	other, _ := openTestStore(t, dir)
	lifecycleMade(t, other, "theirs", "telegram", "chat-key")
	if _, err := st.Promote(ctx, "theirs", ""); !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("the promotion of a session another live process runs gave %v", err)
	}
	if err := st.End(ctx, "theirs", sessions.EndReset); !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("the end of a session another live process runs gave %v", err)
	}
	if lifecycleEnded(t, st, "theirs") != "-:0" || generation() != "3" {
		t.Fatal("a refused end of another process's session was written")
	}
}

// RetireQueued takes only the active user rows the queued prompt key still marks out of the model's view, keeps them stored, counts the
// session's messages again, leaves its end as it is, takes nothing the second time and refuses a session another live process runs
// (upstream retire_undrained_queue_rows)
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
		t.Fatalf("RetireQueued took %d rows with %v, want 1", taken, err)
	}
	active := fencedText(t, st, `SELECT group_concat(content, '|') FROM (SELECT content FROM messages WHERE session_id = 'queue' AND active = 1
		ORDER BY id)`)
	if active != "first|answer|drained|marked answer" {
		t.Fatalf("the active rows are %q", active)
	}
	if stored := fencedText(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = 'queue'`); stored != "6" {
		t.Fatalf("the session stores %s rows, want all 6 kept", stored)
	}
	if count := fencedText(t, st, `SELECT message_count FROM sessions WHERE id = 'queue'`); count != "4" {
		t.Fatalf("the session counts %s messages, want 4", count)
	}
	if lifecycleEnded(t, st, "queue") != sessions.EndNewSession+":1" {
		t.Fatalf("RetireQueued changed the end to %q", lifecycleEnded(t, st, "queue"))
	}
	if again, err := st.RetireQueued(ctx, "queue"); err != nil || again != 0 {
		t.Fatalf("a second RetireQueued took %d rows with %v", again, err)
	}
	if none, err := st.RetireQueued(ctx, "missing"); err != nil || none != 0 {
		t.Fatalf("RetireQueued of an id the store does not have took %d rows with %v", none, err)
	}

	other, _ := openTestStore(t, dir)
	lifecycleMade(t, other, "theirs", "tui", "", user("waiting"))
	lifecycleMarked(t, st, "theirs", "waiting", `{"_queued_prompt":true}`)
	if _, err := st.RetireQueued(ctx, "theirs"); !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("RetireQueued of a session another live process runs gave %v", err)
	}
	if left := fencedText(t, st, `SELECT active FROM messages WHERE session_id = 'theirs'`); left != "1" {
		t.Fatal("a refused RetireQueued took a row")
	}
}

// Reopen clears every end but a summary's, takes back the queued prompts that never ran and the archive the idle sweep put on the
// conversation, keeps an archive a person chose, tells the watchers of every session it changed and changes nothing of a live session
// (upstream reopen_session, t5, t6)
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
	if told := lifecycleTold(t, changes); !slices.Equal(told, []string{"left", "left-older"}) {
		t.Fatalf("the watchers were told of %v, want left and left-older", told)
	}
	if lifecycleEnded(t, st, "left") != "-:0" {
		t.Fatalf("Reopen left the end %q", lifecycleEnded(t, st, "left"))
	}
	if active := fencedText(t, st, `SELECT active FROM messages WHERE session_id = 'left'`); active != "0" {
		t.Fatal("Reopen kept a queued prompt that never ran active")
	}
	for _, id := range []string{"left", "left-older"} {
		if marks := lifecycleArchived(t, st, id); marks != "0:0" {
			t.Fatalf("Reopen left %s archived %s", id, marks)
		}
	}

	lifecycleMade(t, st, "kept", "tui", "")
	if err := st.End(ctx, "kept", sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET archived = 1, auto_archived = 0 WHERE id = 'kept'`)
	if err := st.Reopen(ctx, "kept"); err != nil {
		t.Fatal(err)
	}
	if lifecycleEnded(t, st, "kept") != "-:0" || lifecycleArchived(t, st, "kept") != "1:0" {
		t.Fatalf("Reopen of a session a person archived left the end %q and the archive %s", lifecycleEnded(t, st, "kept"),
			lifecycleArchived(t, st, "kept"))
	}

	lifecycleMade(t, st, "summarized", "tui", "")
	fencedExec(t, st, `UPDATE sessions SET ended_at = 5, end_reason = ? WHERE id = 'summarized'`, sessions.EndCompression)
	if err := st.Reopen(ctx, "summarized"); err != nil {
		t.Fatal(err)
	}
	if lifecycleEnded(t, st, "summarized") != sessions.EndCompression+":1" {
		t.Fatal("Reopen cleared the end of a summary")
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
		t.Fatalf("Reopen of a live session changed %q to %q, told %d changes", before, after, len(changes))
	}
	if err := st.Reopen(ctx, "missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("Reopen of an id the store does not have gave %v", err)
	}
}

// ReopenClosed clears only an end chosen on purpose, never a summary's or a boundary, and only while no continuation follows the session,
// returning the reason it cleared; it clears an end without a reason too, makes its one attempt with no patience left, fails with
// contention when the store stays busy past its patience, lets only one of two callers clear one end, and refuses a session another live
// process runs (upstream reopen_if_explicitly_closed and its tests in test_sessions.py)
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
			t.Fatalf("ReopenClosed of an end for %q gave %q, %v and left %q", reason, got, ok, lifecycleEnded(t, st, id))
		}
		if got, ok := reopen(id, time.Second); ok || got != "" {
			t.Fatalf("ReopenClosed of the reopened session for %q gave %q, %v", reason, got, ok)
		}
	}
	closed("no-reason", nil)
	if got, ok := reopen("no-reason", time.Second); !ok || got != "" || lifecycleEnded(t, st, "no-reason") != "-:0" {
		t.Fatalf("ReopenClosed of an end without a reason gave %q, %v", got, ok)
	}
	for _, reason := range []string{sessions.EndNewSession, sessions.EndReset, sessions.EndSwitch, sessions.EndIdle, sessions.EndDaily,
		sessions.EndSuspended, sessions.EndResumeExpired, sessions.EndCompression} {
		id := "kept-" + reason
		closed(id, reason)
		if got, ok := reopen(id, time.Second); ok || got != "" || lifecycleEnded(t, st, id) != reason+":1" {
			t.Fatalf("ReopenClosed of an end for %s gave %q, %v and left %q", reason, got, ok, lifecycleEnded(t, st, id))
		}
	}
	lifecycleMade(t, st, "open", "tui", "")
	for _, id := range []string{"open", "missing", ""} {
		if got, ok := reopen(id, time.Second); ok || got != "" {
			t.Fatalf("ReopenClosed(%q) gave %q, %v", id, got, ok)
		}
	}
	lifecycleGone(t, st, "missing", "ReopenClosed of an id the store does not have")

	closed("parent", "tui_close")
	for _, relation := range []string{sessions.RelationBranch, sessions.RelationSubagent, sessions.RelationFork, sessions.RelationSpawned} {
		lifecycleChild(t, st, "parent-"+relation, "parent", relation)
	}
	if got, ok := reopen("parent", time.Second); !ok || got != "tui_close" {
		t.Fatalf("a child that continues nothing kept the session closed: %q, %v", got, ok)
	}
	closed("parent", "tui_close")
	lifecycleChild(t, st, "parent-next", "parent", sessions.RelationContinuation)
	if got, ok := reopen("parent", time.Second); ok || got != "" || lifecycleEnded(t, st, "parent") != "tui_close:1" {
		t.Fatalf("ReopenClosed of a session a continuation follows gave %q, %v", got, ok)
	}

	for _, patience := range []time.Duration{0, -time.Second} {
		closed("patient", "cli_close")
		if got, ok := reopen("patient", patience); !ok || got != "cli_close" {
			t.Fatalf("ReopenClosed with a patience of %s on a free store gave %q, %v", patience, got, ok)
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
		t.Fatalf("ReopenClosed with no patience on a busy store gave %v, %v, want contention", reopened, err)
	}
	if lifecycleEnded(t, st, "contended") != "cli_close:1" {
		t.Fatal("ReopenClosed that gave up waiting cleared the end")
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
					results[i] = "none"
				}
			})
		}
		wins.Wait()
		slices.Sort(results)
		if !slices.Equal(results, []string{"cli_close", "none"}) {
			t.Fatalf("two callers of ReopenClosed in round %d gave %v, want one clear", round, results)
		}
	}

	other, _ := openTestStore(t, dir)
	lifecycleMade(t, other, "theirs", "tui", "")
	fencedExec(t, st, `UPDATE sessions SET ended_at = 5, end_reason = 'tui_close' WHERE id = 'theirs'`)
	if _, _, err := st.ReopenClosed(ctx, "theirs", "test", time.Second); !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("ReopenClosed of a session another live process runs gave %v", err)
	}
	if lifecycleEnded(t, st, "theirs") != "tui_close:1" {
		t.Fatal("a refused ReopenClosed cleared the end")
	}
}

// CreateExclusive writes the bare session once with its sanitized title as a user title, its settings and its prompt, and returns the
// stored record; an id a session has is refused before the title, an id a delete retired is session_deleted while its marker lives, a
// title another session holds is refused naming that session, and each refusal writes nothing. A title a rename could take, such as a
// ghost's, is taken and the watchers hear of the ghost (upstream create_exclusive and its three contract tests)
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
		t.Fatalf("the stored record reads %v with %v, want the returned %v", got, err, created)
	}
	if created.GetId() != "ex1" || created.GetSource() != "api_server" || created.GetSurface() != "api_server" ||
		created.GetModel() != "model-a" || created.GetModelConfig() != config || created.GetProfile() != "default" {
		t.Fatalf("the created record is %v", created)
	}
	if created.GetTitle() != "Ops board" || created.GetTitleSource() != sessions.TitleUser || created.GetHidden() ||
		created.GetEnded() != nil || created.GetMessages() != 0 || created.GetParentId() != "" {
		t.Fatalf("the created record is %v", created)
	}
	if prompt, err := st.SystemPrompt(ctx, "ex1"); err != nil || prompt != "be brief" {
		t.Fatalf("the stored prompt is %q, %v", prompt, err)
	}
	_, err = st.CreateExclusive(ctx, &sessionsv1.Session{Id: "ex1", Profile: "default", Source: "other", Title: "Else"}, "")
	if conflict, ok := errors.AsType[*fault.Conflict](err); !ok || conflict.ID != "ex1" || !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("a second create of the id gave %v", err)
	}
	if got, err := st.Get(ctx, "ex1"); err != nil || !proto.Equal(got, created) {
		t.Fatal("a refused create changed the stored session")
	}

	if bare, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: "ex2", Profile: "default", Source: "bot_room", Title: "   ",
		ModelConfig: "{}"}, ""); err != nil || bare.GetTitle() != "" || bare.GetTitleSource() != "" || bare.GetModelConfig() != "" {
		t.Fatalf("a create with a blank title and empty settings gave %v, %v", bare, err)
	}
	if prompt, err := st.SystemPrompt(ctx, "ex2"); err != nil || prompt != "" {
		t.Fatalf("a create without a prompt stored %q, %v", prompt, err)
	}
	if _, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: "ex4", Profile: "default", Source: "cli",
		Title: strings.Repeat("x", sessions.MaxTitle+1)}, ""); err == nil {
		t.Fatal("a create with a title over the limit succeeded")
	}
	lifecycleGone(t, st, "ex4", "a create with a long title")
	_, err = st.CreateExclusive(ctx, &sessionsv1.Session{Id: "ex5", Profile: "default", Source: "cli", ModelConfig: "[1]"}, "")
	refusedWith(t, err, fault.ReasonInvalidParams, "a create with settings that are no object")
	lifecycleGone(t, st, "ex5", "a create with settings that are no object")
	minted, err := st.CreateExclusive(ctx, &sessionsv1.Session{Profile: "default", Source: "cli"}, "")
	if err != nil || minted.GetId() == "" {
		t.Fatalf("a create without an id gave %v, %v", minted, err)
	}

	if _, err := st.Create(ctx, &sessionsv1.Session{Id: "holder", Profile: "default", Source: "cli", Title: "Group: r1"}); err != nil {
		t.Fatal(err)
	}
	_, err = st.CreateExclusive(ctx, &sessionsv1.Session{Id: "late", Profile: "default", Source: "bot_room", Title: " Group:  r1 "}, "")
	if conflict, ok := errors.AsType[*sessions.TitleConflict](err); !ok || conflict.Title != "Group: r1" || conflict.Holder != "holder" ||
		!errors.Is(err, fault.ErrConflict) {
		t.Fatalf("a create with a held title gave %v", err)
	}
	lifecycleGone(t, st, "late", "a create with a held title")
	_, err = st.CreateExclusive(ctx, &sessionsv1.Session{Id: "holder", Profile: "default", Source: "cli", Title: "Group: r1"}, "")
	if _, ok := errors.AsType[*fault.Conflict](err); !ok {
		t.Fatalf("a create of a taken id with a held title gave %v, want the id refused first", err)
	}

	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES ('gone', ?, 0)`, now())
	_, err = st.CreateExclusive(ctx, &sessionsv1.Session{Id: "gone", Profile: "default", Source: "cli"}, "")
	if _, ok := errors.AsType[*fault.Retired](err); !ok || !errors.Is(err, fault.ErrRetired) {
		t.Fatalf("a create of a retired id gave %v", err)
	}
	refusedWith(t, err, fault.ReasonSessionDeleted, "a create of a retired id")
	lifecycleGone(t, st, "gone", "a create of a retired id")
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES ('aged', 1, 1)`)
	if _, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: "aged", Profile: "default", Source: "cli"}, ""); err != nil {
		t.Fatalf("a create of an id whose sweep marker aged out gave %v", err)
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
		t.Fatalf("a create with a title a ghost holds gave %v, %v", taker, err)
	}
	if told := lifecycleTold(t, changes); !slices.Equal(told, []string{"taker", "ghost"}) {
		t.Fatalf("the watchers were told of %v, want taker and ghost", told)
	}
	if title := fencedText(t, st, `SELECT title FROM sessions WHERE id = 'ghost'`); title != "" {
		t.Fatalf("the ghost kept the title %q", title)
	}
}

// DiscardUnadmitted removes a session nobody was admitted to with its messages and its prompt, leaves the sessions made from it without
// a parent, writes no retirement marker, so the id can be created again, and gives an empty list for an id the store does not have
// (upstream test_discard_unadmitted.py and test_discard_unadmitted_removes_row_and_transcript_without_retiring)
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
		t.Fatalf("DiscardUnadmitted gave %v, %v, want the session", removed, err)
	}
	if told := lifecycleTold(t, changes); !slices.Equal(told, []string{"seed", "seed-branch"}) {
		t.Fatalf("the watchers were told of %v, want the session and its branch", told)
	}
	lifecycleGone(t, st, "seed", "a discard")
	for query, want := range map[string]string{
		`SELECT COUNT(*) FROM messages WHERE session_id = 'seed'`:                           "0",
		`SELECT COUNT(*) FROM retired_sessions WHERE session_id IN ('seed', 'seed-branch')`: "0",
		`SELECT COUNT(*) FROM system_prompts WHERE prompt = 'only for the seed'`:            "0",
		`SELECT COALESCE(parent_session_id, '') FROM sessions WHERE id = 'seed-branch'`:     "",
		`SELECT runtime_revision FROM sessions WHERE id = 'seed-branch'`:                    "1",
	} {
		if got := fencedText(t, st, query); got != want {
			t.Fatalf("%s reads %q after the discard, want %q", query, got, want)
		}
	}
	for _, id := range []string{"seed", "ghost", ""} {
		if again, err := st.DiscardUnadmitted(ctx, id); err != nil || len(again) != 0 {
			t.Fatalf("DiscardUnadmitted(%q) gave %v, %v, want nothing", id, again, err)
		}
	}
	if _, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: "seed", Profile: "default", Source: "cli"}, ""); err != nil {
		t.Fatalf("the discarded id can't be created again: %v", err)
	}
}

// A session in use is never removed in place: live work on it refuses the discard as the delete refuses it, a running turn and another
// live process keep it, and a session with a continuation or a subagent session goes through Delete, which removes what it reaches
// (upstream test_discard_admitted_row_takes_the_fenced_delete_path)
func TestDiscardUnadmittedLeavesASessionInUseToDelete(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	kept := func(id string, err error, what string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: the discard went through", what)
		}
		if _, err := st.Get(ctx, id); err != nil {
			t.Fatalf("%s: the session reads %v after the refused discard", what, err)
		}
	}

	lifecycleMade(t, st, "busy", "cli", "")
	ledgerInsert(t, st, "busy-input", "busy", "[]", "queued", "", 1, nil)
	_, err := st.DiscardUnadmitted(ctx, "busy")
	refusedWith(t, err, fault.ReasonSessionBusy, "a discard of a session with a queued input")
	kept("busy", err, "a queued input")

	lifecycleMade(t, st, "unknown", "cli", "")
	ledgerInsert(t, st, "unknown-input", "unknown", "[]", "unknown", "", 1, 1)
	_, err = st.DiscardUnadmitted(ctx, "unknown")
	refusedWith(t, err, fault.ReasonUnknownExecution, "a discard of a session with an input of unknown outcome")
	kept("unknown", err, "an input of unknown outcome")

	lifecycleMade(t, st, "leased", "cli", "")
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES ('leased', ?, 1, ?)`,
		st.self()+":turn", now()+3600)
	_, err = st.DiscardUnadmitted(ctx, "leased")
	if !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Fatalf("a discard of a session a turn runs in gave %v", err)
	}
	kept("leased", err, "a running turn")

	for _, relation := range []string{sessions.RelationSubagent, sessions.RelationContinuation} {
		parent := "made-" + relation
		lifecycleMade(t, st, parent, "cli", "")
		lifecycleChild(t, st, parent+"-child", parent, relation)
		if relation == sessions.RelationContinuation {
			// A continuation follows a session that compression ended
			fencedExec(t, st, `UPDATE sessions SET ended_at = 5, end_reason = ? WHERE id = ?`, sessions.EndCompression, parent)
		}
		removed, err := st.DiscardUnadmitted(ctx, parent)
		if err != nil || !slices.Equal(removed, []string{parent, parent + "-child"}) {
			t.Fatalf("a discard of a session with a %s gave %v, %v, want both removed by Delete", relation, removed, err)
		}
		lifecycleGone(t, st, parent, "a discard through Delete")
		lifecycleGone(t, st, parent+"-child", "a discard through Delete")
	}

	other, _ := openTestStore(t, dir)
	lifecycleMade(t, other, "theirs", "cli", "")
	_, err = st.DiscardUnadmitted(ctx, "theirs")
	if !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("a discard of a session another live process runs gave %v", err)
	}
	kept("theirs", err, "another live process")
}

// Unarchive takes the idle sweep's archive off every session of the conversation and reports it once; a conversation a person archived
// in any session, one with no archive and an id the store does not have report false with nothing written, and a session another live
// process runs refuses the whole write (upstream _unarchive_auto_archived_lineage behind unarchive_recoverable)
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
		t.Fatal("Unarchive of a swept conversation changed nothing")
	}
	for _, id := range []string{"swept", "swept-next"} {
		if marks := lifecycleArchived(t, st, id); marks != "0:0" {
			t.Fatalf("Unarchive left %s archived %s", id, marks)
		}
	}
	if unarchive("swept") {
		t.Fatal("a second Unarchive reported a change")
	}

	lifecycleMade(t, st, "mixed", "cli", "")
	lifecycleChild(t, st, "mixed-next", "mixed", sessions.RelationContinuation)
	fencedExec(t, st, `UPDATE sessions SET archived = 1, auto_archived = 1 WHERE id = 'mixed'`)
	fencedExec(t, st, `UPDATE sessions SET archived = 1, auto_archived = 0 WHERE id = 'mixed-next'`)
	if unarchive("mixed") || lifecycleArchived(t, st, "mixed") != "1:1" || lifecycleArchived(t, st, "mixed-next") != "1:0" {
		t.Fatal("Unarchive took off the archive of a conversation a person archived")
	}
	lifecycleMade(t, st, "shown", "cli", "")
	if unarchive("shown") || unarchive("missing") {
		t.Fatal("Unarchive reported a change without an archive")
	}

	other, _ := openTestStore(t, dir)
	lifecycleMade(t, other, "theirs", "cli", "")
	fencedExec(t, st, `UPDATE sessions SET archived = 1, auto_archived = 1 WHERE id = 'theirs'`)
	if _, err := st.Unarchive(ctx, "theirs"); !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("Unarchive of a session another live process runs gave %v", err)
	}
	if lifecycleArchived(t, st, "theirs") != "1:1" {
		t.Fatal("a refused Unarchive took the archive off")
	}
}

// The delete_empty task deletes the sessions that ended with no message, counted or stored, and on a dry run counts them and deletes
// nothing. An open session, an archived one, a pinned one, the empty continuation of a pinned conversation, one whose rows a rewind left
// out of its count and one with a message stay, and a run with nothing to delete says so (upstream count_empty_sessions,
// delete_empty_sessions; test_delete_empty_pinned_contract.py, test_empty_sweep_archived_transcript.py, test_session_delete.py
// test_count_and_delete_empties_only)
func TestDeleteEmptyTakesOnlyEndedEmptySessions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	kept := []string{"empty-open", "empty-archived", "empty-pinned", "empty-rewound", "empty-spoken", "pin-root"}
	for _, id := range append([]string{"empty-plain"}, kept...) {
		storedSession(t, st, &sessionsv1.Session{Id: id})
	}
	for _, id := range []string{"empty-rewound", "empty-spoken", "pin-root"} {
		storedMessages(t, st, id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "said in " + id})
	}
	storedExec(t, st, `UPDATE sessions SET message_count = CASE WHEN id = 'empty-rewound' THEN 0 ELSE 1 END
		WHERE id IN ('empty-rewound', 'empty-spoken', 'pin-root')`)
	storedExec(t, st, `UPDATE sessions SET archived = 1 WHERE id = 'empty-archived'`)
	storedExec(t, st, `UPDATE sessions SET pinned = 1 WHERE id IN ('empty-pinned', 'pin-root')`)
	storedExec(t, st, `UPDATE sessions SET ended_at = started_at, end_reason = 'compression' WHERE id = 'pin-root'`)
	storedExec(t, st, `INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at)
		VALUES ('pin-tip', 'default', 'app', 'continuation', 'pin-root', 'pin-root', 50)`)
	kept = append(kept, "pin-tip")
	storedExec(t, st, `UPDATE sessions SET ended_at = 60, end_reason = 'new_session' WHERE id IN ('empty-plain', 'empty-archived', 'empty-pinned',
		'empty-rewound', 'empty-spoken', 'pin-tip')`)
	var said []string
	progress := func(line string, _ sessions.Tone) { said = append(said, line) }
	if err := st.deleteEmpty(ctx, &sessionsv1.MaintainRequest{DryRun: true}, progress); err != nil {
		t.Fatal(err)
	}
	if len(said) != 1 || !strings.Contains(said[0], "would delete 1 session that") {
		t.Errorf("the dry run says %q, want one session counted", said)
	}
	if _, err := st.Get(ctx, "empty-plain"); err != nil {
		t.Fatalf("the dry run deleted the empty session: %v", err)
	}
	said = nil
	if err := st.deleteEmpty(ctx, &sessionsv1.MaintainRequest{}, progress); err != nil {
		t.Fatal(err)
	}
	if len(said) != 1 || !strings.Contains(said[0], "Deleted 1 session that") {
		t.Errorf("the task says %q, want one session deleted", said)
	}
	if _, err := st.Get(ctx, "empty-plain"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("the empty session reads %v after the task, want it gone", err)
	}
	for _, id := range kept {
		if _, err := st.Get(ctx, id); err != nil {
			t.Errorf("%s reads %v after the task, want it kept", id, err)
		}
	}
	if _, unneeded := errors.AsType[*sessions.Unneeded](st.deleteEmpty(ctx, &sessionsv1.MaintainRequest{}, progress)); !unneeded {
		t.Error("a run with no empty session left did not say that none needs deleting")
	}
	// Maintain runs the task by its enum, so a client that names the task reaches the same answer
	if _, unneeded := errors.AsType[*sessions.Unneeded](st.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_DELETE_EMPTY},
		progress)); !unneeded {
		t.Error("Maintain with the task delete_empty did not run the task")
	}
}
