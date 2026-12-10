package sessions

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Targets lists what a delete would take, in the order a preview shows it: the session, the rest of its own conversation by id, then
// every session of its subagent conversations by id, a subagent's continuation among them. A session the store does not have lists
// nothing (upstream get_session_delete_targets; test_sessions_contract.py delete cascades the delegate chain)
func TestTargetsListWhatDeleteRemoves(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	walkSession(t, st, "root", "", "", sessions.EndCompression)
	walkSession(t, st, "tip", "root", sessions.RelationContinuation, "")
	walkSession(t, st, "a-helper", "root", sessions.RelationSubagent, sessions.EndCompression)
	walkSession(t, st, "a-helper-2", "a-helper", sessions.RelationContinuation, "")
	walkSession(t, st, "b-helper", "tip", sessions.RelationSubagent, "")
	walkSession(t, st, "forked", "tip", sessions.RelationBranch, "")
	walkSession(t, st, "lone", "", "", "")
	for id, want := range map[string][]string{
		"tip":      {"tip", "root", "a-helper", "a-helper-2", "b-helper"},
		"root":     {"root", "tip", "a-helper", "a-helper-2", "b-helper"},
		"a-helper": {"a-helper", "a-helper-2"},
		"lone":     {"lone"},
		"forked":   {"forked"},
		"missing":  nil,
	} {
		got, err := st.Targets(ctx, id)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("Targets(%s) = %v, %v, want %v", id, got, err, want)
		}
	}
}

// Descendants walks continuations only, never a branch or a subagent, and gives each session with its parent and its trusted start, the
// session first; a session the store does not have gives nothing (upstream descendants, _DESCENDANTS_SQL)
func TestDescendantsFollowContinuationsOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	walkSession(t, st, "root", "", "", sessions.EndCompression)
	walkSession(t, st, "c2", "root", sessions.RelationContinuation, sessions.EndCompression)
	walkSession(t, st, "c3", "c2", sessions.RelationContinuation, "")
	walkSession(t, st, "c1", "root", sessions.RelationContinuation, "")
	walkSession(t, st, "branch", "c2", sessions.RelationBranch, "")
	walkSession(t, st, "helper", "c3", sessions.RelationSubagent, "")
	storedExec(t, st, `UPDATE sessions SET started_at = -5 WHERE id = 'c3'`)
	got, err := st.Descendants(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	want := []sessions.Edge{{Session: "root", Started: time.Unix(1, 0)}, {Session: "c3", Parent: "c2"},
		{Session: "c1", Parent: "root", Started: time.Unix(1, 0)}, {Session: "c2", Parent: "root", Started: time.Unix(1, 0)}}
	if !slices.EqualFunc(got, want, func(a, b sessions.Edge) bool {
		return a.Session == b.Session && a.Parent == b.Parent && a.Started.Equal(b.Started)
	}) {
		t.Errorf("Descendants(root) = %+v, want %+v", got, want)
	}
	if got, err := st.Descendants(ctx, "missing"); err != nil || len(got) != 0 {
		t.Errorf("Descendants of a missing session = %v, %v", got, err)
	}
}

