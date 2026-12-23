package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// sessionIn creates a session in profile with optional title and hidden flag.
func sessionIn(t *testing.T, st *store, profile, title string, hidden bool) string {
	t.Helper()
	made, err := st.Create(t.Context(), &sessionsv1.Session{Profile: profile, Source: "cli", Title: title, Hidden: hidden})
	if err != nil {
		t.Fatal(err)
	}
	return made.GetId()
}

// botSession creates a BotChat session in the default profile.
func botSession(t *testing.T, st *store, hidden bool) string {
	t.Helper()
	return sessionIn(t, st, "default", sessions.BotChat, hidden)
}

// titledIs asserts that Titled resolves title in profile to want (or ErrNotFound when want is empty).
func titledIs(t *testing.T, st *store, profile, title, want string) {
	t.Helper()
	found, err := st.Titled(t.Context(), profile, title)
	switch {
	case want == "" && errors.Is(err, sessions.ErrNotFound):
	case want == "":
		t.Fatalf("Titled(%q, %q) = %q, %v, want ErrNotFound", profile, title, found.GetId(), err)
	case err != nil || found.GetId() != want:
		t.Fatalf("Titled(%q, %q) = %q, %v, want %s", profile, title, found.GetId(), err, want)
	}
}

// changeOf reads one batch of changed session ids from changes, failing if none is ready.
func changeOf(t *testing.T, changes <-chan []string) []string {
	t.Helper()
	select {
	case ids := <-changes:
		return ids
	default:
		t.Fatal("expected change notification")
		return nil
	}
}

// noChange fails if changes has a pending notification.
func noChange(t *testing.T, changes <-chan []string) {
	t.Helper()
	select {
	case ids := <-changes:
		t.Fatalf("unexpected change notification %v", ids)
	default:
	}
}

// conflictOn asserts that err is a TitleConflict for title held by holder.
func conflictOn(t *testing.T, err error, title, holder string) {
	t.Helper()
	conflict, ok := errors.AsType[*sessions.TitleConflict](err)
	if !ok || conflict.Title != title || conflict.Holder != holder || !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("err = %v, want TitleConflict(%q held by %s)", err, title, holder)
	}
}

// invalidSource asserts that err is an invalid_params refusal for title_source.
func invalidSource(t *testing.T, err error) {
	t.Helper()
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "title_source" {
		t.Fatalf("err = %v, want invalid_params for title_source", err)
	}
}

// SetTitle sanitizes input, enforces max length and source precedence, clears on empty string, and rejects unknown sources.
func TestSetTitleSanitizesRanksAndClears(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := sessionFrom(t, st, "cli")
	set := func(title, source, want string) {
		t.Helper()
		if stored, err := st.SetTitle(ctx, id, title, source); err != nil || stored != want {
			t.Fatalf("SetTitle(%q, %q) = %q, %v, want %q", title, source, stored, err, want)
		}
	}
	// Plain titles are preserved while control characters are stripped.
	set("My Project", sessions.TitleUser, "My Project")
	set("hello\x00world", sessions.TitleUser, "helloworld")
	set("\x07\x08test\x1b", sessions.TitleUser, "test")
	// Lone surrogates normalize to U+FFFD replacement characters.
	set("a\xed\xa0\x80b", sessions.TitleUser, "a"+string(rune(0xfffd))+"b")
	set("  my \t proj\x00ect  ", sessions.TitleUser, "my project")
	labelIs(t, st, id, "my project", sessions.TitleUser, false)
	// Zero-width spaces are stripped from titles.
	set(" zero"+string(rune(0x200b))+"width  \x00title ", sessions.TitleUser, "zerowidth title")
	labelIs(t, st, id, "zerowidth title", sessions.TitleUser, false)
	long := strings.Repeat("b", sessions.MaxTitle+1)
	_, refused := sessions.SanitizeTitle(long)
	if _, err := st.SetTitle(ctx, id, long, sessions.TitleUser); err == nil || refused == nil || err.Error() != refused.Error() {
		t.Fatalf("oversized title error = %v, want %v", err, refused)
	}
	labelIs(t, st, id, "zerowidth title", sessions.TitleUser, false)
	set("", sessions.TitleUser, "")
	labelIs(t, st, id, "", "", false)

	set("derived name", sessions.TitleDerived, "derived name")
	set("llm name", sessions.TitleLLM, "llm name")
	set("llm again", sessions.TitleLLM, "")
	set("derived again", sessions.TitleDerived, "")
	labelIs(t, st, id, "llm name", sessions.TitleLLM, false)
	set("user name", sessions.TitleUser, "user name")
	set("llm later", sessions.TitleLLM, "")
	labelIs(t, st, id, "user name", sessions.TitleUser, false)

	for _, source := range []string{"", "robot"} {
		_, err := st.SetTitle(ctx, id, "bad", source)
		invalidSource(t, err)
	}
	labelIs(t, st, id, "user name", sessions.TitleUser, false)

	// Missing stored source defaults to user rank; unknown stored source defaults to derived rank.
	fencedExec(t, st, `UPDATE sessions SET title_source = NULL WHERE id = ?`, id)
	set("llm over none", sessions.TitleLLM, "")
	set("derived over none", sessions.TitleDerived, "")
	labelIs(t, st, id, "user name", "", false)
	fencedExec(t, st, `UPDATE sessions SET title_source = 'robot' WHERE id = ?`, id)
	set("derived over robot", sessions.TitleDerived, "")
	labelIs(t, st, id, "user name", "robot", false)
	set("llm over robot", sessions.TitleLLM, "llm over robot")
	labelIs(t, st, id, "llm over robot", sessions.TitleLLM, false)
	if _, err := st.SetTitle(ctx, "s-none", "Anything", sessions.TitleUser); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("missing session SetTitle error = %v, want ErrNotFound", err)
	}
}

