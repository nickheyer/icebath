package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// sessionIn creates a session of the profile with the title as a user title, none when the title is empty, and returns its id
func sessionIn(t *testing.T, st *store, profile, title string, hidden bool) string {
	t.Helper()
	made, err := st.Create(t.Context(), &sessionsv1.Session{Profile: profile, Source: "cli", Title: title, Hidden: hidden})
	if err != nil {
		t.Fatal(err)
	}
	return made.GetId()
}

// botSession creates a session of the profile default with the Bot Session title, hidden as a bot's own one is or shown as one a user
// titled, and returns its id
func botSession(t *testing.T, st *store, hidden bool) string {
	t.Helper()
	return sessionIn(t, st, "default", sessions.BotChat, hidden)
}

// titledIs fails the test unless Titled finds the session want for the title in the profile, where an empty want means it finds none
func titledIs(t *testing.T, st *store, profile, title, want string) {
	t.Helper()
	found, err := st.Titled(t.Context(), profile, title)
	switch {
	case want == "" && errors.Is(err, sessions.ErrNotFound):
	case want == "":
		t.Fatalf("Titled(%q, %q) = %q, %v, want none", profile, title, found.GetId(), err)
	case err != nil || found.GetId() != want:
		t.Fatalf("Titled(%q, %q) = %q, %v, want %s", profile, title, found.GetId(), err, want)
	}
}

// changeOf returns the ids the watchers were told of in one change, and fails the test when they were told of none
func changeOf(t *testing.T, changes <-chan []string) []string {
	t.Helper()
	select {
	case ids := <-changes:
		return ids
	default:
		t.Fatal("the watchers were not told of a change")
		return nil
	}
}

// noChange fails the test when the watchers were told of a change
func noChange(t *testing.T, changes <-chan []string) {
	t.Helper()
	select {
	case ids := <-changes:
		t.Fatalf("the watchers were told of %v, want nothing", ids)
	default:
	}
}

// conflictOn fails the test unless err refuses the title with a title conflict that names the holder
func conflictOn(t *testing.T, err error, title, holder string) {
	t.Helper()
	conflict, ok := errors.AsType[*sessions.TitleConflict](err)
	if !ok || conflict.Title != title || conflict.Holder != holder || !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("got %v, want the title %q refused as held by %s", err, title, holder)
	}
}

// invalidSource fails the test unless err refuses a title source as invalid parameters
func invalidSource(t *testing.T, err error) {
	t.Helper()
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "title_source" {
		t.Fatalf("got %v, want invalid_params for title_source", err)
	}
}

// A title is kept the way upstream's set_title keeps it: sanitized, refused with nothing written when it is too long after cleaning, and
// cleared with its source by an empty title. Its source ranks it as upstream's provenance ladder does: a derived title lands on a session
// with no title, a model title replaces it once, a second model title and any automatic title over a user title store nothing, and a user
// title always lands. A stored title without a source ranks as a user title and one with a stored source outside the vocabulary as a
// derived title. A source outside the vocabulary is refused, and a session the store does not have is not found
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
	// The cases of upstream's TestSanitizeTitle: a plain title as it is, and control characters dropped
	set("My Project", sessions.TitleUser, "My Project")
	set("hello\x00world", sessions.TitleUser, "helloworld")
	set("\x07\x08test\x1b", sessions.TitleUser, "test")
	// A lone surrogate, which is no UTF-8, becomes one replacement character, as upstream's _sanitize_surrogates makes it
	set("a\xed\xa0\x80b", sessions.TitleUser, "a"+string(rune(0xfffd))+"b")
	set("  my \t proj\x00ect  ", sessions.TitleUser, "my project")
	labelIs(t, st, id, "my project", sessions.TitleUser, false)
	// A zero width space between the words, which a title drops
	set(" zero"+string(rune(0x200b))+"width  \x00title ", sessions.TitleUser, "zerowidth title")
	labelIs(t, st, id, "zerowidth title", sessions.TitleUser, false)
	long := strings.Repeat("b", sessions.MaxTitle+1)
	_, refused := sessions.SanitizeTitle(long)
	if _, err := st.SetTitle(ctx, id, long, sessions.TitleUser); err == nil || refused == nil || err.Error() != refused.Error() {
		t.Fatalf("a title longer than a session holds: got %v, want %v", err, refused)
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

	// A stored title without a source ranks as a user title, and one whose source is outside the vocabulary as a derived title, as
	// upstream's _title_rank ranks them: no automatic title replaces the first, and only a model title replaces the second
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
		t.Fatalf("a title for a session the store does not have: %v, want not found", err)
	}
}

