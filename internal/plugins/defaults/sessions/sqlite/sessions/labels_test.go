package sessions

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// sessionFrom creates a default-profile session with the given source and returns its ID.
func sessionFrom(t *testing.T, st *store, source string) string {
	t.Helper()
	made, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: source})
	if err != nil {
		t.Fatal(err)
	}
	return made.GetId()
}

// labelIs asserts that the session matches title, source, and hidden flag.
func labelIs(t *testing.T, st *store, id, title, source string, hidden bool) {
	t.Helper()
	got, err := st.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetTitle() != title || got.GetTitleSource() != source || got.GetHidden() != hidden {
		t.Fatalf("session %s has title=%q source=%q hidden=%t, want title=%q source=%q hidden=%t", id, got.GetTitle(), got.GetTitleSource(),
			got.GetHidden(), title, source, hidden)
	}
}

// Verifies that LabelHidden sets title and hidden under the epoch fence, ignores missing sessions, and rejects conflicts and stale epochs.
func TestLabelHiddenTitlesAndHidesUnderTheEpoch(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	room, other := sessionFrom(t, st, "api"), sessionFrom(t, st, "api")
	epoch := begunEpoch(t, st, "instance-contract")
	if err := st.LabelHidden(ctx, epoch, room, "Group: r1"); err != nil {
		t.Fatalf("LabelHidden: %v", err)
	}
	labelIs(t, st, room, "Group: r1", sessions.TitleUser, true)
	if err := st.LabelHidden(ctx, epoch, "s-none", "Group: r9"); err != nil {
		t.Fatalf("LabelHidden on missing session: %v", err)
	}
	if _, err := st.Get(ctx, "s-none"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("LabelHidden created missing session: %v", err)
	}
	err := st.LabelHidden(ctx, epoch, other, "Group: r1")
	conflict, taken := errors.AsType[*sessions.TitleConflict](err)
	if !taken || conflict.Holder != room || conflict.Title != "Group: r1" || !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("duplicate title returned %v, want TitleConflict naming %s", err, room)
	}
	labelIs(t, st, other, "", "", false)
	begunEpoch(t, st, "instance-contract")
	staleEpoch(t, st.LabelHidden(ctx, epoch, other, "Group: r2"), "LabelHidden under retired epoch")
	staleEpoch(t, st.LabelHidden(ctx, epoch, "s-none", "Group: r2"), "LabelHidden on missing session under retired epoch")
	labelIs(t, st, other, "", "", false)
}

// Verifies title sanitization, max length, user-title precedence, conversation hiding, BotChat protection, watchers, and ownership checks.
func TestLabelHiddenKeepsTheStoreRules(t *testing.T) {
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	ctx := t.Context()
	epoch := begunEpoch(t, st, "labels")
	first, continued := sessionFrom(t, st, "room"), sessionFrom(t, st, "room")
	fencedExec(t, st, `UPDATE sessions SET conversation_id = ? WHERE id = ?`, first, continued)
	if err := st.LabelHidden(ctx, epoch, continued, "  Room:   alpha "); err != nil {
		t.Fatalf("LabelHidden: %v", err)
	}
	labelIs(t, st, continued, "Room: alpha", sessions.TitleUser, true)
	labelIs(t, st, first, "", "", true)
	if stored, err := st.SetTitle(ctx, continued, "Something else", sessions.TitleLLM); err != nil || stored != "" {
		t.Fatalf("LLM title over user label stored %q, %v; want empty", stored, err)
	}
	labelIs(t, st, continued, "Room: alpha", sessions.TitleUser, true)

	long := strings.Repeat("x", sessions.MaxTitle+1)
	_, refused := sessions.SanitizeTitle(long)
	if err := st.LabelHidden(ctx, epoch, continued, long); err == nil || refused == nil || err.Error() != refused.Error() {
		t.Fatalf("oversized label returned %v, want %v", err, refused)
	}
	for _, bad := range []string{"", "\xff"} {
		refusal, ok := fault.Refused(st.LabelHidden(ctx, epoch, bad, "Room: beta"))
		if !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "session_id" {
			t.Fatalf("invalid session_id %q returned %v, want invalid_params", bad, refusal)
		}
	}
	labelIs(t, st, continued, "Room: alpha", sessions.TitleUser, true)
	if err := st.LabelHidden(ctx, epoch, continued, " "); err != nil {
		t.Fatalf("blank label failed: %v", err)
	}
	labelIs(t, st, continued, "", "", true)

	bot, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "bot", Title: sessions.BotChat, Hidden: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, locked := errors.AsType[*sessions.BotChatLocked](st.LabelHidden(ctx, epoch, bot.GetId(), "Room: gamma")); !locked {
		t.Fatal("LabelHidden overwrote hidden Bot Session title")
	}
	if err := st.LabelHidden(ctx, epoch, bot.GetId(), sessions.BotChat); err != nil {
		t.Fatalf("re-applying BotChat title failed: %v", err)
	}
	labelIs(t, st, bot.GetId(), sessions.BotChat, sessions.TitleUser, true)

	plain := sessionFrom(t, st, "room")
	changes, stop := st.Subscribe()
	if err := st.LabelHidden(ctx, epoch, plain, "Room: delta"); err != nil {
		t.Fatalf("LabelHidden: %v", err)
	}
	select {
	case ids := <-changes:
		if !slices.Equal(ids, []string{plain}) {
			t.Fatalf("watchers received %v, want %s", ids, plain)
		}
	default:
		t.Fatal("watchers were not notified of LabelHidden")
	}
	if err := st.LabelHidden(ctx, epoch, plain, "Room: delta"); err != nil {
		t.Fatalf("idempotent LabelHidden: %v", err)
	}
	select {
	case ids := <-changes:
		t.Fatalf("watchers unexpectedly notified of %v on no-op LabelHidden", ids)
	default:
	}
	stop()

	elsewhere, _ := openTestStore(t, dir)
	theirs := sessionFrom(t, elsewhere, "room")
	if err := elsewhere.Own(ctx, theirs); err != nil {
		t.Fatal(err)
	}
	if _, refused := errors.AsType[*sessions.Elsewhere](st.LabelHidden(ctx, epoch, theirs, "Room: epsilon")); !refused {
		t.Fatal("LabelHidden succeeded on session owned by another live process")
	}
	labelIs(t, elsewhere, theirs, "", "", false)
}