// Titles must be unique within a profile; cross-profile duplicates are allowed and TitleHolder locates exact holders.
func TestSetTitleRefusesAHeldTitleWithinItsProfile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	holder := sessionIn(t, st, "default", "taken", false)
	loser := sessionFrom(t, st, "cli")
	_, err := st.SetTitle(ctx, loser, "taken", sessions.TitleUser)
	conflictOn(t, err, "taken", holder)
	if want := "The session " + holder + " already has the title taken. Pick another title."; err.Error() != want {
		t.Fatalf("conflict error = %q, want %q", err.Error(), want)
	}
	_, err = st.SetTitle(ctx, loser, "taken", sessions.TitleDerived)
	conflictOn(t, err, "taken", holder)
	labelIs(t, st, loser, "", "", false)
	labelIs(t, st, holder, "taken", sessions.TitleUser, false)

	work := sessionIn(t, st, "work", "", false)
	if stored, err := st.SetTitle(ctx, work, "taken", sessions.TitleUser); err != nil || stored != "taken" {
		t.Fatalf("cross-profile SetTitle = %q, %v", stored, err)
	}
	titledIs(t, st, "default", "taken", holder)
	titledIs(t, st, "work", "taken", work)

	for _, c := range []struct{ profile, title, excluding, want string }{
		{"default", "taken", loser, holder},
		{"default", "taken", holder, ""},
		{"work", "taken", holder, work},
		{"default", "  ", loser, ""},
		{"default", "Taken", loser, ""},
		{"default", "nobody holds this", loser, ""},
	} {
		if got, err := st.TitleHolder(ctx, c.profile, c.title, c.excluding); err != nil || got != c.want {
			t.Fatalf("TitleHolder(%q, %q, %s) = %q, %v, want %q", c.profile, c.title, c.excluding, got, err, c.want)
		}
	}
}

// Titled prefers the latest numbered continuation, escapes LIKE wildcards, includes archived titles, and NextTitle increments from max.
func TestTitledPrefersTheNewestNumberedTitle(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	sessionIn(t, st, "default", "proj", false)
	third := sessionIn(t, st, "default", "proj #3", false)
	titledIs(t, st, "default", "proj", third)
	titledIs(t, st, "default", " proj ", third)
	titledIs(t, st, "default", "proj #3", third)
	titledIs(t, st, "default", "nope", "")
	for _, c := range []struct{ base, want string }{{"proj", "proj #4"}, {"proj #3", "proj #4"}, {"unused base", "unused base"}} {
		if got, err := st.NextTitle(ctx, "default", c.base); err != nil || got != c.want {
			t.Fatalf("NextTitle(%q) = %q, %v, want %q", c.base, got, err, c.want)
		}
	}
	literal := sessionIn(t, st, "default", "50% a_b", false)
	sessionIn(t, st, "default", "50x aXb #2", false)
	titledIs(t, st, "default", "50% a_b", literal)

	plain := sessionIn(t, st, "default", "My project", false)
	if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: plain, Archived: new(true)}); err != nil {
		t.Fatal(err)
	}
	titledIs(t, st, "default", "My project", plain)
}