// The bots roster reads the bot's Bot Session when it belongs to the user and is not archived, the newest session at this computer that
// belongs to the user, with its compression tip, the title of its conversation's first session and the latest line a person is shown cut
// after 80 characters, and the freshest worker session whoever runs it; the operator sees every owner's sessions (upstream
// _read_bot_sessions; test_sessions_contract.py roster)
func TestRosterReadsTheBotTheLastSessionAndTheWorker(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	owned := func(id, source, title, user string) string {
		t.Helper()
		storedSession(t, st, &sessionsv1.Session{Id: id, Source: source, Title: title, Peer: &sessionsv1.Peer{UserId: user}})
		return id
	}
	bot := owned("bot", "app", sessions.BotChat, "u1")
	storedExec(t, st, `UPDATE sessions SET hidden = 1 WHERE id = ?`, bot)
	first := owned("first", "tui", "First words", "u1")
	storedExec(t, st, `UPDATE sessions SET ended_at = started_at, end_reason = 'compression', last_activity_at = ? WHERE id = ?`, now()+1000, first)
	storedExec(t, st, `INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at, user_id)
		VALUES ('first-tip', 'default', 'app', 'continuation', ?, ?, ?, 'u1')`, first, first, now())
	long := strings.Repeat("word ", 30)
	storedMessages(t, st, "first-tip", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "  " + long + "\n tail"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "model only", ModelOnly: true})
	other := owned("other", "tui", "Someone else", "u2")
	storedExec(t, st, `UPDATE sessions SET last_activity_at = ? WHERE id = ?`, now()+2000, other)
	worker := owned("worker", "kanban", "Worker", "")
	roster, err := st.Roster(ctx, sessions.RosterAsk{Profile: "default", User: "u1", Workers: []string{"Kanban"}})
	if err != nil {
		t.Fatal(err)
	}
	if roster.Bot == nil || roster.Bot.Session.GetId() != bot || roster.Bot.Tip.GetId() != bot {
		t.Errorf("the roster's Bot Session is %+v, want %s", roster.Bot, bot)
	}
	last := roster.Last
	if last == nil || last.Session.GetId() != first || last.Tip.GetId() != "first-tip" || last.RootTitle != "First words" {
		t.Fatalf("the roster's last session is %+v, want %s at its tip with its first title", last, first)
	}
	if want := strings.TrimSpace(long)[:80] + "..."; last.Preview != want {
		t.Errorf("the roster's preview is %q, want %q", last.Preview, want)
	}
	if roster.Worker == nil || roster.Worker.GetId() != worker {
		t.Errorf("the roster's worker session is %v, want %s", roster.Worker, worker)
	}
	stranger, err := st.Roster(ctx, sessions.RosterAsk{Profile: "default", User: "u3"})
	if err != nil || stranger.Bot != nil || stranger.Last != nil || stranger.Worker != nil {
		t.Errorf("a stranger's roster is %+v, %v, want nothing", stranger, err)
	}
	operator, err := st.Roster(ctx, sessions.RosterAsk{Workers: []string{"kanban"}})
	if err != nil || operator.Last == nil || operator.Last.Session.GetId() != other || operator.Bot == nil {
		t.Errorf("the operator's roster is %+v, %v, want the newest session of any owner", operator, err)
	}
	storedExec(t, st, `UPDATE sessions SET archived = 1 WHERE id = ?`, bot)
	if archived, err := st.Roster(ctx, sessions.RosterAsk{User: "u1"}); err != nil || archived.Bot != nil {
		t.Errorf("an archived Bot Session is still on the roster: %+v, %v", archived.Bot, err)
	}
}

