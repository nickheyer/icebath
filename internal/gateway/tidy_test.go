package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func TestAChatIsLongByItsMessagesOrItsShareOfTheWindow(t *testing.T) {
	for _, c := range []struct {
		name   string
		length Length
		limit  int
		want   bool
	}{
		{"three messages are too few whatever they take", Length{Messages: 3, Tokens: 99, Window: 100}, 2, false},
		{"under the limit and under the share", Length{Messages: 40, Tokens: 84, Window: 100}, 50, false},
		{"at the share of the window", Length{Messages: 40, Tokens: 85, Window: 100}, 50, true},
		{"at the limit of messages with few tokens", Length{Messages: 50, Tokens: 1, Window: 100}, 50, true},
		{"one message short of the limit", Length{Messages: 49, Tokens: 1, Window: 100}, 50, false},
		{"a window not known leaves the limit alone", Length{Messages: 40, Tokens: 1 << 30}, 50, false},
		{"no limit leaves the share alone", Length{Messages: 4, Tokens: 90, Window: 100}, 0, true},
	} {
		if got := long(c.length, c.limit); got != c.want {
			t.Errorf("%s: long = %t, want %t", c.name, got, c.want)
		}
	}
}

func TestTheWaitAfterAFailedCleanupGrowsWithFailuresInARow(t *testing.T) {
	for _, c := range []struct {
		base   time.Duration
		streak int
		want   time.Duration
	}{
		{5 * time.Minute, 0, 5 * time.Minute},
		{5 * time.Minute, 1, 5 * time.Minute},
		{5 * time.Minute, 2, 15 * time.Minute},
		{5 * time.Minute, 3, 45 * time.Minute},
		{5 * time.Minute, 4, 45 * time.Minute},
		{10 * time.Minute, 3, time.Hour},
		{2 * time.Hour, 1, time.Hour},
		{0, 3, 0},
	} {
		if got := rest(c.base, c.streak); got != c.want {
			t.Errorf("rest(%s, %d) = %s, want %s", c.base, c.streak, got, c.want)
		}
	}
}

func TestWhatFollowsACleanup(t *testing.T) {
	for _, c := range []struct {
		name   string
		tidied Tidied
		end    tidyEnd
		only   bool
		told   string
	}{
		{"cut by a stop", Tidied{Cut: true, Failure: "stopped"}, tidyNothing, false, ""},
		{"fewer messages", Tidied{Stored: true, Messages: 90, Left: 12, Tokens: 100, Remaining: 100}, tidyEased, false, ""},
		{"a twentieth of the tokens is not enough", Tidied{Stored: true, Messages: 9, Left: 9, Tokens: 100, Remaining: 95}, tidyNothing, false, ""},
		{"more than a twentieth of the tokens", Tidied{Stored: true, Messages: 9, Left: 9, Tokens: 100, Remaining: 94}, tidyEased, false, ""},
		{"the summary model stayed silent", Tidied{Stalled: true}, tidyFailure, true, tidyLate + tidyDo + tidyAgain},
		{"the whole took too long", Tidied{Overran: true}, tidyFailure, false, tidyLate + tidyDo},
		{"the summary failed", Tidied{Failure: "the model refused"}, tidyFailure, false, tidyFailed + " The model refused." + tidyDo + tidyAgain},
		{"nothing changed", Tidied{Messages: 9, Left: 9}, tidyFruitless, true, ""},
	} {
		end, why, told := judged(c.tidied, 10*time.Minute)
		if end != c.end || told != c.told {
			t.Errorf("%s: judged = %d, %q, want %d, %q", c.name, end, told, c.end, c.told)
		}
		if (end == tidyFailure || end == tidyFruitless) && why == "" {
			t.Errorf("%s: a cleanup that holds the next one off keeps no reason", c.name)
		}
		if got := sessions.CleanupOnly(why); got != c.only {
			t.Errorf("%s: %q holds off the cleanup alone = %t, want %t", c.name, why, got, c.only)
		}
	}
}

func TestAReplyIsSentTheNewestMessagesOfAChatThatCouldNotBeShortened(t *testing.T) {
	roles := func(messages []*sessionsv1.Message) string {
		var out strings.Builder
		for _, m := range messages {
			out.WriteString(map[sessionsv1.Role]string{sessionsv1.Role_ROLE_SYSTEM: "s", sessionsv1.Role_ROLE_USER: "u",
				sessionsv1.Role_ROLE_ASSISTANT: "a", sessionsv1.Role_ROLE_TOOL: "t"}[m.GetRole()] + m.GetText())
		}
		return out.String()
	}
	list := func(spec string) []*sessionsv1.Message {
		var out []*sessionsv1.Message
		for i, r := range spec {
			role := map[rune]sessionsv1.Role{'s': sessionsv1.Role_ROLE_SYSTEM, 'u': sessionsv1.Role_ROLE_USER, 'a': sessionsv1.Role_ROLE_ASSISTANT,
				't': sessionsv1.Role_ROLE_TOOL}[r]
			out = append(out, &sessionsv1.Message{Role: role, Text: string(rune('0' + i%10))})
		}
		return out
	}
	for _, c := range []struct {
		spec string
		most int
		want string
	}{
		{"uaua", 0, "u0a1u2a3"},
		{"uaua", 4, "u0a1u2a3"},
		{"uauaua", 4, "u2a3u4a5"},
		{"uatua", 3, "u3a4"},
		{"uattt", 2, ""},
		{"suauaua", 3, "s0u5a6"},
		{"ssuaua", 1, "a5"},
	} {
		if got := roles(Newest(list(c.spec), c.most)); got != c.want {
			t.Errorf("Newest(%s, %d) = %s, want %s", c.spec, c.most, got, c.want)
		}
	}
}