// A title another session of the profile holds is refused with the conflict upstream raises, whatever its source, and the loser stays
// untitled. Titles are held within one profile, as upstream's are within one scope, so another profile takes the same title, and
// TitleHolder names the session of the profile that holds a title exactly
func TestSetTitleRefusesAHeldTitleWithinItsProfile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	holder := sessionIn(t, st, "default", "taken", false)
	loser := sessionFrom(t, st, "cli")
	_, err := st.SetTitle(ctx, loser, "taken", sessions.TitleUser)
	conflictOn(t, err, "taken", holder)
	if want := "The session " + holder + " already has the title taken. Pick another title."; err.Error() != want {
		t.Fatalf("the conflict reads %q, want %q", err.Error(), want)
	}
	_, err = st.SetTitle(ctx, loser, "taken", sessions.TitleDerived)
	conflictOn(t, err, "taken", holder)
	labelIs(t, st, loser, "", "", false)
	labelIs(t, st, holder, "taken", sessions.TitleUser, false)

	work := sessionIn(t, st, "work", "", false)
	if stored, err := st.SetTitle(ctx, work, "taken", sessions.TitleUser); err != nil || stored != "taken" {
		t.Fatalf("the title in another profile: %q, %v", stored, err)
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

// Titled prefers the newest numbered continuation of a title over the exact one, matches the title literally even where it holds the
// wildcards of a LIKE pattern, and finds nothing for a title nobody holds. An archived title other than the Bot Session title still
// resolves. NextTitle counts the unnumbered title as the first and numbers past the highest, as upstream's next_title_in_lineage does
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

// The Bot Session title resolves exactly and never to a numbered session. One the idle sweep archived still holds it, so a new Bot Session
// can't take it. One archived on purpose is retired, hidden or shown alike, as upstream's bot_chat_title_released says: the lookup skips
// it, a new Bot Session takes the title from it, and taking its archive off never gives the title back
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
			t.Fatalf("the retired Bot Session (hidden %t) after its archive came off: %v, %v, want it untitled and not archived", hidden, got, err)
		}
		titledIs(t, st, "default", sessions.BotChat, fresh)
	}
}

// retireBotChat, which a deliberate archive runs, retires the Bot Session title over the whole conversation from any session of it: every
// session of the conversation is shown and the one holding the title loses it and its source, as upstream's
// _retire_canonical_bot_chat_in_transaction does. Once retired there is nothing left to retire, a conversation without the title keeps
// its hidden mark, and a shown session titled like a Bot Session retires the same way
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
		t.Fatalf("retireBotChat took the title from %v, want %s", held, bot)
	}
	labelIs(t, st, bot, "", "", false)
	labelIs(t, st, first, "", "", false)
	titledIs(t, st, "default", sessions.BotChat, "")
	if held := retire(bot); len(held) != 0 {
		t.Fatalf("retireBotChat took the title again from %v", held)
	}

	plain := sessionFrom(t, st, "cli")
	fencedExec(t, st, `UPDATE sessions SET hidden = 1 WHERE id = ?`, plain)
	if held := retire(plain); len(held) != 0 {
		t.Fatalf("retireBotChat took a title from %v in a conversation without the Bot Session title", held)
	}
	labelIs(t, st, plain, "", "", true)
	shown := botSession(t, st, false)
	if held := retire(shown); !slices.Equal(held, []string{shown}) {
		t.Fatalf("retireBotChat took the title from %v, want %s", held, shown)
	}
	labelIs(t, st, shown, "", "", false)
	if held := retire("s-none"); len(held) != 0 {
		t.Fatalf("retireBotChat took a title from %v for a session the store does not have", held)
	}
}