// The live listing reads the record of each session asked for with its runtime revision and generation, when the session its local
// receipt names ended, and its queued, started and unknown inputs in the order they were admitted, in one read (upstream
// live_listing_facts)
func TestLiveFactsReadRowsEndsAndPendingInputs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	held := storedSession(t, st, nil)
	target := storedSession(t, st, nil)
	idle := storedSession(t, st, nil)
	storedExec(t, st, `UPDATE sessions SET runtime_revision = 3, runtime_generation = 2 WHERE id = ?`, held)
	storedExec(t, st, `UPDATE sessions SET ended_at = 1234.5, end_reason = 'new_session' WHERE id = ?`, target)
	storedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json, policy_json,
		created_at) VALUES (?, 'default', 'local:p', 'r', 'route', ?, '{}', '{}', 1)`, held, target)
	admit := func(id, request, status string, epoch any, payload string) {
		t.Helper()
		storedExec(t, st, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest,
			intent, status, owner_epoch, generation, created_at, started_at) VALUES (?, ?, 'local:p', ?, '[]', ?, 'd', 'queue', ?, ?, ?, 100,
			CASE WHEN ? = 'started' THEN 101 END)`, id, request, held, payload, status, epoch, epoch, status)
	}
	admit("a1", "r1", "terminal", nil, `{"text": "done"}`)
	admit("a2", "r2", "started", 1, `{"text": "running"}`)
	admit("a3", "r3", "queued", nil, `{"text": "next"}`)
	admit("a4", "r4", "unknown", 1, `{"other": 1}`)
	facts, err := st.LiveFacts(ctx, []string{held, idle, "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts.Rows) != 2 || facts.Rows[held].GetRuntimeRevision() != 3 || facts.Rows[held].GetRuntimeGeneration() != 2 || facts.Rows[idle] == nil {
		t.Errorf("the live rows are %v, want the two stored sessions with their runtime counters", facts.Rows)
	}
	if ended, ok := facts.Ended[held]; !ok || ended.Unix() != 1234 || len(facts.Ended) != 1 {
		t.Errorf("the ends are %v, want when the receipt's target ended", facts.Ended)
	}
	pending := facts.Pending[held]
	if len(pending) != 3 || len(facts.Pending) != 1 {
		t.Fatalf("the pending inputs are %v, want three of one session", facts.Pending)
	}
	for i, want := range []struct{ id, status, text string }{{"a2", "started", "running"}, {"a3", "queued", "next"}, {"a4", "unknown", ""}} {
		got := pending[i]
		if got.GetId() != want.id || got.GetStatus() != want.status || got.GetText() != want.text || got.GetSessionId() != held ||
			got.GetPrincipalId() != "local:p" || got.GetIntent() != "queue" || got.GetCreated().AsTime().Unix() != 100 {
			t.Errorf("pending input %d is %v, want %s %s %q", i, got, want.id, want.status, want.text)
		}
	}
	if pending[0].GetStarted().AsTime().Unix() != 101 || pending[0].GetOwnerEpoch() != 1 || pending[1].GetStarted() != nil {
		t.Errorf("the started input reads %v and the queued one %v", pending[0], pending[1])
	}
	if empty, err := st.LiveFacts(ctx, nil); err != nil || len(empty.Rows)+len(empty.Ended)+len(empty.Pending) != 0 {
		t.Errorf("no ids give %+v, %v", empty, err)
	}
}