// BotChat matches only exact titles; auto-archived sessions retain it while explicitly archived sessions permanently release it.
func TestBotSessionTitleIsRetiredByADeliberateArchive(t *testing.T) {
	t.Parallel()
	for _, hidden := range []bool{true, false} {
		st, _ := openTestStore(t, t.TempDir())
		ctx := t.Context()
		sessionIn(t, st, "default", sessions.BotChat+" #2", false)
		titledIs(t, st, "default", sessions.BotChat, "")
		old := botSession(t, st, hidden)
		titledIs(t, st, "default", sessions.BotChat, old)

		fencedExec(t, st, `UPDATE sessions SET archived = 1, auto_archived = 1 WHERE id = ?`, old)
		titledIs(t, st, "default", sessions.BotChat, old)
		_, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "bots", Title: sessions.BotChat, Hidden: true})
		conflictOn(t, err, sessions.BotChat, old)

		if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: old, Archived: new(true)}); err != nil {
			t.Fatal(err)
		}
		titledIs(t, st, "default", sessions.BotChat, "")
		fresh := botSession(t, st, true)
		titledIs(t, st, "default", sessions.BotChat, fresh)
		if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: old, Archived: new(false)}); err != nil {
			t.Fatal(err)
		}
		got, err := st.Get(ctx, old)
		if err != nil || got.GetTitle() != "" || got.GetTitleSource() != "" || got.GetArchived() {
			t.Fatalf("unarchived retired BotChat (hidden=%t) = %v, %v, want untitled and unarchived", hidden, got, err)
		}
		titledIs(t, st, "default", sessions.BotChat, fresh)
	}
}

// retireBotChat clears the BotChat title and unhides all segments in the conversation on explicit archive.
func TestRetireBotChatShowsTheConversationAndDropsTheTitle(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	retire := func(id string) []string {
		t.Helper()
		var held []string
		if err := st.write(ctx, func(tx *sql.Tx) error {
			var err error
			held, err = retireBotChat(ctx, tx, id)
			return err
		}); err != nil {
			t.Fatalf("retireBotChat(%s): %v", id, err)
		}
		return held
	}
	first := sessionFrom(t, st, "bots")
	bot := botSession(t, st, true)
	fencedExec(t, st, `UPDATE sessions SET conversation_id = ?, hidden = 1 WHERE id = ?`, bot, first)
	if held := retire(first); !slices.Equal(held, []string{bot}) {
		t.Fatalf("retireBotChat returned %v, want [%s]", held, bot)
	}
	labelIs(t, st, bot, "", "", false)
	labelIs(t, st, first, "", "", false)
	titledIs(t, st, "default", sessions.BotChat, "")
	if held := retire(bot); len(held) != 0 {
		t.Fatalf("second retireBotChat returned %v, want empty", held)
	}

	plain := sessionFrom(t, st, "cli")
	fencedExec(t, st, `UPDATE sessions SET hidden = 1 WHERE id = ?`, plain)
	if held := retire(plain); len(held) != 0 {
		t.Fatalf("retireBotChat on non-BotChat returned %v", held)
	}
	labelIs(t, st, plain, "", "", true)
	shown := botSession(t, st, false)
	if held := retire(shown); !slices.Equal(held, []string{shown}) {
		t.Fatalf("retireBotChat on shown BotChat returned %v, want [%s]", held, shown)
	}
	labelIs(t, st, shown, "", "", false)
	if held := retire("s-none"); len(held) != 0 {
		t.Fatalf("retireBotChat on missing session returned %v", held)
	}
}