// A title passes down a compression chain: the session that continues an ancestor, any number of steps down, takes the title from it and
// the ancestor keeps the source, an empty ancestor among them, while an ancestor never takes it from a later part, and a branch of a
// compressed session continues nothing. A ghost, a shown session that ended with no message and no archive, gives its title up with its
// source, the watchers hear of both sessions, the title then resolves to the session that took it and the ghost still takes its first
// message, while a hidden, archived, live or used session keeps it, and so does a ghost another live process runs
func TestSetTitleFreesACompressionAncestorAndAGhostOnly(t *testing.T) {
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	ctx := t.Context()
	root, mid, tip, branch := sessionFrom(t, st, "cli"), sessionFrom(t, st, "cli"), sessionFrom(t, st, "cli"), sessionFrom(t, st, "cli")
	// A compressed session held messages, so no ghost rule frees its title and the chain alone decides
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
		t.Fatalf("the continuation's title over its ancestor's: %q, %v", stored, err)
	}
	// The ancestor gives the title up and keeps the source it had, as upstream's _resolve_title_conflict leaves it
	labelIs(t, st, root, "", sessions.TitleUser, false)
	labelIs(t, st, tip, "Roadmap", sessions.TitleLLM, false)
	_, err := st.SetTitle(ctx, root, "Roadmap", sessions.TitleUser)
	conflictOn(t, err, "Roadmap", tip)
	if _, err := st.SetTitle(ctx, mid, "Spike", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	_, err = st.SetTitle(ctx, branch, "Spike", sessions.TitleUser)
	conflictOn(t, err, "Spike", mid)
	// An ancestor that is a ghost as well, ended with no message, is freed as an ancestor, the rule asked first, so it keeps its source
	bare, next := sessionFrom(t, st, "cli"), sessionFrom(t, st, "cli")
	fencedExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, bare)
	fencedExec(t, st, `UPDATE sessions SET relation = ?, parent_session_id = ?, conversation_id = ? WHERE id = ?`, sessions.RelationContinuation,
		bare, bare, next)
	if _, err := st.SetTitle(ctx, bare, "Empty start", sessions.TitleDerived); err != nil {
		t.Fatal(err)
	}
	if stored, err := st.SetTitle(ctx, next, "Empty start", sessions.TitleUser); err != nil || stored != "Empty start" {
		t.Fatalf("the continuation's title over an empty ancestor's: %q, %v", stored, err)
	}
	labelIs(t, st, bare, "", sessions.TitleDerived, false)

	ghost := sessionIn(t, st, "default", "Draft", false)
	if err := st.End(ctx, ghost, sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	taker := sessionFrom(t, st, "cli")
	changes, stop := st.Subscribe()
	if stored, err := st.SetTitle(ctx, taker, "Draft", sessions.TitleUser); err != nil || stored != "Draft" {
		t.Fatalf("a title a ghost holds: %q, %v", stored, err)
	}
	if ids := changeOf(t, changes); !slices.Equal(ids, []string{taker, ghost}) {
		t.Fatalf("the watchers were told of %v, want %s and %s", ids, taker, ghost)
	}
	stop()
	labelIs(t, st, ghost, "", "", false)
	// The title resolves to the session that took it, and the ghost still takes its first message, as in upstream's case
	titledIs(t, st, "default", "Draft", taker)
	if err := st.Own(ctx, ghost); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(ctx, ghost, plainMessage(sessionsv1.Role_ROLE_USER, "late first message")); err != nil {
		t.Fatalf("the first message of the ghost that gave its title up: %v", err)
	}
	if got, err := st.Get(ctx, ghost); err != nil || got.GetMessages() != 1 {
		t.Fatalf("the ghost after its first message: %v, %v, want one message", got, err)
	}

	// A session that holds a message keeps its title once ended, as upstream's real conversation does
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
		t.Fatal("a title was taken from a ghost another live process runs")
	}
	labelIs(t, st, theirs, "Theirs", sessions.TitleUser, false)
	labelIs(t, st, taker, "Draft", sessions.TitleUser, false)
}

// The title of a bot's hidden Bot Session never changes: a user title is refused with the sentence upstream's CanonicalTitleLocked
// carries in Icebath words, an automatic title stores nothing, and the Bot Session title itself lands. A shown session with that title is
// renamed as any other session is
func TestSetTitleKeepsTheBotSessionTitle(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	bot := botSession(t, st, true)
	_, err := st.SetTitle(ctx, bot, "Renamed", sessions.TitleUser)
	locked, ok := errors.AsType[*sessions.BotChatLocked](err)
	if !ok || locked.Session != bot || !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("a user title for the Bot Session: got %v, want it refused as locked", err)
	}
	if want := "This is a bot's Bot Session, which the bot finds by its name, so it can't be renamed. Make a new bot to start fresh."; err.Error() != want {
		t.Fatalf("the refusal reads %q, want %q", err.Error(), want)
	}
	if stored, err := st.SetTitle(ctx, bot, "Model title", sessions.TitleLLM); err != nil || stored != "" {
		t.Fatalf("a model title for the Bot Session: %q, %v, want nothing stored", stored, err)
	}
	if stored, err := st.SetTitle(ctx, bot, sessions.BotChat, sessions.TitleUser); err != nil || stored != sessions.BotChat {
		t.Fatalf("the Bot Session title for the Bot Session: %q, %v", stored, err)
	}
	labelIs(t, st, bot, sessions.BotChat, sessions.TitleUser, true)
	fencedExec(t, st, `UPDATE sessions SET hidden = 0 WHERE id = ?`, bot)
	if stored, err := st.SetTitle(ctx, bot, "Renamed", sessions.TitleUser); err != nil || stored != "Renamed" {
		t.Fatalf("a shown session with the Bot Session title renamed: %q, %v", stored, err)
	}
}