// An agent that answers in chats and shortens them, which says how long its sessions are and ends each cleanup as the test has it
type tidying struct {
	*echo
	length Length
	ends   chan Tidied
	asked  int
}

func (a *tidying) Length(context.Context, string) (Length, error) { return a.length, nil }

func (a *tidying) Tidy(context.Context, string, Limits) (<-chan Tidied, error) {
	a.asked++
	return a.ends, nil
}

func TestALongChatIsShortenedBeforeAReply(t *testing.T) {
	g, link, agent, conn, cfg := routed(t)
	chat := Chat{ID: "u1", Kind: Direct}
	session := talk(t, g, link, wrote(chat, "u1", "hi"))
	r := kept(t, g, link, wrote(chat, "u1", "hi"))
	store, err := g.store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	own := sessions.ChatNamespace(cfg.Profile())
	tidier := &tidying{echo: agent, length: Length{Messages: 40, Tokens: 90, Window: 100, Shortens: true}, ends: make(chan Tidied, 1)}
	streak := func() int {
		t.Helper()
		streaks, err := store.Coordination().HygieneStreaks(g.ctx, own)
		if err != nil {
			t.Fatal(err)
		}
		return streaks[r.Key]
	}
	held := func() sessions.Cooldown {
		t.Helper()
		row, err := store.CompressionCooldown(g.ctx, session)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	lift := func() {
		t.Helper()
		row := held()
		row.Until, row.Error = time.Time{}, ""
		if err := store.SetCompressionCooldown(g.ctx, session, row); err != nil {
			t.Fatal(err)
		}
	}
	base := cfg.GetDuration(gatewayconfig.CleanupCooldown)
	within := func(row sessions.Cooldown, wait time.Duration) bool {
		left := time.Until(row.Until)
		return left > wait-time.Minute && left <= wait
	}

	// A session that is not long, one that works, and one long sessions are not shortened for are left alone
	long := tidier.length
	for _, length := range []Length{{Messages: 40, Tokens: 10, Window: 100, Shortens: true}, {Messages: 40, Tokens: 90, Window: 100, Shortens: true, Busy: true},
		{Messages: 40, Tokens: 90, Window: 100}} {
		tidier.length = length
		g.shorten(g.ctx, link, r, tidier, session)
	}
	if tidier.asked != 0 {
		t.Fatal("a chat that is not to be shortened was")
	}
	tidier.length = long

	// A summary that failed is counted, told to the chat, and holds the next cleanup off for the wait of the settings
	tidier.ends <- Tidied{Messages: 40, Left: 40, Failure: "the summary model refused"}
	g.shorten(g.ctx, link, r, tidier, session)
	if row := held(); tidier.asked != 1 || streak() != 1 || !within(row, base) || sessions.CleanupOnly(row.Error) ||
		!strings.Contains(row.Error, "The summary model refused.") {
		t.Fatalf("after one failure: asked %d, streak %d, held %+v", tidier.asked, streak(), row)
	}
	if told := conn.last(); !strings.Contains(told, "Shortening this chat failed") || !strings.Contains(told, "/doctor") {
		t.Fatalf("the chat was told %q of a failed cleanup", told)
	}
	g.shorten(g.ctx, link, r, tidier, session)
	if tidier.asked != 1 {
		t.Fatal("a chat was shortened again while it waits after a failure")
	}

	// The second failure in a row waits three times as long, and one for the summary model's silence holds off the cleanup alone
	lift()
	tidier.ends <- Tidied{Messages: 40, Left: 40, Stalled: true}
	g.shorten(g.ctx, link, r, tidier, session)
	if row := held(); streak() != 2 || !within(row, 3*base) || !sessions.CleanupOnly(row.Error) {
		t.Fatalf("after two failures: streak %d, held %+v", streak(), row)
	}

	// A cleanup that left the chat as it was waits a short while and counts no failure
	lift()
	tidier.ends <- Tidied{Messages: 40, Left: 40}
	g.shorten(g.ctx, link, r, tidier, session)
	if row := held(); streak() != 2 || !within(row, tidyRetry) || !sessions.CleanupOnly(row.Error) {
		t.Fatalf("after a cleanup that changed nothing: streak %d, held %+v", streak(), row)
	}

	// One that shortened the chat forgets the failures, and holds nothing off
	lift()
	tidier.ends <- Tidied{Stored: true, Messages: 40, Left: 8, Tokens: 90, Remaining: 20}
	g.shorten(g.ctx, link, r, tidier, session)
	if row := held(); tidier.asked != 4 || streak() != 0 || time.Until(row.Until) > 0 {
		t.Fatalf("after a cleanup that shortened the chat: asked %d, streak %d, held %+v", tidier.asked, streak(), row)
	}

	// The chats that failed are told to Doctor and Status with why, while they wait
	tidier.ends <- Tidied{Messages: 40, Left: 40, Overran: true}
	g.shorten(g.ctx, link, r, tidier, session)
	chats, err := g.Untidied(g.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(chats) != 1 || chats[0].App != "Test App" || chats[0].Failures != 1 || !strings.Contains(chats[0].Why, "took longer than") ||
		chats[0].Until.IsZero() {
		t.Fatalf("the chats that could not be shortened are told as %+v", chats)
	}
}