// Compression continuations inherit titles from ancestors (keeping ancestor source), and empty ended visible ghosts yield their titles
// unless owned by another live process.
func TestSetTitleFreesACompressionAncestorAndAGhostOnly(t *testing.T) {
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	ctx := t.Context()
	root, mid, tip, branch := sessionFrom(t, st, "cli"), sessionFrom(t, st, "cli"), sessionFrom(t, st, "cli"), sessionFrom(t, st, "cli")
	// Compressed sessions have messages, so only the ancestor chain rule applies.
	fencedExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ?, message_count = 1 WHERE id IN (?, ?)`, sessions.EndCompression, root, mid)
	fencedExec(t, st, `UPDATE sessions SET relation = ?, parent_session_id = ?, conversation_id = ? WHERE id = ?`, sessions.RelationContinuation,
		root, root, mid)
	fencedExec(t, st, `UPDATE sessions SET relation = ?, parent_session_id = ?, conversation_id = ? WHERE id = ?`, sessions.RelationContinuation,
		mid, root, tip)
	fencedExec(t, st, `UPDATE sessions SET relation = ?, parent_session_id = ? WHERE id = ?`, sessions.RelationBranch, mid, branch)
	if _, err := st.SetTitle(ctx, root, "Roadmap", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	if stored, err := st.SetTitle(ctx, tip, "Roadmap", sessions.TitleLLM); err != nil || stored != "Roadmap" {
		t.Fatalf("continuation SetTitle = %q, %v", stored, err)
	}
	// Ancestor relinquishes its title while retaining its title_source.
	labelIs(t, st, root, "", sessions.TitleUser, false)
	labelIs(t, st, tip, "Roadmap", sessions.TitleLLM, false)
	_, err := st.SetTitle(ctx, root, "Roadmap", sessions.TitleUser)
	conflictOn(t, err, "Roadmap", tip)
	if _, err := st.SetTitle(ctx, mid, "Spike", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	_, err = st.SetTitle(ctx, branch, "Spike", sessions.TitleUser)
	conflictOn(t, err, "Spike", mid)
	// Empty compressed ancestor uses the ancestor rule first and preserves its source.
	bare, next := sessionFrom(t, st, "cli"), sessionFrom(t, st, "cli")
	fencedExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, bare)
	fencedExec(t, st, `UPDATE sessions SET relation = ?, parent_session_id = ?, conversation_id = ? WHERE id = ?`, sessions.RelationContinuation,
		bare, bare, next)
	if _, err := st.SetTitle(ctx, bare, "Empty start", sessions.TitleDerived); err != nil {
		t.Fatal(err)
	}
	if stored, err := st.SetTitle(ctx, next, "Empty start", sessions.TitleUser); err != nil || stored != "Empty start" {
		t.Fatalf("continuation over empty ancestor SetTitle = %q, %v", stored, err)
	}
	labelIs(t, st, bare, "", sessions.TitleDerived, false)

	ghost := sessionIn(t, st, "default", "Draft", false)
	if err := st.End(ctx, ghost, sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	taker := sessionFrom(t, st, "cli")
	changes, stop := st.Subscribe()
	if stored, err := st.SetTitle(ctx, taker, "Draft", sessions.TitleUser); err != nil || stored != "Draft" {
		t.Fatalf("SetTitle reclaiming ghost title = %q, %v", stored, err)
	}
	if ids := changeOf(t, changes); !slices.Equal(ids, []string{taker, ghost}) {
		t.Fatalf("change notifications = %v, want [%s, %s]", ids, taker, ghost)
	}
	stop()
	labelIs(t, st, ghost, "", "", false)
	// Reclaimed title resolves to taker while the ghost can still receive its first message.
	titledIs(t, st, "default", "Draft", taker)
	if err := st.Own(ctx, ghost); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(ctx, ghost, plainMessage(sessionsv1.Role_ROLE_USER, "late first message")); err != nil {
		t.Fatalf("Append to ghost after title reclamation failed: %v", err)
	}
	if got, err := st.Get(ctx, ghost); err != nil || got.GetMessages() != 1 {
		t.Fatalf("ghost after Append = %v, %v, want 1 message", got, err)
	}

	// Ended session with messages retains its title.
	used := sessionIn(t, st, "default", "Kept used", false)
	if err := st.Own(ctx, used); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(ctx, used, plainMessage(sessionsv1.Role_ROLE_USER, "m0")); err != nil {
		t.Fatal(err)
	}
	if err := st.End(ctx, used, sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	_, err = st.SetTitle(ctx, taker, "Kept used", sessions.TitleUser)
	conflictOn(t, err, "Kept used", used)

	for i, keep := range []string{`hidden = 1`, `archived = 1`, `ended_at = NULL`, `message_count = 1`} {
		title := "Kept " + string(rune('a'+i))
		kept := sessionIn(t, st, "default", title, false)
		if err := st.End(ctx, kept, sessions.EndNewSession); err != nil {
			t.Fatal(err)
		}
		fencedExec(t, st, `UPDATE sessions SET `+keep+` WHERE id = ?`, kept)
		_, err := st.SetTitle(ctx, taker, title, sessions.TitleUser)
		conflictOn(t, err, title, kept)
	}
	labelIs(t, st, taker, "Draft", sessions.TitleUser, false)

	elsewhere, _ := openTestStore(t, dir)
	theirs := sessionIn(t, elsewhere, "default", "Theirs", false)
	if err := elsewhere.End(ctx, theirs, sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	if _, refused := errors.AsType[*sessions.Elsewhere](func() error {
		_, err := st.SetTitle(ctx, taker, "Theirs", sessions.TitleUser)
		return err
	}()); !refused {
		t.Fatal("reclaimed title from ghost owned by another live process")
	}
	labelIs(t, st, theirs, "Theirs", sessions.TitleUser, false)
	labelIs(t, st, taker, "Draft", sessions.TitleUser, false)
}

// Hidden BotChat sessions refuse user renames with BotChatLocked and ignore automatic titles; visible sessions with that title rename
// normally.
func TestSetTitleKeepsTheBotSessionTitle(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	bot := botSession(t, st, true)
	_, err := st.SetTitle(ctx, bot, "Renamed", sessions.TitleUser)
	locked, ok := errors.AsType[*sessions.BotChatLocked](err)
	if !ok || locked.Session != bot || !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("renaming hidden BotChat = %v, want BotChatLocked", err)
	}
	if want := "This is a bot's Bot Session, which the bot finds by its name, so it can't be renamed. Make a new bot to start fresh."; err.Error() != want {
		t.Fatalf("BotChatLocked error = %q, want %q", err.Error(), want)
	}
	if stored, err := st.SetTitle(ctx, bot, "Model title", sessions.TitleLLM); err != nil || stored != "" {
		t.Fatalf("LLM SetTitle on BotChat = %q, %v, want empty", stored, err)
	}
	if stored, err := st.SetTitle(ctx, bot, sessions.BotChat, sessions.TitleUser); err != nil || stored != sessions.BotChat {
		t.Fatalf("same-title SetTitle on BotChat = %q, %v", stored, err)
	}
	labelIs(t, st, bot, sessions.BotChat, sessions.TitleUser, true)
	fencedExec(t, st, `UPDATE sessions SET hidden = 0 WHERE id = ?`, bot)
	if stored, err := st.SetTitle(ctx, bot, "Renamed", sessions.TitleUser); err != nil || stored != "Renamed" {
		t.Fatalf("visible BotChat rename = %q, %v", stored, err)
	}
}

// Pinning a hidden BotChat session keeps it hidden, while pinning other hidden sessions unhides them.
func TestPinningLeavesTheBotSessionHidden(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	bot := botSession(t, st, true)
	plain := sessionIn(t, st, "default", "Plain", true)
	for _, id := range []string{bot, plain} {
		if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: id, Pinned: new(true)}); err != nil {
			t.Fatal(err)
		}
	}
	labelIs(t, st, bot, sessions.BotChat, sessions.TitleUser, true)
	labelIs(t, st, plain, "Plain", sessions.TitleUser, false)
	if _, err := st.SetTitle(ctx, bot, "Renamed", sessions.TitleUser); !errors.As(err, new(*sessions.BotChatLocked)) {
		t.Fatalf("renaming pinned BotChat = %v, want BotChatLocked", err)
	}
}

// SetTitleSource updates title_source without modifying title, skips no-op notifications, validates source before querying, and enforces
// ownership on titled sessions.
func TestSetTitleSourceRewritesTheSourceOnly(t *testing.T) {
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	ctx := t.Context()
	id := sessionFrom(t, st, "cli")
	if _, err := st.SetTitle(ctx, id, "auto", sessions.TitleDerived); err != nil {
		t.Fatal(err)
	}
	changes, stop := st.Subscribe()
	defer stop()
	if held, err := st.SetTitleSource(ctx, id, sessions.TitleUser); err != nil || !held {
		t.Fatalf("SetTitleSource = %t, %v", held, err)
	}
	labelIs(t, st, id, "auto", sessions.TitleUser, false)
	if ids := changeOf(t, changes); !slices.Equal(ids, []string{id}) {
		t.Fatalf("change notifications = %v, want [%s]", ids, id)
	}
	if held, err := st.SetTitleSource(ctx, id, sessions.TitleUser); err != nil || !held {
		t.Fatalf("idempotent SetTitleSource = %t, %v", held, err)
	}
	noChange(t, changes)
	_, err := st.SetTitleSource(ctx, id, "robot")
	invalidSource(t, err)
	_, err = st.SetTitleSource(ctx, "s-none", "")
	invalidSource(t, err)
	noChange(t, changes)
	labelIs(t, st, id, "auto", sessions.TitleUser, false)
	untitled := sessionFrom(t, st, "cli")
	for _, missing := range []string{untitled, "s-none"} {
		if held, err := st.SetTitleSource(ctx, missing, sessions.TitleUser); err != nil || held {
			t.Fatalf("SetTitleSource(%s) = %t, %v, want false", missing, held, err)
		}
	}
	labelIs(t, st, untitled, "", "", false)

	elsewhere, _ := openTestStore(t, dir)
	theirs := sessionIn(t, elsewhere, "default", "Theirs", false)
	if _, refused := errors.AsType[*sessions.Elsewhere](func() error {
		_, err := st.SetTitleSource(ctx, theirs, sessions.TitleLLM)
		return err
	}()); !refused {
		t.Fatal("SetTitleSource modified session owned by another live process")
	}
	labelIs(t, st, theirs, "Theirs", sessions.TitleUser, false)
	bare := sessionIn(t, elsewhere, "default", "", false)
	if held, err := st.SetTitleSource(ctx, bare, sessions.TitleUser); err != nil || held {
		t.Fatalf("SetTitleSource on untitled foreign session = %t, %v, want false", held, err)
	}
	labelIs(t, st, bare, "", "", false)
}

// RetitleBotChat renames a BotChat session, unhides its conversation, checks title uniqueness and length, and enforces ownership.
func TestRetitleBotChatMovesTheBotTitleOff(t *testing.T) {
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	ctx := t.Context()
	bot := botSession(t, st, true)
	member := sessionFrom(t, st, "bots")
	fencedExec(t, st, `UPDATE sessions SET conversation_id = ?, hidden = 1 WHERE id = ?`, bot, member)
	name := sessions.BotChat + " (api " + bot + ")"
	changes, stop := st.Subscribe()
	if moved, err := st.RetitleBotChat(ctx, bot, name); err != nil || !moved {
		t.Fatalf("RetitleBotChat: %t, %v", moved, err)
	}
	if ids := changeOf(t, changes); !slices.Equal(ids, []string{bot, member}) {
		t.Fatalf("change notifications = %v, want [%s, %s]", ids, bot, member)
	}
	stop()
	labelIs(t, st, bot, name, sessions.TitleUser, false)
	labelIs(t, st, member, "", "", false)
	titledIs(t, st, "default", sessions.BotChat, "")
	for _, id := range []string{bot, "s-none"} {
		if moved, err := st.RetitleBotChat(ctx, id, "Other"); err != nil || moved {
			t.Fatalf("RetitleBotChat(%s) = %t, %v, want false", id, moved, err)
		}
	}
	labelIs(t, st, bot, name, sessions.TitleUser, false)

	second := botSession(t, st, true)
	taken := sessionIn(t, st, "default", "Taken", false)
	_, err := st.RetitleBotChat(ctx, second, "Taken")
	conflictOn(t, err, "Taken", taken)
	long := strings.Repeat("x", sessions.MaxTitle+1)
	_, refused := sessions.SanitizeTitle(long)
	if _, err := st.RetitleBotChat(ctx, second, long); err == nil || refused == nil || err.Error() != refused.Error() {
		t.Fatalf("oversized RetitleBotChat error = %v, want %v", err, refused)
	}
	labelIs(t, st, second, sessions.BotChat, sessions.TitleUser, true)
	if moved, err := st.RetitleBotChat(ctx, second, "  "); err != nil || !moved {
		t.Fatalf("empty RetitleBotChat = %t, %v", moved, err)
	}
	labelIs(t, st, second, "", "", false)

	elsewhere, _ := openTestStore(t, dir)
	theirs := sessionIn(t, elsewhere, "default", sessions.BotChat, true)
	if _, refused := errors.AsType[*sessions.Elsewhere](func() error {
		_, err := st.RetitleBotChat(ctx, theirs, "Mine now")
		return err
	}()); !refused {
		t.Fatal("RetitleBotChat modified BotChat owned by another live process")
	}
	labelIs(t, st, theirs, sessions.BotChat, sessions.TitleUser, true)
}