// Pinning a bot's hidden Bot Session leaves it hidden, so it stays out of the lists and its title keeps its guard, while pinning any other
// hidden session shows it again (upstream test_pinning_the_canonical_bot_chat_leaves_it_hidden and
// test_pinning_a_hidden_session_makes_it_listable)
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
		t.Fatalf("a user title for the pinned Bot Session: %v, want it refused as locked", err)
	}
}

// SetTitleSource rewrites who set a title and leaves the title as it is, as upstream's set_title_source does. It reports false for a session
// with no title and one the store does not have, refuses a source outside the vocabulary before it reads anything, and writes nothing and
// tells nobody when the title has the source already. A titled session another live process runs is refused with nothing written, while
// an untitled one reports false before its owner is checked, the order of the body it shares with session.title_source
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
		t.Fatalf("SetTitleSource on a titled session: %t, %v", held, err)
	}
	labelIs(t, st, id, "auto", sessions.TitleUser, false)
	if ids := changeOf(t, changes); !slices.Equal(ids, []string{id}) {
		t.Fatalf("the watchers were told of %v, want %s", ids, id)
	}
	if held, err := st.SetTitleSource(ctx, id, sessions.TitleUser); err != nil || !held {
		t.Fatalf("SetTitleSource with the source the title has: %t, %v", held, err)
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
			t.Fatalf("SetTitleSource on %s: %t, %v, want false", missing, held, err)
		}
	}
	labelIs(t, st, untitled, "", "", false)

	elsewhere, _ := openTestStore(t, dir)
	theirs := sessionIn(t, elsewhere, "default", "Theirs", false)
	if _, refused := errors.AsType[*sessions.Elsewhere](func() error {
		_, err := st.SetTitleSource(ctx, theirs, sessions.TitleLLM)
		return err
	}()); !refused {
		t.Fatal("the source of a title another live process runs was rewritten")
	}
	labelIs(t, st, theirs, "Theirs", sessions.TitleUser, false)
	bare := sessionIn(t, elsewhere, "default", "", false)
	if held, err := st.SetTitleSource(ctx, bare, sessions.TitleUser); err != nil || held {
		t.Fatalf("SetTitleSource on an untitled session another live process runs: %t, %v, want false", held, err)
	}
	labelIs(t, st, bare, "", "", false)
}

// RetitleBotChat moves the bot's title off its Bot Session as upstream's retitle_canonical_bot_chat does: the session takes the title as a
// user title and its whole conversation is shown, in one write the watchers hear of. It reports false once the title is no longer the Bot
// Session title and for a session the store does not have, refuses a title another session of the profile holds and a title too long for
// a session with nothing written, clears the title for an empty one, and refuses a Bot Session another live process runs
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
		t.Fatalf("the watchers were told of %v, want %s and %s", ids, bot, member)
	}
	stop()
	labelIs(t, st, bot, name, sessions.TitleUser, false)
	labelIs(t, st, member, "", "", false)
	titledIs(t, st, "default", sessions.BotChat, "")
	for _, id := range []string{bot, "s-none"} {
		if moved, err := st.RetitleBotChat(ctx, id, "Other"); err != nil || moved {
			t.Fatalf("RetitleBotChat on %s: %t, %v, want false", id, moved, err)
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
		t.Fatalf("a title longer than a session holds: got %v, want %v", err, refused)
	}
	labelIs(t, st, second, sessions.BotChat, sessions.TitleUser, true)
	if moved, err := st.RetitleBotChat(ctx, second, "  "); err != nil || !moved {
		t.Fatalf("RetitleBotChat with an empty title: %t, %v", moved, err)
	}
	labelIs(t, st, second, "", "", false)

	elsewhere, _ := openTestStore(t, dir)
	theirs := sessionIn(t, elsewhere, "default", sessions.BotChat, true)
	if _, refused := errors.AsType[*sessions.Elsewhere](func() error {
		_, err := st.RetitleBotChat(ctx, theirs, "Mine now")
		return err
	}()); !refused {
		t.Fatal("a Bot Session another live process runs was retitled")
	}
	labelIs(t, st, theirs, sessions.BotChat, sessions.TitleUser, true)
}
