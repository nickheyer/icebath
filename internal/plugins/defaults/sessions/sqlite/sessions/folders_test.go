package sessions

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// skillOpening returns an expanded skill-invocation prompt with the user's inline instruction.
func skillOpening(name, instruction string) string {
	return sessions.SkillPrefix + `"` + name + `" skill, so follow it. The full skill content is loaded below.]` + "\n\nThe steps of the skill.\n\n" +
		"The user has provided the following instruction alongside the skill invocation: " + instruction
}

// autoOpening returns an auto-loaded skill prompt followed by the user's message.
func autoOpening(name, typed string) string {
	return sessions.AutoSkillPrefix + name + `" skill is auto-loaded. Follow its instructions for this session.]` + "\n\nThe steps of the skill.\n\n" +
		"Read its scripts, then run them with the terminal tool using the absolute path.\n\n" + typed
}

// userSaid returns a user message timestamped at the given Unix second.
func userSaid(text string, second int64) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text, Time: timestamppb.New(time.Unix(second, 0))}
}

// skillSession creates a session for profile with the given title, source, start timestamp, and messages, returning its ID.
func skillSession(t *testing.T, st *store, profile, title, source string, started int64, list ...*sessionsv1.Message) string {
	t.Helper()
	id := storedSession(t, st, &sessionsv1.Session{Profile: profile, Title: title, TitleSource: source})
	storedExec(t, st, `UPDATE sessions SET started_at = ? WHERE id = ?`, started, id)
	storedMessages(t, st, id, list...)
	return id
}

// Verifies distinct folder counts, last-activity timestamps, trust-window filtering, and profile/archived filters.
func TestFoldersCountsEachRecordedFolder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	// at creates a session in dir with started_at, last_activity_at, and ended_at (0 leaves the last two NULL).
	at := func(profile, dir string, started, active, ended float64) string {
		t.Helper()
		id := storedSession(t, st, &sessionsv1.Session{Profile: profile, Directory: dir})
		storedExec(t, st, `UPDATE sessions SET started_at = ?, last_activity_at = NULLIF(?, 0), ended_at = NULLIF(?, 0) WHERE id = ?`, started,
			active, ended, id)
		return id
	}
	parent := at("default", "/w/a", 1000, 0, 4000)
	child := at("default", "/w/a", 2000, 0, 0)
	storedExec(t, st, `UPDATE sessions SET relation = ?, parent_session_id = ?, hidden = 1 WHERE id = ?`, sessions.RelationSubagent, parent, child)
	archived := at("default", "/w/a", 3000, 0, 5000)
	storedExec(t, st, `UPDATE sessions SET archived = 1 WHERE id = ?`, archived)
	at("default", "/w/a", 1500, 0, 5e9)
	at("default", "/w/b", 6000, 9000, 0)
	at("default", "/w/far", 5e9, 0, 0)
	at("default", "   ", 7500, 0, 0)
	at("default", "\t", 7000, 0, 0)
	at("default", "", 7600, 0, 0)
	at("work", "/w/a", 8000, 0, 0)
	// folderRow summarizes a Folder result with -1 representing a zero Last timestamp.
	type folderRow struct {
		path     string
		sessions int64
		last     int64
	}
	shape := func(list []sessions.Folder) []folderRow {
		var out []folderRow
		for _, folder := range list {
			row := folderRow{path: folder.Path, sessions: folder.Sessions, last: -1}
			if !folder.Last.IsZero() {
				row.last = folder.Last.Unix()
			}
			out = append(out, row)
		}
		return out
	}
	for _, c := range []struct {
		profile  string
		archived bool
		want     []folderRow
	}{
		{"default", false, []folderRow{{"\t", 1, 7000}, {"/w/a", 3, 4000}, {"/w/b", 1, 6000}, {"/w/far", 1, -1}}},
		{"default", true, []folderRow{{"\t", 1, 7000}, {"/w/a", 4, 5000}, {"/w/b", 1, 6000}, {"/w/far", 1, -1}}},
		{"", true, []folderRow{{"\t", 1, 7000}, {"/w/a", 5, 8000}, {"/w/b", 1, 6000}, {"/w/far", 1, -1}}},
		{"work", false, []folderRow{{"/w/a", 1, 8000}}},
		{"nobody", true, nil},
	} {
		got, err := st.Folders(ctx, c.profile, c.archived)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(shape(got), c.want) {
			t.Errorf("Folders(%q, %t) = %v, want %v", c.profile, c.archived, shape(got), c.want)
		}
	}
}

