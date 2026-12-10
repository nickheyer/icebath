package sessions

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// sessionFrom creates a session of the profile default with the source and returns its id
func sessionFrom(t *testing.T, st *store, source string) string {
	t.Helper()
	made, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: source})
	if err != nil {
		t.Fatal(err)
	}
	return made.GetId()
}

// labelIs fails the test unless the session has the title, the title source and the hidden mark
func labelIs(t *testing.T, st *store, id, title, source string, hidden bool) {
	t.Helper()
	got, err := st.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetTitle() != title || got.GetTitleSource() != source || got.GetHidden() != hidden {
		t.Fatalf("session %s has the title %q from %q and hidden %t, want %q from %q and hidden %t", id, got.GetTitle(), got.GetTitleSource(),
			got.GetHidden(), title, source, hidden)
	}
}

// A label titles and hides a session under the epoch, as upstream's label_room_session does: a session the store does not have takes
// nothing and gives no error, a title another session holds is refused with a conflict that names that session and changes nothing, and
// a label under an epoch a later begin retired is stale_epoch, also for a session the store does not have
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
		t.Fatalf("a label for a session the store does not have: %v", err)
	}
	if _, err := st.Get(ctx, "s-none"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("a label for a session the store did not have left one: %v", err)
	}
	err := st.LabelHidden(ctx, epoch, other, "Group: r1")
	conflict, taken := errors.AsType[*sessions.TitleConflict](err)
	if !taken || conflict.Holder != room || conflict.Title != "Group: r1" || !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("a label with the title of another session: got %v, want a title conflict that names %s", err, room)
	}
	labelIs(t, st, other, "", "", false)
	begunEpoch(t, st, "instance-contract")
	staleEpoch(t, st.LabelHidden(ctx, epoch, other, "Group: r2"), "a label under a retired epoch")
	staleEpoch(t, st.LabelHidden(ctx, epoch, "s-none", "Group: r2"), "a label under a retired epoch for a session the store does not have")
	labelIs(t, st, other, "", "", false)
}

// A label is kept the way every title is: sanitized, refused when it is too long, and as a user title, so an automatic title never
// replaces it, while an empty label clears the title. It hides every session of the conversation, leaves a bot's Bot Session as it is,
// refuses an id that is not an identity text and a session another live process runs, and tells the watchers of the sessions it changed
// and of nothing when the label was there already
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
		t.Fatalf("a model title over a label: stored %q, %v, want nothing stored", stored, err)
	}
	labelIs(t, st, continued, "Room: alpha", sessions.TitleUser, true)

	long := strings.Repeat("x", sessions.MaxTitle+1)
	_, refused := sessions.SanitizeTitle(long)
	if err := st.LabelHidden(ctx, epoch, continued, long); err == nil || refused == nil || err.Error() != refused.Error() {
		t.Fatalf("a label longer than a title holds: got %v, want %v", err, refused)
	}
	for _, bad := range []string{"", "\xff"} {
		refusal, ok := fault.Refused(st.LabelHidden(ctx, epoch, bad, "Room: beta"))
		if !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "session_id" {
			t.Fatalf("a label for the id %q: got %v, want invalid_params for session_id", bad, refusal)
		}
	}
	labelIs(t, st, continued, "Room: alpha", sessions.TitleUser, true)
	if err := st.LabelHidden(ctx, epoch, continued, " "); err != nil {
		t.Fatalf("an empty label: %v", err)
	}
	labelIs(t, st, continued, "", "", true)

	bot, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "bot", Title: sessions.BotChat, Hidden: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, locked := errors.AsType[*sessions.BotChatLocked](st.LabelHidden(ctx, epoch, bot.GetId(), "Room: gamma")); !locked {
		t.Fatal("a label replaced the title of a bot's Bot Session")
	}
	if err := st.LabelHidden(ctx, epoch, bot.GetId(), sessions.BotChat); err != nil {
		t.Fatalf("the Bot Session title on the Bot Session: %v", err)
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
			t.Fatalf("the watchers were told of %v, want %s", ids, plain)
		}
	default:
		t.Fatal("the watchers were not told of a label")
	}
	if err := st.LabelHidden(ctx, epoch, plain, "Room: delta"); err != nil {
		t.Fatalf("the same label again: %v", err)
	}
	select {
	case ids := <-changes:
		t.Fatalf("the watchers were told of %v for a label that was there already", ids)
	default:
	}
	stop()

	elsewhere, _ := openTestStore(t, dir)
	theirs := sessionFrom(t, elsewhere, "room")
	if err := elsewhere.Own(ctx, theirs); err != nil {
		t.Fatal(err)
	}
	if _, refused := errors.AsType[*sessions.Elsewhere](st.LabelHidden(ctx, epoch, theirs, "Room: epsilon")); !refused {
		t.Fatal("a label was written to a session another live process runs")
	}
	labelIs(t, elsewhere, theirs, "", "", false)
}

// Label begins an epoch when the process holds none and labels under it. It leaves a session that carries the title or a numbered form
// of it as it is, without a write, so a session a person brought back into the lists stays there. A title another session holds takes
// the next free number, a new title is given under a new epoch once the old one was retired, and a title too long for a session is refused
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
		t.Fatalf("Label began no epoch: %v", err)
	}
	if instance := fencedText(t, st, `SELECT instance FROM runtime_epochs WHERE epoch = ?`, int64(epoch)); instance != "labels" {
		t.Fatalf("the epoch Label began is named %q, want labels", instance)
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
		t.Fatalf("the label after the retire ran under epoch %d, %v, %v, want a new epoch above %d", again, ok, err, epoch)
	}

	if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: first, Hidden: new(false)}); err != nil {
		t.Fatal(err)
	}
	labeled(first, "Room: Plans", "labels", "Room: Plans")
	labelIs(t, st, first, "Room: Plans", sessions.TitleUser, false)
	if _, err := sessions.Label(ctx, st, read(first), strings.Repeat("x", sessions.MaxTitle+1), "labels"); err == nil {
		t.Fatal("Label gave a title longer than a session holds")
	}
}
