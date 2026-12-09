package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// viewStore returns an agent over a SQLite store in a temporary folder, the store, its settings, and a session of the profile default
// that this process runs
func viewStore(t *testing.T) (*Agent, sessions.Store, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsCommand})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	host.Running(self)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.Create(t.Context(), &sessionsv1.Session{Directory: dir, Profile: "default", Source: "testapp"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Own(t.Context(), session.GetId()); err != nil {
		t.Fatal(err)
	}
	return &Agent{ctx: t.Context(), config: cfg, sessions: &host.Registry}, store, cfg, session.GetId()
}

// viewMessages returns count messages with the texts prefix-from and on, a user message at each even number and an agent reply at each
// odd one
func viewMessages(prefix string, from, count int) []*sessionsv1.Message {
	out := make([]*sessionsv1.Message, count)
	for i := range out {
		role := sessionsv1.Role_ROLE_USER
		if (from+i)%2 == 1 {
			role = sessionsv1.Role_ROLE_ASSISTANT
		}
		out[i] = &sessionsv1.Message{Role: role, Text: fmt.Sprintf("%s-%d", prefix, from+i)}
	}
	return out
}

// viewedTexts returns the texts of the messages in their order
func viewedTexts(messages []*sessionsv1.Message) []string {
	out := make([]string, len(messages))
	for i, m := range messages {
		out[i] = m.GetText()
	}
	return out
}

// viewAppend stores the messages at the end of the session and fails the test on an error
func viewAppend(t *testing.T, store sessions.Store, id string, messages ...*sessionsv1.Message) {
	t.Helper()
	if err := store.Append(t.Context(), id, messages...); err != nil {
		t.Fatal(err)
	}
}

// viewPeek looks at the session from the cursor and fails the test on an error
func viewPeek(t *testing.T, a *Agent, store sessions.Store, id string, at *viewCursor) viewLook {
	t.Helper()
	seen, err := a.peek(t.Context(), store, id, at)
	if err != nil {
		t.Fatal(err)
	}
	return seen
}

// The first look at a viewed session reads every message it shows and leaves a proved cursor at its newest message. A look from that
// cursor reads nothing while nothing changed, then only the messages appended since, over as many keyset pages as they fill, and the
// notices stored since come with the look that follows them. A session the store does not have fails the look as not found
func TestPeekReadsOnlyWhatWasAppended(t *testing.T) {
	a, store, _, id := viewStore(t)
	first := viewMessages("first", 0, 3)
	viewAppend(t, store, id, first...)
	seen := viewPeek(t, a, store, id, nil)
	if !seen.reset || !slices.Equal(viewedTexts(seen.messages), []string{"first-0", "first-1", "first-2"}) {
		t.Fatalf("the first look read %q, reset %v", viewedTexts(seen.messages), seen.reset)
	}
	if c := seen.cursor; !c.proven || c.whole || c.session != id || c.through != first[2].GetId() || c.edge == nil ||
		c.edge.Position != first[2].GetId() {
		t.Fatalf("the first look left the cursor %+v", *c)
	}

	still := viewPeek(t, a, store, id, seen.cursor)
	if still.reset || len(still.messages) != 0 || still.cursor.through != seen.cursor.through || still.cursor.state != seen.cursor.state ||
		*still.cursor.edge != *seen.cursor.edge {
		t.Fatalf("a look with nothing changed read %q, reset %v, cursor %+v", viewedTexts(still.messages), still.reset, *still.cursor)
	}

	more := viewMessages("first", 3, 2)
	viewAppend(t, store, id, more...)
	added := viewPeek(t, a, store, id, still.cursor)
	if added.reset || !slices.Equal(viewedTexts(added.messages), []string{"first-3", "first-4"}) {
		t.Fatalf("a look after two appends read %q, reset %v", viewedTexts(added.messages), added.reset)
	}
	if c := added.cursor; !c.proven || c.through != more[1].GetId() || c.edge == nil || c.edge.Position != more[1].GetId() {
		t.Fatalf("a look after two appends left the cursor %+v", *c)
	}

	// More messages than one page holds come over several pages, each once and in order
	burst := viewMessages("burst", 0, viewPage+5)
	viewAppend(t, store, id, burst...)
	paged := viewPeek(t, a, store, id, added.cursor)
	if paged.reset || !slices.Equal(viewedTexts(paged.messages), viewedTexts(burst)) {
		t.Fatalf("a look after %d appends read %d messages, reset %v", len(burst), len(paged.messages), paged.reset)
	}
	if paged.cursor.through != burst[len(burst)-1].GetId() {
		t.Fatalf("a look after a burst stands at row %d, want %d", paged.cursor.through, burst[len(burst)-1].GetId())
	}

	if err := store.Note(t.Context(), id, burst[len(burst)-1].GetId(), "a notice"); err != nil {
		t.Fatal(err)
	}
	noticed := viewPeek(t, a, store, id, paged.cursor)
	if noticed.reset || len(noticed.messages) != 0 || len(noticed.notes) != 1 || noticed.notes[0].Text != "a notice" ||
		noticed.notes[0].After != burst[len(burst)-1].GetId() {
		t.Fatalf("a look after a notice read %q, reset %v, notices %+v", viewedTexts(noticed.messages), noticed.reset, noticed.notes)
	}

	if _, err := a.peek(t.Context(), store, "no-such-session", nil); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("a look at a session the store does not have failed with %v", err)
	}
}