// Verifies SkillTitled filtering, ordering, continuation inheritance, and limit handling.
func TestSkillTitledListsSessionsOpenedWithASkill(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	planned := skillOpening("plan", "ship it")
	reviewed := autoOpening("review", "check the diff")
	plan := skillSession(t, st, "default", "Plan the steps", sessions.TitleDerived, 1000, userSaid(planned, 100), userSaid("and then", 200))
	review := skillSession(t, st, "default", "Review checklist", sessions.TitleLLM, 2000, userSaid(reviewed, 100))
	skillSession(t, st, "default", "Plain", sessions.TitleDerived, 2500, userSaid("hello", 100), userSaid(planned, 200))
	skillSession(t, st, "default", "", "", 2600, userSaid(planned, 100))
	skillSession(t, st, "default", "Cased", sessions.TitleDerived, 2700, userSaid(strings.ToLower(planned), 100))
	given := skillSession(t, st, "default", "My plan", sessions.TitleUser, 3000, userSaid(planned, 100))
	// An earlier assistant message must not shadow the first user message.
	answered := skillSession(t, st, "default", "Answered", sessions.TitleDerived, 3500, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
		Text: "hello", Time: timestamppb.New(time.Unix(50, 0))}, userSaid(planned, 100))
	// Ordering by timestamp selects the earliest user message even when inserted later.
	timed := skillSession(t, st, "default", "Timed", sessions.TitleDerived, 4000, userSaid("later words", 500), userSaid(planned, 100))
	// Model-only summaries do not count as the opening user message.
	summary := userSaid("the turns so far", 50)
	summary.ModelOnly, summary.Summary = true, true
	folded := skillSession(t, st, "default", "Folded", sessions.TitleDerived, 4500, summary, userSaid(planned, 100))
	storedExec(t, st, `INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at, title, title_source)
		SELECT 'plan-tip', profile, source, ?, conversation_id, id, 5000, 'Plan tip', ? FROM sessions WHERE id = ?`, sessions.RelationContinuation,
		sessions.TitleDerived, plan)
	storedMessages(t, st, "plan-tip", userSaid("after the summary", 600))
	work := skillSession(t, st, "work", "Work plan", sessions.TitleDerived, 6000, userSaid(planned, 100))

	want := []sessions.SkillTitled{
		{ID: "plan-tip", Title: "Plan tip", Source: sessions.TitleDerived, First: planned},
		{ID: folded, Title: "Folded", Source: sessions.TitleDerived, First: planned},
		{ID: timed, Title: "Timed", Source: sessions.TitleDerived, First: planned},
		{ID: answered, Title: "Answered", Source: sessions.TitleDerived, First: planned},
		{ID: given, Title: "My plan", Source: sessions.TitleUser, First: planned},
		{ID: review, Title: "Review checklist", Source: sessions.TitleLLM, First: reviewed},
		{ID: plan, Title: "Plan the steps", Source: sessions.TitleDerived, First: planned},
	}
	for _, c := range []struct {
		profile string
		limit   int
		want    []sessions.SkillTitled
	}{
		{"default", -1, want},
		{"default", 20, want},
		{"default", 2, want[:2]},
		{"default", 0, nil},
		{"", -1, append([]sessions.SkillTitled{{ID: work, Title: "Work plan", Source: sessions.TitleDerived, First: planned}}, want...)},
		{"work", 10, []sessions.SkillTitled{{ID: work, Title: "Work plan", Source: sessions.TitleDerived, First: planned}}},
		{"nobody", -1, nil},
	} {
		got, err := st.SkillTitled(ctx, c.profile, c.limit)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("SkillTitled(%q, %d) = %+v, want %+v", c.profile, c.limit, got, c.want)
		}
	}
}