// Verifies that sessions.Label opens an epoch if needed, deduplicates taken titles with #N suffixes, and skips redundant writes.
func TestLabelNumbersATakenTitleAndBeginsAnEpoch(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	first, second := sessionFrom(t, st, "room"), sessionFrom(t, st, "room")
	read := func(id string) *sessionsv1.Session {
		t.Helper()
		got, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	labeled := func(id, title, instance, want string) {
		t.Helper()
		if got, err := sessions.Label(ctx, st, read(id), title, instance); err != nil || got != want {
			t.Fatalf("Label(%s, %q) = %q, %v, want %q", id, title, got, err, want)
		}
	}
	epochIs(t, st, 0)
	labeled(first, "Room: Plans", "labels", "Room: Plans")
	labelIs(t, st, first, "Room: Plans", sessions.TitleUser, true)
	epoch, ok, err := epochs{st}.CurrentEpoch(ctx)
	if err != nil || !ok {
		t.Fatalf("Label did not begin an epoch: %v", err)
	}
	if instance := fencedText(t, st, `SELECT instance FROM runtime_epochs WHERE epoch = ?`, int64(epoch)); instance != "labels" {
		t.Fatalf("epoch instance = %q, want labels", instance)
	}
	labeled(second, "Room: Plans", "labels", "Room: Plans #2")
	labelIs(t, st, second, "Room: Plans #2", sessions.TitleUser, true)

	fencedExec(t, st, `UPDATE runtime_epochs SET retired_at = 1`)
	epochIs(t, st, 0)
	labeled(first, "Room: Plans", "labels", "Room: Plans")
	labeled(second, "Room: Plans", "labels", "Room: Plans #2")
	epochIs(t, st, 0)

	labeled(second, "Room: Roadmap", "labels again", "Room: Roadmap")
	labelIs(t, st, second, "Room: Roadmap", sessions.TitleUser, true)
	if again, ok, err := (epochs{st}).CurrentEpoch(ctx); err != nil || !ok || again <= epoch {
		t.Fatalf("post-retire epoch = %d (ok=%v, err=%v), want > %d", again, ok, err, epoch)
	}

	if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: first, Hidden: new(false)}); err != nil {
		t.Fatal(err)
	}
	labeled(first, "Room: Plans", "labels", "Room: Plans")
	labelIs(t, st, first, "Room: Plans", sessions.TitleUser, false)
	if _, err := sessions.Label(ctx, st, read(first), strings.Repeat("x", sessions.MaxTitle+1), "labels"); err == nil {
		t.Fatal("Label accepted oversized title")
	}
}