// Any change besides an append reads every message again: a reaction to a message shown before, with the reaction on it, and a rewind,
// without the messages it took back. A cursor that no look proved reads every message again too, while nothing changed, and the look
// leaves a proved cursor
func TestPeekReadsEverythingAgainAfterAnyOtherChange(t *testing.T) {
	a, store, _, id := viewStore(t)
	said := viewMessages("said", 0, 4)
	viewAppend(t, store, id, said...)
	seen := viewPeek(t, a, store, id, nil)
	all := []string{"said-0", "said-1", "said-2", "said-3"}

	if _, ok, err := store.React(t.Context(), id, said[1].GetId(), ":+1:", "user"); err != nil || !ok {
		t.Fatalf("the reaction was stored %v, %v", ok, err)
	}
	reacted := viewPeek(t, a, store, id, seen.cursor)
	if !reacted.reset || !slices.Equal(viewedTexts(reacted.messages), all) {
		t.Fatalf("a look after a reaction read %q, reset %v", viewedTexts(reacted.messages), reacted.reset)
	}
	if reactions := reacted.messages[1].GetReactions(); len(reactions) != 1 || reactions[0].GetEmoji() != ":+1:" {
		t.Fatalf("the message reacted to reads with the reactions %v", reactions)
	}

	unproven := *reacted.cursor
	unproven.proven = false
	again := viewPeek(t, a, store, id, &unproven)
	if !again.reset || !slices.Equal(viewedTexts(again.messages), all) || !again.cursor.proven {
		t.Fatalf("a look from a cursor no look proved read %q, reset %v, proved %v", viewedTexts(again.messages), again.reset,
			again.cursor.proven)
	}

	if _, err := store.Rewind(t.Context(), id, said[2].GetId()); err != nil {
		t.Fatal(err)
	}
	rewound := viewPeek(t, a, store, id, again.cursor)
	if !rewound.reset || !slices.Equal(viewedTexts(rewound.messages), []string{"said-0", "said-1"}) {
		t.Fatalf("a look after a rewind read %q, reset %v", viewedTexts(rewound.messages), rewound.reset)
	}
	if rewound.cursor.state == again.cursor.state {
		t.Fatalf("the rewind left the cursor state %+v", rewound.cursor.state)
	}
}