// toldIDs drains all pending session IDs from changes into a set.
func toldIDs(changes <-chan []string) map[string]bool {
	told := map[string]bool{}
	for {
		select {
		case ids := <-changes:
			for _, id := range ids {
				told[id] = true
			}
		default:
			return told
		}
	}
}

// Verifies the retitle_skills maintenance task across dry runs, title conflicts, user-set titles, live owners, and bot sessions.
func TestRetitleSkillsTitlesSessionsAgain(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	st, _ := openTestStore(t, dir)
	other, _ := openTestStore(t, dir)
	stale := skillSession(t, st, "default", "Plan the steps", sessions.TitleDerived, 1000, userSaid(skillOpening("plan", "ship it"), 100))
	modeled := skillSession(t, st, "default", "Review checklist", sessions.TitleLLM, 1100, userSaid(autoOpening("review", "check the diff"), 100))
	given := skillSession(t, st, "default", "My plan", sessions.TitleUser, 1200, userSaid(skillOpening("plan", "keep mine"), 100))
	current := skillSession(t, st, "default", "/plan fix tests", sessions.TitleDerived, 1300, userSaid(skillOpening("plan", "fix tests"), 100))
	numbered := skillSession(t, st, "default", "/plan fix tests #2", sessions.TitleDerived, 1400, userSaid(skillOpening("plan", "fix tests"), 100))
	holder := skillSession(t, st, "default", "/lint run it", sessions.TitleUser, 1500, userSaid("lint it by hand", 100))
	taken := skillSession(t, st, "default", "Old lint", sessions.TitleDerived, 1600, userSaid(skillOpening("lint", "run it"), 100))
	ghost := skillSession(t, st, "default", "/plan ghosted", sessions.TitleDerived, 1700)
	if err := st.End(ctx, ghost, sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	haunted := skillSession(t, st, "default", "Haunted", sessions.TitleDerived, 1800, userSaid(skillOpening("plan", "ghosted"), 100))
	made, err := other.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Title: "Foreign", TitleSource: sessions.TitleDerived})
	if err != nil {
		t.Fatal(err)
	}
	foreign := made.GetId()
	storedExec(t, st, `UPDATE sessions SET started_at = 1900 WHERE id = ?`, foreign)
	storedMessages(t, st, foreign, userSaid(skillOpening("plan", "elsewhere"), 100))
	bot := storedSession(t, st, &sessionsv1.Session{Title: sessions.BotChat, TitleSource: sessions.TitleDerived, Hidden: true})
	storedExec(t, st, `UPDATE sessions SET started_at = 2000 WHERE id = ?`, bot)
	storedMessages(t, st, bot, userSaid(skillOpening("plan", "for the bot"), 100))

	// run executes TASK_RETITLE_SKILLS on profile and returns output lines, final tone, and error.
	run := func(profile string, dry bool) ([]string, sessions.Tone, error) {
		t.Helper()
		var lines []string
		var last sessions.Tone
		err := st.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RETITLE_SKILLS, Profile: profile, DryRun: dry},
			func(line string, tone sessions.Tone) {
				lines = append(lines, line)
				last = tone
			})
		return lines, last, err
	}
	changes := []string{
		`  ` + bot + `: "` + sessions.BotChat + `" -> "/plan for the bot".`,
		`  ` + foreign + `: "Foreign" -> "/plan elsewhere".`,
		`  ` + haunted + `: "Haunted" -> "/plan ghosted".`,
		`  ` + taken + `: "Old lint" -> "/lint run it".`,
		`  ` + modeled + `: "Review checklist" -> "check the diff".`,
		`  ` + stale + `: "Plan the steps" -> "/plan ship it".`,
	}
	lines, tone, err := run("default", true)
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Concat([]string{"9 titled sessions opened with a skill.", "  1 has a user-set title (unchanged)."}, changes,
		[]string{"Dry run: would retitle 6 sessions. Run without dry run to apply."})
	if !slices.Equal(lines, want) || tone != sessions.ToneGood {
		t.Fatalf("dry run output:\n%s\ntone=%d, want:\n%s", strings.Join(lines, "\n"), tone, strings.Join(want, "\n"))
	}
	labelIs(t, st, stale, "Plan the steps", sessions.TitleDerived, false)
	labelIs(t, st, ghost, "/plan ghosted", sessions.TitleDerived, false)

	told, stop := st.Subscribe()
	defer stop()
	lines, tone, err = run("default", false)
	if err != nil {
		t.Fatal(err)
	}
	want = slices.Concat([]string{"9 titled sessions opened with a skill.", "  1 has a user-set title (unchanged)."}, changes, []string{
		`  ` + bot + ` skipped "` + sessions.BotChat + `": a bot relies on that title.`,
		`  ` + foreign + ` skipped "Foreign": another icebath process owns it.`,
		`  ` + taken + ` titled "/lint run it #2" because another session uses "/lint run it".`,
		"Retitled 4 of 6 sessions.",
	})
	if !slices.Equal(lines, want) || tone != sessions.ToneWarn {
		t.Fatalf("run output:\n%s\ntone=%d, want:\n%s", strings.Join(lines, "\n"), tone, strings.Join(want, "\n"))
	}
	labelIs(t, st, stale, "/plan ship it", sessions.TitleDerived, false)
	labelIs(t, st, modeled, "check the diff", sessions.TitleDerived, false)
	labelIs(t, st, taken, "/lint run it #2", sessions.TitleDerived, false)
	labelIs(t, st, holder, "/lint run it", sessions.TitleUser, false)
	labelIs(t, st, haunted, "/plan ghosted", sessions.TitleDerived, false)
	labelIs(t, st, ghost, "", "", false)
	labelIs(t, st, given, "My plan", sessions.TitleUser, false)
	labelIs(t, st, current, "/plan fix tests", sessions.TitleDerived, false)
	labelIs(t, st, numbered, "/plan fix tests #2", sessions.TitleDerived, false)
	labelIs(t, st, foreign, "Foreign", sessions.TitleDerived, false)
	labelIs(t, st, bot, sessions.BotChat, sessions.TitleDerived, true)
	ids := toldIDs(told)
	for _, id := range []string{stale, modeled, taken, haunted, ghost} {
		if !ids[id] {
			t.Errorf("watchers missed %s; saw %v", id, ids)
		}
	}

	// Re-running only proposes the remaining skipped sessions, keeping numbered titles intact.
	lines, _, err = run("default", true)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"9 titled sessions opened with a skill.", "  1 has a user-set title (unchanged).", changes[0], changes[1],
		"Dry run: would retitle 2 sessions. Run without dry run to apply."}; !slices.Equal(lines, want) {
		t.Fatalf("post-run dry run output:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}

	skillSession(t, st, "quiet", "/plan calm", sessions.TitleDerived, 3000, userSaid(skillOpening("plan", "calm"), 100))
	skillSession(t, st, "mine", "Mine", sessions.TitleUser, 3000, userSaid(skillOpening("plan", "mine"), 100))
	for profile, text := range map[string]string{
		"quiet":  "All generated titles for skill-opened sessions already match the user request.",
		"mine":   "All titled sessions opened with a skill already have user-set titles; nothing to retitle.",
		"nobody": "No titled sessions opened with a skill; nothing to retitle.",
	} {
		lines, _, err := run(profile, false)
		unneeded, ok := errors.AsType[*sessions.Unneeded](err)
		if !ok || unneeded.Text != text {
			t.Errorf("profile %s returned %v, want Unneeded(%q)", profile, err, text)
		}
		if profile != "quiet" && len(lines) > 0 {
			t.Errorf("profile %s emitted %v before returning Unneeded", profile, lines)
		}
	}
}