// The recent browse lists each recent conversation once, at its freshest tip that did not end, with the first session's title, start and
// id, leaves out archived, hidden and subagent conversations and the excluded sources, keeps to its limit, and a read with no time left
// fails with a *RecentTimeout that callers may try again (upstream list_recent_sessions_bounded, RecentBrowseTimeout; test_sessions.py
// recent browse projection and bound normalization)
func TestRecentListsConversationsAtTheirTips(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	walkSession(t, st, "root", "", "", sessions.EndCompression)
	walkSession(t, st, "tip-live", "root", sessions.RelationContinuation, "")
	walkSession(t, st, "tip-ended", "root", sessions.RelationContinuation, sessions.EndNewSession)
	walkSession(t, st, "plain", "", "", "")
	walkSession(t, st, "archived", "", "", "")
	walkSession(t, st, "helper", "plain", sessions.RelationSubagent, "")
	walkSession(t, st, "cron", "", "", "")
	storedExec(t, st, `UPDATE sessions SET title = 'Root title', started_at = 10 WHERE id = 'root'`)
	storedExec(t, st, `UPDATE sessions SET last_activity_at = 500 WHERE id = 'tip-live'`)
	storedExec(t, st, `UPDATE sessions SET last_activity_at = 900 WHERE id = 'tip-ended'`)
	storedExec(t, st, `UPDATE sessions SET last_activity_at = 300 WHERE id = 'plain'`)
	storedExec(t, st, `UPDATE sessions SET last_activity_at = 1000, archived = 1 WHERE id = 'archived'`)
	storedExec(t, st, `UPDATE sessions SET last_activity_at = 1000 WHERE id = 'helper'`)
	storedExec(t, st, `UPDATE sessions SET last_activity_at = 800, source = 'cron' WHERE id = 'cron'`)
	recent := func(ask sessions.RecentAsk) []*sessionsv1.Session {
		t.Helper()
		list, err := st.Recent(ctx, ask)
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	list := recent(sessions.RecentAsk{Exclude: []string{"cron"}})
	if len(list) != 2 || list[0].GetId() != "tip-live" || list[1].GetId() != "plain" {
		t.Fatalf("the recent browse lists %v, want the live tip then plain", list)
	}
	tip := list[0]
	if tip.GetTitle() != "Root title" || tip.GetConversationId() != "root" || tip.GetCreated().AsTime().Unix() != 10 ||
		tip.GetUpdated().AsTime().Unix() != 500 {
		t.Errorf("the tip reads %q, %q, %v, %v, want the first session's title, id and start and its own recency", tip.GetTitle(),
			tip.GetConversationId(), tip.GetCreated(), tip.GetUpdated())
	}
	if got := recent(sessions.RecentAsk{}); len(got) != 3 || got[0].GetId() != "cron" {
		t.Errorf("without exclusions the browse lists %v, want cron first", got)
	}
	if got := recent(sessions.RecentAsk{Limit: 1, Exclude: []string{"cron"}}); len(got) != 1 || got[0].GetId() != "tip-live" {
		t.Errorf("a limit of one lists %v", got)
	}
	if got := recent(sessions.RecentAsk{Profile: "other"}); len(got) != 0 {
		t.Errorf("another profile lists %v", got)
	}
	_, err := st.Recent(ctx, sessions.RecentAsk{Timeout: -time.Second})
	timeout, ok := errors.AsType[*sessions.RecentTimeout](err)
	if !ok || timeout.Timeout != -time.Second || !errors.Is(err, fault.ErrTransient) {
		t.Errorf("a read with no time left gave %v, want a *RecentTimeout", err)
	}
}

// Routed lists the sessions that started last on each chat key of the profile, most recently active first, keeps only the sessions whose
// surface is the platform without regard to ASCII case, and with active only the ones that did not end (upstream list_gateway_sessions)
func TestRoutedListsTheNewestSessionOfEachKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	keyed := func(id, source, key string, started, active float64) {
		t.Helper()
		storedSession(t, st, &sessionsv1.Session{Id: id, Source: source, Peer: &sessionsv1.Peer{SessionKey: key}})
		storedExec(t, st, `UPDATE sessions SET started_at = ?, last_activity_at = ? WHERE id = ?`, started, active, id)
	}
	keyed("k1-old", "telegram", "k1", 100, 900)
	keyed("k1-new", "telegram", "k1", 200, 300)
	keyed("k2", "discord", "k2", 150, 400)
	keyed("k3", "telegram", "k3", 120, 500)
	storedSession(t, st, &sessionsv1.Session{Id: "unkeyed", Source: "telegram"})
	storedExec(t, st, `UPDATE sessions SET ended_at = 600, end_reason = 'idle' WHERE id = 'k3'`)
	ids := func(platform string, active bool) []string {
		t.Helper()
		list, err := st.Routed(ctx, "default", platform, active)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, len(list))
		for i, session := range list {
			out[i] = session.GetId()
		}
		return out
	}
	if got, want := ids("", false), []string{"k3", "k2", "k1-new"}; !slices.Equal(got, want) {
		t.Errorf("Routed = %v, want %v", got, want)
	}
	if got, want := ids("TELEGRAM", false), []string{"k3", "k1-new"}; !slices.Equal(got, want) {
		t.Errorf("Routed on telegram = %v, want %v", got, want)
	}
	if got, want := ids("telegram", true), []string{"k1-new"}; !slices.Equal(got, want) {
		t.Errorf("Routed on telegram, active only = %v, want %v", got, want)
	}
	if list, err := st.Routed(ctx, "other", "", false); err != nil || len(list) != 0 {
		t.Errorf("another profile routes %v, %v", list, err)
	}
}