// A window is shown the whole compression lineage of a session while its shown messages are within the reopen limit, each message a
// continuation carried once at the place of the message it copies, and an append to the continuation is read alone. Past the limit, a
// first look shows the continuation alone. A window that was shown the whole lineage keeps being shown it when a later look reads every
// message again
func TestPeekShowsTheLineageWithinTheReopenLimit(t *testing.T) {
	a, store, cfg, parent := viewStore(t)
	ctx := t.Context()
	before := viewMessages("before", 0, 4)
	viewAppend(t, store, parent, before...)
	var carried []*sessionsv1.Message
	for _, m := range before[2:] {
		copied := proto.Clone(m).(*sessionsv1.Message)
		copied.Id, copied.Time = 0, nil
		carried = append(carried, copied)
	}
	_, _, revision, err := store.TranscriptMark(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	child, err := store.Continue(ctx, parent, revision, &sessionsv1.Session{}, carried)
	if err != nil {
		t.Fatal(err)
	}
	id := child.GetId()
	viewAppend(t, store, id, viewMessages("after", 4, 1)...)

	seen := viewPeek(t, a, store, id, nil)
	whole := []string{"before-0", "before-1", "before-2", "before-3", "after-4"}
	if !seen.reset || !seen.cursor.whole || !slices.Equal(seen.cursor.lineage, []string{parent, id}) ||
		!slices.Equal(viewedTexts(seen.messages), whole) {
		t.Fatalf("the first look read %q, whole %v over %q", viewedTexts(seen.messages), seen.cursor.whole, seen.cursor.lineage)
	}

	viewAppend(t, store, id, viewMessages("after", 5, 1)...)
	added := viewPeek(t, a, store, id, seen.cursor)
	if added.reset || !slices.Equal(viewedTexts(added.messages), []string{"after-5"}) || !added.cursor.whole {
		t.Fatalf("a look after an append to the continuation read %q, reset %v", viewedTexts(added.messages), added.reset)
	}

	if err := cfg.Set(sessionsconfig.MaxResumeMessages, 3); err != nil {
		t.Fatal(err)
	}
	alone := viewPeek(t, a, store, id, nil)
	tip := []string{"before-2", "before-3", "after-4", "after-5"}
	if !alone.reset || alone.cursor.whole || !slices.Equal(viewedTexts(alone.messages), tip) {
		t.Fatalf("a first look past the reopen limit read %q, whole %v", viewedTexts(alone.messages), alone.cursor.whole)
	}

	if _, ok, err := store.React(ctx, id, before[0].GetId(), ":+1:", "user"); err != nil || !ok {
		t.Fatalf("the reaction to a message of the earlier session was stored %v, %v", ok, err)
	}
	kept := viewPeek(t, a, store, id, added.cursor)
	if !kept.reset || !kept.cursor.whole || !slices.Equal(viewedTexts(kept.messages), append(whole, "after-5")) {
		t.Fatalf("a look of a window shown the whole lineage read %q, whole %v", viewedTexts(kept.messages), kept.cursor.whole)
	}
}

// viewProbe is the store of a test whose views answer as the test sets them: one read transaction each or not, and the first broken of
// them not holding, a view that is one read transaction ending early and one that is not seeing write, when set, land while it reads. It
// counts the views it ran
type viewProbe struct {
	sessions.Store
	pinned bool
	broken int
	write  func()
	views  int
}

func (p *viewProbe) OneRead(ctx context.Context, read func(ctx context.Context) error) (bool, bool, error) {
	p.views++
	consistent, _, err := p.Store.OneRead(ctx, func(ctx context.Context) error {
		if err := read(ctx); err != nil {
			return err
		}
		if p.views <= p.broken && p.write != nil {
			p.write()
		}
		return nil
	})
	return consistent && p.views > p.broken, p.pinned, err
}

// A look whose view is one read transaction sees one state, and one whose view ended early is read again in a view, up to four times,
// after which the look fails with a storage_unavailable refusal and shows nothing (upstream's stored read poll)
func TestPeekReadsAPinnedViewAgainUntilItHolds(t *testing.T) {
	a, store, _, id := viewStore(t)
	viewAppend(t, store, id, viewMessages("said", 0, 2)...)
	probe := &viewProbe{Store: store, pinned: true}
	seen := viewPeek(t, a, probe, id, nil)
	if probe.views != 1 || !seen.reset || !seen.cursor.proven || !slices.Equal(viewedTexts(seen.messages), []string{"said-0", "said-1"}) {
		t.Fatalf("a look in a view that held read %q in %d views, proved %v", viewedTexts(seen.messages), probe.views, seen.cursor.proven)
	}
	probe.views, probe.broken = 0, 3
	again := viewPeek(t, a, probe, id, nil)
	if probe.views != 4 || !again.cursor.proven || !slices.Equal(viewedTexts(again.messages), []string{"said-0", "said-1"}) {
		t.Fatalf("a look whose view ended early three times read %q in %d views, proved %v", viewedTexts(again.messages), probe.views,
			again.cursor.proven)
	}
	probe.views, probe.broken = 0, viewReads
	_, err := a.peek(t.Context(), probe, id, seen.cursor)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonStorageUnavailable || probe.views != viewReads {
		t.Fatalf("a look whose view ended early every time failed with %v after %d views, want storage_unavailable after %d", err,
			probe.views, viewReads)
	}
}

// A look whose view is no read transaction and that a write broke into is read once more, and when a write broke into that one too no
// look is proven: every message is read again, the write's among them, with a cursor no look proved, and the next look reads every message
// again and proves its cursor
func TestPeekLeavesAnUnpinnedViewAWriteBrokeIntoUnproven(t *testing.T) {
	a, store, _, id := viewStore(t)
	viewAppend(t, store, id, viewMessages("said", 0, 2)...)
	probe := &viewProbe{Store: store}
	seen := viewPeek(t, a, probe, id, nil)
	landed := 2
	probe.views, probe.broken = 0, 1
	probe.write = func() {
		viewAppend(t, store, id, viewMessages("said", landed, 1)...)
		landed++
	}
	held := viewPeek(t, a, probe, id, seen.cursor)
	if probe.views != 2 || held.reset || !held.cursor.proven || !slices.Equal(viewedTexts(held.messages), []string{"said-2"}) {
		t.Fatalf("a look a write broke into once read %q in %d views, reset %v, proved %v", viewedTexts(held.messages), probe.views,
			held.reset, held.cursor.proven)
	}
	probe.views, probe.broken = 0, 2
	broken := viewPeek(t, a, probe, id, held.cursor)
	all := []string{"said-0", "said-1", "said-2", "said-3", "said-4"}
	if probe.views != 2 || !broken.reset || broken.cursor.proven || !slices.Equal(viewedTexts(broken.messages), all) {
		t.Fatalf("a look writes broke into twice read %q in %d views, reset %v, proved %v", viewedTexts(broken.messages), probe.views,
			broken.reset, broken.cursor.proven)
	}
	probe.views, probe.broken = 0, 0
	next := viewPeek(t, a, probe, id, broken.cursor)
	if probe.views != 1 || !next.reset || !next.cursor.proven || !slices.Equal(viewedTexts(next.messages), all) {
		t.Fatalf("the look after an unproven one read %q in %d views, reset %v, proved %v", viewedTexts(next.messages), probe.views,
			next.reset, next.cursor.proven)
	}
}