// Routed lists every session that started last on a chat key when two started at once and leaves out the older one, and each record's
// Updated is its recency by the rule of LastActive: its newest stored message when that is later than its activity time, also when the
// message is older than its start (upstream test_gateway_listing_keeps_started_at_ties and
// test_gateway_listing_last_active_is_newest_transcript_row_of_any_visibility)
func TestRoutedKeepsTiesAndShowsTheirRecency(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	for _, id := range []string{"tie-a", "tie-b", "tie-older", "quiet", "older-talk"} {
		storedSession(t, st, &sessionsv1.Session{Id: id, Source: "telegram", Peer: &sessionsv1.Peer{SessionKey: "key-" + id}})
	}
	storedMessages(t, st, "older-talk", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "early words"})
	storedExec(t, st, `UPDATE sessions SET session_key = 'tie', started_at = 1000, last_activity_at = NULL WHERE id IN ('tie-a', 'tie-b')`)
	storedExec(t, st, `UPDATE sessions SET session_key = 'tie', started_at = 900, last_activity_at = NULL WHERE id = 'tie-older'`)
	storedExec(t, st, `UPDATE sessions SET started_at = 2000, last_activity_at = NULL WHERE id IN ('quiet', 'older-talk')`)
	storedExec(t, st, `UPDATE messages SET timestamp = 50 WHERE session_id = 'older-talk'`)
	list, err := st.Routed(ctx, "default", "", false)
	if err != nil {
		t.Fatal(err)
	}
	type shown struct {
		id     string
		recent int64
	}
	var got []shown
	for _, session := range list {
		got = append(got, shown{session.GetId(), session.GetUpdated().AsTime().Unix()})
	}
	want := []shown{{"quiet", 2000}, {"tie-b", 1000}, {"tie-a", 1000}, {"older-talk", 50}}
	if !slices.Equal(got, want) {
		t.Errorf("Routed = %v, want %v", got, want)
	}
}

// LastActive is the later of the trusted activity time and the newest trusted message time, else the trusted start, else no time;
// FirstStarted is the earliest trusted start of the profile; Longest names the session that stores the most messages; EmptyCandidate
// holds for a session without a title, messages or children only (upstream last_active, first_session_started_at, longest_session_id,
// is_empty_candidate; test_recency_precision.py)
func TestRecencyExtremesAndEmptyCandidates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	talked := storedSession(t, st, nil)
	storedMessages(t, st, talked, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "one"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "two"})
	storedExec(t, st, `UPDATE sessions SET started_at = 100, last_activity_at = 5e9 WHERE id = ?`, talked)
	storedExec(t, st, `UPDATE messages SET timestamp = 200 WHERE session_id = ?`, talked)
	quiet := storedSession(t, st, nil)
	storedExec(t, st, `UPDATE sessions SET started_at = 50 WHERE id = ?`, quiet)
	damaged := storedSession(t, st, nil)
	storedExec(t, st, `UPDATE sessions SET started_at = -1 WHERE id = ?`, damaged)
	parent := storedSession(t, st, nil)
	madeFrom(t, st, parent, sessions.RelationBranch)
	titled := storedSession(t, st, &sessionsv1.Session{Title: "named"})
	for id, want := range map[string]int64{talked: 200, quiet: 50, damaged: 0, "missing": 0} {
		got, err := st.LastActive(ctx, id)
		if err != nil || (want == 0) != got.IsZero() || want != 0 && got.Unix() != want {
			t.Errorf("LastActive(%s) = %v, %v, want %d", id, got, err, want)
		}
	}
	if first, err := st.FirstStarted(ctx, "default"); err != nil || first.Unix() != 50 {
		t.Errorf("FirstStarted = %v, %v, want 50", first, err)
	}
	if first, err := st.FirstStarted(ctx, "other"); err != nil || !first.IsZero() {
		t.Errorf("FirstStarted of another profile = %v, %v", first, err)
	}
	if longest, err := st.Longest(ctx, ""); err != nil || longest != talked {
		t.Errorf("Longest = %q, %v, want %s", longest, err, talked)
	}
	if longest, err := st.Longest(ctx, "other"); err != nil || longest != "" {
		t.Errorf("Longest of another profile = %q, %v", longest, err)
	}
	for id, want := range map[string]bool{quiet: true, talked: false, parent: false, titled: false, "missing": false} {
		if got, err := st.EmptyCandidate(ctx, id); err != nil || got != want {
			t.Errorf("EmptyCandidate(%s) = %v, %v, want %v", id, got, err, want)
		}
	}
}
