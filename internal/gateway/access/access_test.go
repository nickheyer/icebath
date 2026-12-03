package access

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// Everything a chat app can have of access
var full = Shape{Env: "TELEGRAM", Groups: true, Mentions: true, Bots: true, Roles: true, ID: "a number, such as 123456789"}

// An app that itself lets in only who may write
var relayed = Shape{Env: "RELAY", Groups: true, Mentions: true, Bots: true, Trusted: true}

// Section of the app the tests write to
var telegram = gatewayconfig.Platform("telegram")

// A clock a test moves by hand
type clock struct {
	at time.Time
}

func (c *clock) now() time.Time { return c.at }

func (c *clock) pass(length time.Duration) { c.at = c.at.Add(length) }

// Settings with the chat apps' area, the shared access section and two apps registered, the profile default in use, and an engine on a
// clock of the test's own that records what the person was told
func setup(t *testing.T) (*Access, *config.Config, *clock, *[]string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: gatewayconfig.Key, Title: "Chat apps"}})
	accessconfig.Register(cfg)
	cfg.Register(config.Sections{
		{Key: telegram, Parent: gatewayconfig.Key, Title: "Telegram", Settings: Settings(telegram, full)},
		{Key: gatewayconfig.Platform("email"), Parent: gatewayconfig.Key, Title: "Email",
			Settings: Settings(gatewayconfig.Platform("email"), Shape{Env: "EMAIL", Strangers: accessconfig.Ignore})},
		{Key: gatewayconfig.Platform("relay"), Parent: gatewayconfig.Key, Title: "Relay", Settings: Settings(gatewayconfig.Platform("relay"), relayed)},
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	a := New(cfg)
	c := &clock{at: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)}
	a.now = c.now
	told := &[]string{}
	a.Telling(func(_, text string) { *told = append(*told, text) })
	a.Listing(func(*config.Config) []App {
		return []App{{Name: "telegram", Title: "Telegram", Shape: full, On: true}, {Name: "email", Title: "Email"},
			{Name: "relay", Title: "Relay", Shape: relayed}}
	})
	return a, cfg, c, told
}

func set(t *testing.T, cfg *config.Config, key string, value any) {
	t.Helper()
	if err := cfg.Set(key, value); err != nil {
		t.Fatal(err)
	}
}

// A direct message of a person on telegram
func direct(user string) Request {
	return Request{Platform: "telegram", Chat: user, Kind: Direct, User: user, Name: "Ann"}
}

// A message of a person in a group of telegram
func group(user string) Request {
	return Request{Platform: "telegram", Chat: "-100200", Kind: Group, User: user, Name: "Ann"}
}

func verdict(t *testing.T, a *Access, cfg *config.Config, request Request, want Verdict) Decision {
	t.Helper()
	got := a.Admit(context.Background(), cfg, request)
	if got.Verdict != want {
		t.Fatalf("verdict %d (%s), want %d", got.Verdict, got.Why, want)
	}
	return got
}

// The code a pairing reply holds
var codeIn = regexp.MustCompile(`code is ([A-Z2-9]{8})\.`)

func code(t *testing.T, reply string) string {
	t.Helper()
	found := codeIn.FindStringSubmatch(reply)
	if found == nil {
		t.Fatalf("no code in %q", reply)
	}
	return found[1]
}

func TestForms(t *testing.T) {
	for _, pair := range [][2]string{
		{"@Nick", "nick"},
		{"+1 (555) 123-4567", "15551234567"},
		{"0015551234567", "15551234567"},
		{"15551234567:12@s.whatsapp.net", "+15551234567"},
		{"15551234567:12@s.whatsapp.net", "15551234567@s.whatsapp.net"},
		{"<@!4242>", "4242"},
		{"<@U123ABC|ann>", "u123abc"},
		{"Ann Lee <Ann@Example.com>", "ann@example.com"},
		{"mailto:ann@example.com", "ANN@example.com"},
		{"tel:+4915112345678", "4915112345678"},
		{"@ann:matrix.org", "ann:matrix.org"},
		{"npub1qqqsyqcyq5rqwzqfpg9scrgwpugpzysnzs23v9ccrydpk8qarc0st5hsmq",
			"000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"},
		{"NPUB180CVV07TJDRRGPA0J7J7TMNYL2YR6YR7L8J4S3EVF6U64TH6GKWSYJH6W6",
			"3bf0c63fcb93463407af97a5e5ee64fa883d107ef9e558472c4eb9aaaefa459d"},
	} {
		if !known(pair[0]).is(pair[1]) {
			t.Errorf("%q and %q should be the same, forms %v and %v", pair[0], pair[1], forms(pair[0]), forms(pair[1]))
		}
	}
	for _, pair := range [][2]string{
		{"-100123456", "100123456"},
		{"ann", "anna"},
		{"12345", "123456"},
		{"npub1qqqsyqcyq5rqwzqfpg9scrgwpugpzysnzs23v9ccrydpk8qarc0st5hsmp",
			"000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"},
	} {
		if known(pair[0]).is(pair[1]) {
			t.Errorf("%q and %q should differ, forms %v and %v", pair[0], pair[1], forms(pair[0]), forms(pair[1]))
		}
	}
	if len(forms("  ")) != 0 {
		t.Error("blank text has forms")
	}
}

func TestEntries(t *testing.T) {
	for _, c := range []struct {
		value any
		want  []string
	}{
		{nil, nil},
		{[]string{" a ", "", "b"}, []string{"a", "b"}},
		{[]any{123456789, "x", float64(1001234567890)}, []string{"123456789", "x", "1001234567890"}},
		{"1, 2,\n3", []string{"1", "2", "3"}},
		{`["a", 5]`, []string{"a", "5"}},
		{"+1 555 123 4567", []string{"+1 555 123 4567"}},
	} {
		if got := entries(c.value); !slices.Equal(got, c.want) {
			t.Errorf("entries(%v) = %v, want %v", c.value, got, c.want)
		}
	}
}

func TestStrangerIsPairedThenApproved(t *testing.T) {
	a, cfg, c, told := setup(t)
	ctx := context.Background()
	got := verdict(t, a, cfg, direct("111"), Pair)
	given := code(t, got.Reply)
	if !strings.Contains(got.Reply, "1 hour") || !strings.Contains(got.Reply, "/pairing") {
		t.Fatalf("reply %q", got.Reply)
	}
	if len(*told) != 1 || !strings.Contains((*told)[0], "Ann with the id 111 wrote to you on Telegram") {
		t.Fatalf("told %q", *told)
	}
	// A second message soon after gets nothing, and one after the wait a new code in the place of the old
	c.pass(time.Minute)
	verdict(t, a, cfg, direct("111"), Ignore)
	c.pass(10 * time.Minute)
	again := code(t, verdict(t, a, cfg, direct("111"), Pair).Reply)
	if again == given {
		t.Fatal("the same code was given twice")
	}
	pending, err := a.Pending(cfg)
	if err != nil || len(pending) != 1 || pending[0].User != "111" || pending[0].Platform != "telegram" || pending[0].Name != "Ann" {
		t.Fatalf("pending %+v, %v", pending, err)
	}
	if _, err := a.Redeem(ctx, cfg, given); err == nil {
		t.Fatal("the code that was replaced still works")
	}
	var posted []string
	a.Answering(func(_ context.Context, _ *config.Config, platform, chat, text string) error {
		posted = append(posted, platform+" "+chat+" "+text)
		return nil
	})
	person, err := a.Redeem(ctx, cfg, strings.ToLower(again[:4])+" - "+again[4:])
	if err != nil || person.User != "111" || person.Platform != "telegram" {
		t.Fatalf("redeem %+v, %v", person, err)
	}
	if len(posted) != 1 || !strings.HasPrefix(posted[0], "telegram 111 You were let in.") {
		t.Fatalf("posted %q", posted)
	}
	verdict(t, a, cfg, direct("111"), Allow)
	// In a group they are let in too, once they name the bot
	asked := group("111")
	if got := verdict(t, a, cfg, asked, Ignore); !got.Unaddressed {
		t.Fatalf("an unnamed message of someone let in is %+v", got)
	}
	asked.Mentioned = true
	verdict(t, a, cfg, asked, Allow)
	approved, blocked, err := a.People(cfg)
	if err != nil || len(approved) != 1 || len(blocked) != 0 || approved[0].Name != "Ann" {
		t.Fatalf("people %+v %+v %v", approved, blocked, err)
	}
	if pending, _ := a.Pending(cfg); len(pending) != 0 {
		t.Fatalf("still pending %+v", pending)
	}
}

func TestTheApprovedAreToldByTheIcebathThatIsConnected(t *testing.T) {
	a, cfg, c, _ := setup(t)
	ctx := context.Background()
	// The icebath that approves holds no connection, so the line waits for the one that does
	var failed, posted []string
	a.Answering(func(_ context.Context, _ *config.Config, platform, chat, _ string) error {
		failed = append(failed, platform+" "+chat)
		return os.ErrDeadlineExceeded
	})
	for _, user := range []string{"1", "2"} {
		given := code(t, verdict(t, a, cfg, direct(user), Pair).Reply)
		if _, err := a.Redeem(ctx, cfg, given); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(failed, []string{"telegram 1", "telegram 1", "telegram 2"}) {
		t.Fatalf("tried %q", failed)
	}
	connected := New(cfg)
	connected.now = a.now
	connected.Answering(func(_ context.Context, _ *config.Config, platform, chat, text string) error {
		if chat == "2" {
			return os.ErrDeadlineExceeded
		}
		posted = append(posted, platform+" "+chat+" "+text)
		return nil
	})
	connected.Greet(ctx, cfg)
	connected.Greet(ctx, cfg)
	if !slices.Equal(posted, []string{"telegram 1 " + welcomed}) {
		t.Fatalf("posted %q", posted)
	}
	// A line nobody could post within the hour is let go
	c.pass(61 * time.Minute)
	connected.Greet(ctx, cfg)
	if held, err := load[waiting](a.store(cfg), waitingFile); err != nil || len(held.Welcomes) != 0 {
		t.Fatalf("still waiting %+v, %v", held.Welcomes, err)
	}
}

func TestApprovers(t *testing.T) {
	a, cfg, _, _ := setup(t)
	set(t, cfg, accessconfig.Admins, []string{"telegram:111", "222", "Email:Ann <ann@example.com>"})
	for _, c := range []struct {
		platform, user string
		want           bool
	}{
		{"telegram", "111", true},
		{"Telegram", " 111 ", true},
		{"email", "111", false},
		{"telegram", "222", false},
		{"email", "ANN@example.com", true},
		{"telegram", "", false},
		{"", "111", false},
	} {
		if got := a.Approver(cfg, c.platform, c.user); got != c.want {
			t.Errorf("Approver(%q, %q) = %v", c.platform, c.user, got)
		}
	}
}

func TestCodesRunOutAndAreBounded(t *testing.T) {
	a, cfg, c, _ := setup(t)
	ctx := context.Background()
	first := code(t, verdict(t, a, cfg, direct("1"), Pair).Reply)
	verdict(t, a, cfg, direct("2"), Pair)
	verdict(t, a, cfg, direct("3"), Pair)
	// A fourth stranger finds every place taken, is told so once and then gets nothing
	if got := verdict(t, a, cfg, direct("4"), Refuse); got.Reply != busy {
		t.Fatalf("reply %q", got.Reply)
	}
	verdict(t, a, cfg, direct("4"), Ignore)
	c.pass(61 * time.Minute)
	if pending, _ := a.Pending(cfg); len(pending) != 0 {
		t.Fatalf("codes that ran out are listed: %+v", pending)
	}
	if _, err := a.Redeem(ctx, cfg, first); err == nil {
		t.Fatal("a code that ran out still works")
	}
	verdict(t, a, cfg, direct("4"), Pair)
}

func TestWrongCodesLockOut(t *testing.T) {
	a, cfg, c, _ := setup(t)
	ctx := context.Background()
	given := code(t, verdict(t, a, cfg, direct("1"), Pair).Reply)
	for i := range accessconfig.DefaultFailures {
		_, err := a.Redeem(ctx, cfg, "ZZZZ9999")
		if err == nil {
			t.Fatal("a wrong code was taken")
		}
		if last := i == accessconfig.DefaultFailures-1; last != strings.Contains(err.Error(), "last of too many") {
			t.Fatalf("try %d: %v", i, err)
		}
	}
	if _, err := a.Redeem(ctx, cfg, given); err == nil || !strings.Contains(err.Error(), "no code is taken") {
		t.Fatalf("the right code during the lockout: %v", err)
	}
	// No stranger is given a code meanwhile, and the request already waiting is approved from the list all the same
	verdict(t, a, cfg, direct("2"), Refuse)
	pending, _ := a.Pending(cfg)
	if len(pending) != 1 {
		t.Fatalf("pending %+v", pending)
	}
	if _, err := a.Redeem(ctx, cfg, pending[0].ID); err != nil {
		t.Fatal(err)
	}
	verdict(t, a, cfg, direct("1"), Allow)
	c.pass(61 * time.Minute)
	other := code(t, verdict(t, a, cfg, direct("2"), Pair).Reply)
	if _, err := a.Redeem(ctx, cfg, other); err != nil {
		t.Fatal(err)
	}
}

func TestListsLetPeopleIn(t *testing.T) {
	a, cfg, _, told := setup(t)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), []string{"111", "@Handle"})
	verdict(t, a, cfg, direct("111"), Allow)
	known := direct("222")
	known.Aliases = []string{"handle"}
	verdict(t, a, cfg, known, Allow)
	// Once people are listed a stranger gets nothing, and the person is told of them once
	verdict(t, a, cfg, direct("333"), Ignore)
	verdict(t, a, cfg, direct("333"), Ignore)
	if len(*told) != 1 || !strings.Contains((*told)[0], "got no answer") {
		t.Fatalf("told %q", *told)
	}
	// Unless the app is set to pairing
	set(t, cfg, accessconfig.Of(telegram, accessconfig.DirectPolicy), accessconfig.Pairing)
	verdict(t, a, cfg, direct("333"), Pair)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.DirectPolicy), accessconfig.Allowlist)
	verdict(t, a, cfg, direct("444"), Ignore)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.DirectPolicy), accessconfig.Open)
	verdict(t, a, cfg, direct("444"), Allow)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.DirectPolicy), accessconfig.Disabled)
	verdict(t, a, cfg, direct("111"), Ignore)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.DirectPolicy), nil)
	// The list every app shares, a star, and the switches that let everyone in
	set(t, cfg, accessconfig.AllowedUsers, []string{"555"})
	verdict(t, a, cfg, direct("555"), Allow)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), []string{"*"})
	verdict(t, a, cfg, direct("666"), Allow)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), nil)
	set(t, cfg, accessconfig.AllowedUsers, nil)
	set(t, cfg, accessconfig.AllowAll, true)
	verdict(t, a, cfg, direct("666"), Allow)
	set(t, cfg, accessconfig.AllowAll, false)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowEveryone), true)
	verdict(t, a, cfg, group("666"), Ignore)
	named := group("666")
	named.Mentioned = true
	verdict(t, a, cfg, named, Allow)
	// Someone blocked is never answered, whatever lets them in
	set(t, cfg, accessconfig.Of(telegram, accessconfig.BlockFrom), []string{"666"})
	verdict(t, a, cfg, direct("666"), Ignore)
	set(t, cfg, accessconfig.BlockedUsers, []string{"777"})
	verdict(t, a, cfg, direct("777"), Ignore)
}

func TestVariablesSetLists(t *testing.T) {
	a, cfg, _, _ := setup(t)
	t.Setenv("TELEGRAM_ALLOWED_USERS", "111, 222")
	t.Setenv("GATEWAY_ALLOWED_USERS", `["333"]`)
	for _, user := range []string{"111", "222", "333"} {
		verdict(t, a, cfg, direct(user), Allow)
	}
	verdict(t, a, cfg, direct("444"), Ignore)
	t.Setenv("TELEGRAM_ALLOW_ALL_USERS", "yes")
	verdict(t, a, cfg, direct("444"), Allow)
}

func TestStrangersChoice(t *testing.T) {
	a, cfg, c, told := setup(t)
	set(t, cfg, accessconfig.Strangers, accessconfig.Decline)
	if got := verdict(t, a, cfg, direct("1"), Refuse); got.Reply != accessconfig.DefaultDecline {
		t.Fatalf("reply %q", got.Reply)
	}
	verdict(t, a, cfg, direct("1"), Ignore)
	c.pass(25 * time.Hour)
	set(t, cfg, accessconfig.DeclineMessage, "Not for you.")
	if got := verdict(t, a, cfg, direct("1"), Refuse); got.Reply != "Not for you." {
		t.Fatalf("reply %q", got.Reply)
	}
	if len(*told) != 1 || !strings.Contains((*told)[0], "was declined") {
		t.Fatalf("told %q", *told)
	}
	// The app's own choice wins over the shared one, and an app that never answers strangers on its own stays quiet
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AppStrangers), accessconfig.Pair)
	verdict(t, a, cfg, direct("2"), Pair)
	set(t, cfg, accessconfig.Strangers, accessconfig.Pair)
	verdict(t, a, cfg, Request{Platform: "email", Chat: "x@y.z", Kind: Direct, User: "x@y.z"}, Ignore)
	set(t, cfg, accessconfig.Notify, false)
	before := len(*told)
	verdict(t, a, cfg, Request{Platform: "email", Chat: "q@y.z", Kind: Direct, User: "q@y.z"}, Ignore)
	if len(*told) != before {
		t.Fatalf("told with telling off: %q", (*told)[before:])
	}
	// A sender nothing is known of never gets a code, nor one known by a handle alone, nor does a message of no app
	verdict(t, a, cfg, Request{Platform: "telegram", Chat: "9", Kind: Direct}, Ignore)
	verdict(t, a, cfg, Request{Platform: "telegram", Chat: "9", Kind: Direct, Aliases: []string{"@nine"}}, Ignore)
	verdict(t, a, cfg, Request{Chat: "9", Kind: Direct, User: "9"}, Ignore)
}

func TestGroups(t *testing.T) {
	a, cfg, _, _ := setup(t)
	key := func(name string) string { return accessconfig.Of(telegram, name) }
	named := func(user string) Request {
		request := group(user)
		request.Mentioned = true
		return request
	}
	// A stranger in a group gets nothing, never a code
	verdict(t, a, cfg, named("1"), Ignore)
	if pending, _ := a.Pending(cfg); len(pending) != 0 {
		t.Fatalf("a group gave a code: %+v", pending)
	}
	set(t, cfg, key(accessconfig.GroupAllowFrom), []string{"1"})
	verdict(t, a, cfg, named("1"), Allow)
	verdict(t, a, cfg, direct("1"), Ignore)
	// An open chat lets everyone in, by its id or one of its names
	set(t, cfg, key(accessconfig.OpenChats), []string{"-100200"})
	verdict(t, a, cfg, named("2"), Allow)
	set(t, cfg, key(accessconfig.OpenChats), []string{"#Family"})
	titled := named("2")
	titled.ChatAliases = []string{"family"}
	verdict(t, a, cfg, titled, Allow)
	verdict(t, a, cfg, named("2"), Ignore)
	set(t, cfg, key(accessconfig.OpenChats), nil)
	set(t, cfg, key(accessconfig.GroupPolicy), accessconfig.Open)
	verdict(t, a, cfg, named("2"), Allow)
	set(t, cfg, key(accessconfig.GroupPolicy), accessconfig.Disabled)
	verdict(t, a, cfg, named("1"), Ignore)
	set(t, cfg, key(accessconfig.GroupPolicy), nil)
	// Naming the bot: free chats and topics, chats that always need it, words that count
	verdict(t, a, cfg, group("1"), Ignore)
	set(t, cfg, key(accessconfig.FreeChats), []string{"-100200"})
	verdict(t, a, cfg, group("1"), Allow)
	set(t, cfg, key(accessconfig.MentionChats), []string{"-100200"})
	verdict(t, a, cfg, group("1"), Ignore)
	set(t, cfg, key(accessconfig.MentionChats), nil)
	set(t, cfg, key(accessconfig.FreeChats), nil)
	topic := group("1")
	topic.Thread = "7"
	set(t, cfg, key(accessconfig.FreeTopics), []string{"-100200:7"})
	verdict(t, a, cfg, topic, Allow)
	set(t, cfg, key(accessconfig.FreeTopics), nil)
	verdict(t, a, cfg, topic, Ignore)
	set(t, cfg, key(accessconfig.MentionWords), []string{`hey\s+bot`, `(`})
	worded := group("1")
	worded.Text = "Hey  Bot, are you there?"
	verdict(t, a, cfg, worded, Allow)
	set(t, cfg, key(accessconfig.RequireMention), false)
	verdict(t, a, cfg, group("1"), Allow)
	set(t, cfg, key(accessconfig.RequireMention), true)
	// The chats and topics answered in, and the ones never read
	set(t, cfg, key(accessconfig.AllowedChats), []string{"-100999"})
	verdict(t, a, cfg, named("1"), Ignore)
	set(t, cfg, key(accessconfig.Guests), true)
	verdict(t, a, cfg, named("1"), Allow)
	verdict(t, a, cfg, group("1"), Ignore)
	set(t, cfg, key(accessconfig.AllowedChats), nil)
	set(t, cfg, key(accessconfig.AllowedTopics), []string{"8"})
	named7 := named("1")
	named7.Thread = "7"
	verdict(t, a, cfg, named7, Ignore)
	verdict(t, a, cfg, named("1"), Ignore)
	set(t, cfg, key(accessconfig.AllowedTopics), nil)
	set(t, cfg, key(accessconfig.IgnoredTopics), []string{"-100200:7"})
	verdict(t, a, cfg, named7, Ignore)
	set(t, cfg, key(accessconfig.IgnoredTopics), nil)
	set(t, cfg, key(accessconfig.IgnoredChats), []string{"-100200"})
	verdict(t, a, cfg, named("1"), Ignore)
	set(t, cfg, key(accessconfig.IgnoredChats), nil)
	// A message for other bots is theirs
	others := group("1")
	others.Others = true
	set(t, cfg, key(accessconfig.RequireMention), false)
	verdict(t, a, cfg, others, Ignore)
	set(t, cfg, key(accessconfig.RequireMention), true)
	// A role lets its holders in
	set(t, cfg, key(accessconfig.AllowedRoles), []string{"Admins", "42"})
	holder := named("3")
	holder.Roles = []string{"7", "admins"}
	verdict(t, a, cfg, holder, Allow)
	holder.Roles = []string{"7"}
	verdict(t, a, cfg, holder, Ignore)
}

func TestAppsThatLetInOnlyWhoMayWrite(t *testing.T) {
	a, cfg, _, _ := setup(t)
	relay := gatewayconfig.Platform("relay")
	stranger := Request{Platform: "relay", Chat: "room", Kind: Direct, User: "u1", Trusted: true}
	verdict(t, a, cfg, stranger, Allow)
	if pending, _ := a.Pending(cfg); len(pending) != 0 {
		t.Fatalf("a code was given: %+v", pending)
	}
	// What the profile shuts out and where the bot answers still hold there
	set(t, cfg, accessconfig.Of(relay, accessconfig.BlockFrom), []string{"u1"})
	verdict(t, a, cfg, stranger, Ignore)
	set(t, cfg, accessconfig.Of(relay, accessconfig.BlockFrom), nil)
	several := stranger
	several.Kind = Group
	verdict(t, a, cfg, several, Ignore)
	several.Mentioned = true
	verdict(t, a, cfg, several, Allow)
	set(t, cfg, accessconfig.Of(relay, accessconfig.IgnoredChats), []string{"room"})
	verdict(t, a, cfg, several, Ignore)
	// Its settings list nobody to let in
	for _, setting := range Settings(relay, relayed) {
		switch setting.Key {
		case accessconfig.Of(relay, accessconfig.AllowFrom), accessconfig.Of(relay, accessconfig.DirectPolicy),
			accessconfig.Of(relay, accessconfig.GroupAllowFrom), accessconfig.Of(relay, accessconfig.AllowedRoles):
			t.Errorf("a trusted app lists %s", setting.Key)
		case accessconfig.Of(relay, accessconfig.ChatRules):
			for _, field := range setting.Entry.Fields {
				if field.Key == accessconfig.RuleAllowFrom {
					t.Errorf("rules of a chat of a trusted app list people: %+v", field)
				}
			}
			if last := setting.Entry.Fields[len(setting.Entry.Fields)-1]; last.Key != accessconfig.RuleMention {
				t.Errorf("rules of a chat of a trusted app end with %s", last.Key)
			}
		}
	}
}

func TestChatRules(t *testing.T) {
	a, cfg, _, _ := setup(t)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.ChatRules), map[string]any{
		"-100200": map[string]any{accessconfig.RuleAllowFrom: []any{"5"}, accessconfig.RuleMention: accessconfig.Never},
		"*":       map[string]any{accessconfig.RuleAllowFrom: []any{"6"}},
	})
	verdict(t, a, cfg, group("5"), Allow)
	verdict(t, a, cfg, group("6"), Ignore)
	elsewhere := group("6")
	elsewhere.Chat, elsewhere.Mentioned = "-100300", true
	verdict(t, a, cfg, elsewhere, Allow)
	elsewhere.User = "5"
	verdict(t, a, cfg, elsewhere, Ignore)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.RequireMention), false)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.ChatRules), map[string]any{
		"-100200": map[string]any{accessconfig.RuleAllowFrom: []any{"5"}, accessconfig.RuleMention: accessconfig.Always},
	})
	if got := verdict(t, a, cfg, group("5"), Ignore); !got.Unaddressed {
		t.Fatalf("decision %+v", got)
	}
}

func TestWhatChatsAreToldAndLoad(t *testing.T) {
	a, cfg, _, _ := setup(t)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.ChatRules), map[string]any{
		"*":          map[string]any{accessconfig.RuleInstructions: " Be brief. ", accessconfig.RuleSilence: accessconfig.MayNot},
		"-100200":    map[string]any{accessconfig.RuleSkills: []any{"notes", "trips"}, accessconfig.RuleModel: "small", accessconfig.RuleProvider: "local"},
		"-100200:7":  map[string]any{accessconfig.RuleInstructions: "Only the trip is talked of here.", accessconfig.RuleSilence: "ALLOW"},
		"9":          map[string]any{accessconfig.RuleSkills: "cooking"},
		"Book club":  map[string]any{accessconfig.RuleInstructions: "Talk of books.", accessconfig.RuleSilence: "sometimes"},
		"-100300:11": map[string]any{accessconfig.RuleModel: "large"},
	})
	for _, c := range []struct {
		chat, thread, title string
		want                ChatRules
	}{
		// A chat with no rule of its own follows the star, and one with rules takes from the star what its own leave out
		{"5", "", "", ChatRules{Instructions: "Be brief.", Silence: accessconfig.MayNot}},
		{"-100200", "", "", ChatRules{Instructions: "Be brief.", Skills: []string{"notes", "trips"}, Provider: "local", Model: "small",
			Silence: accessconfig.MayNot}},
		// A topic takes what its chat says and lays its own over it, named with its chat or alone
		{"-100200", "7", "", ChatRules{Instructions: "Only the trip is talked of here.", Skills: []string{"notes", "trips"}, Provider: "local",
			Model: "small", Silence: accessconfig.May}},
		{"-100200", "9", "", ChatRules{Instructions: "Be brief.", Skills: []string{"cooking"}, Provider: "local", Model: "small",
			Silence: accessconfig.MayNot}},
		{"-100300", "11", "", ChatRules{Instructions: "Be brief.", Model: "large", Silence: accessconfig.MayNot}},
		{"-100300", "12", "", ChatRules{Instructions: "Be brief.", Silence: accessconfig.MayNot}},
		// A chat is known by what the app calls it too, and a choice that is none of the choices says nothing
		{"-100400", "", "book club", ChatRules{Instructions: "Talk of books.", Silence: accessconfig.MayNot}},
	} {
		got := a.Rules(cfg, "Telegram", c.chat, c.thread, c.title)
		if got.Instructions != c.want.Instructions || !slices.Equal(got.Skills, c.want.Skills) || got.Provider != c.want.Provider ||
			got.Model != c.want.Model || got.Silence != c.want.Silence {
			t.Errorf("rules of %s %s %s: %+v, want %+v", c.chat, c.thread, c.title, got, c.want)
		}
	}
	if got := a.Rules(cfg, "no such app", "5", ""); got.Instructions != "" || got.Skills != nil {
		t.Fatalf("rules of an app the profile has not: %+v", got)
	}
	// What lets people in is laid over the same way: the topic's people are let in there, the chat's elsewhere in it
	set(t, cfg, accessconfig.Of(telegram, accessconfig.ChatRules), map[string]any{
		"-100200":   map[string]any{accessconfig.RuleAllowFrom: []any{"5"}, accessconfig.RuleMention: accessconfig.Never},
		"-100200:7": map[string]any{accessconfig.RuleAllowFrom: []any{"6"}},
	})
	inTopic := group("6")
	inTopic.Thread = "7"
	if got := verdict(t, a, cfg, inTopic, Allow); got.Named {
		t.Fatalf("a message that did not name the bot: %+v", got)
	}
	verdict(t, a, cfg, group("6"), Ignore)
	named := group("5")
	named.Mentioned = true
	if got := verdict(t, a, cfg, named, Allow); !got.Named {
		t.Fatalf("a message that named the bot: %+v", got)
	}
	if got := verdict(t, a, cfg, Request{Platform: "telegram", Chat: "1", Kind: Direct, User: "1", Trusted: true}, Allow); !got.Named {
		t.Fatalf("a message written to the bot alone: %+v", got)
	}
}

func TestThreadsTheBotTakesPartIn(t *testing.T) {
	a, cfg, _, _ := setup(t)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), []string{"1"})
	inThread := group("1")
	inThread.Thread = "t1"
	verdict(t, a, cfg, inThread, Ignore)
	named := inThread
	named.Mentioned = true
	verdict(t, a, cfg, named, Allow)
	// Once the bot was named there the thread needs it no more, in another icebath of the profile too
	verdict(t, a, cfg, inThread, Allow)
	other := New(cfg)
	other.now = a.now
	verdict(t, other, cfg, inThread, Allow)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.ThreadMention), true)
	verdict(t, a, cfg, inThread, Ignore)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.ThreadMention), false)
	// The host says so when the bot answers into a thread, and the app when it knows
	elsewhere := group("1")
	elsewhere.Thread = "t2"
	verdict(t, a, cfg, elsewhere, Ignore)
	a.Engage(context.Background(), cfg, "telegram", elsewhere.Chat, "t2")
	verdict(t, a, cfg, elsewhere, Allow)
	elsewhere.Thread, elsewhere.Joined = "t3", true
	verdict(t, a, cfg, elsewhere, Allow)
}

func TestBots(t *testing.T) {
	a, cfg, c, _ := setup(t)
	bot := Request{Platform: "telegram", Chat: "-100200", Kind: Group, User: "900", Bot: true}
	verdict(t, a, cfg, bot, Ignore)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowBots), accessconfig.BotsMentions)
	verdict(t, a, cfg, bot, Ignore)
	bot.Mentioned = true
	verdict(t, a, cfg, bot, Allow)
	// A bot is never given a pairing code, and one that writes directly is taken as naming the bot
	alone := Request{Platform: "telegram", Chat: "900", Kind: Direct, User: "900", Bot: true}
	verdict(t, a, cfg, alone, Allow)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowBots), accessconfig.BotsNone)
	verdict(t, a, cfg, alone, Ignore)
	if pending, _ := a.Pending(cfg); len(pending) != 0 {
		t.Fatalf("a bot was given a code: %+v", pending)
	}
	// A bot a list names is answered though bots are not, and what lets everyone in lets no bot in
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), []string{"*"})
	verdict(t, a, cfg, alone, Ignore)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowEveryone), true)
	verdict(t, a, cfg, alone, Ignore)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), []string{"900"})
	verdict(t, a, cfg, alone, Allow)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), nil)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowEveryone), false)
	// Bots that keep writing trip the guard, which leaves the chat alone for the pause and no other chat
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowBots), accessconfig.BotsAll)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.RequireMention), false)
	set(t, cfg, accessconfig.BotLoopEvents, 3)
	bot.Chat = "-100400"
	for range 3 {
		verdict(t, a, cfg, bot, Allow)
		c.pass(time.Second)
	}
	verdict(t, a, cfg, bot, Ignore)
	elsewhere := bot
	elsewhere.Chat = "-100300"
	verdict(t, a, cfg, elsewhere, Allow)
	c.pass(9 * time.Minute)
	verdict(t, a, cfg, bot, Ignore)
	c.pass(2 * time.Minute)
	verdict(t, a, cfg, bot, Allow)
	set(t, cfg, accessconfig.BotLoopGuard, false)
	for range 10 {
		verdict(t, a, cfg, bot, Allow)
	}
}

func TestPeopleAreManaged(t *testing.T) {
	a, cfg, _, _ := setup(t)
	ctx := context.Background()
	if _, err := a.Add(ctx, cfg, "nowhere", "1", ""); err == nil {
		t.Fatal("a person was added on an app there is none of")
	}
	if _, err := a.Add(ctx, cfg, "telegram", " ", ""); err == nil {
		t.Fatal("a person was added without an id")
	}
	// Adding someone who waits on a code takes the code away and keeps what was known of them
	waits := direct("1")
	waits.Aliases = []string{"@ann"}
	verdict(t, a, cfg, waits, Pair)
	person, err := a.Add(ctx, cfg, "Telegram", "1", "")
	if err != nil || person.Name != "Ann" || !slices.Equal(person.Aliases, []string{"@ann"}) {
		t.Fatalf("added %+v, %v", person, err)
	}
	if pending, _ := a.Pending(cfg); len(pending) != 0 {
		t.Fatalf("still pending %+v", pending)
	}
	verdict(t, a, cfg, direct("1"), Allow)
	// A revoke takes them out of the people approved and out of the app's lists, and says what still lets them in
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), []string{"@Ann", "2"})
	set(t, cfg, accessconfig.AllowedUsers, []string{"1"})
	revoked, err := a.Revoke(ctx, cfg, "telegram", "1")
	if err != nil || revoked.Person.Name != "Ann" || !slices.Equal(revoked.Settings, []string{"Allowed people"}) ||
		!strings.Contains(revoked.Still, "every chat app") {
		t.Fatalf("revoked %+v, %v", revoked, err)
	}
	if left := cfg.GetStringSlice(accessconfig.Of(telegram, accessconfig.AllowFrom)); !slices.Equal(left, []string{"2"}) {
		t.Fatalf("the list holds %v", left)
	}
	set(t, cfg, accessconfig.AllowedUsers, nil)
	verdict(t, a, cfg, direct("1"), Ignore)
	if _, err := a.Revoke(ctx, cfg, "telegram", "1"); err == nil {
		t.Fatal("someone not let in was revoked")
	}
	// Denying a request with a block shuts its sender out, until they are taken out of those blocked
	verdict(t, a, cfg, direct("3"), Ignore)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), nil)
	verdict(t, a, cfg, direct("3"), Pair)
	pending, _ := a.Pending(cfg)
	if len(pending) != 1 {
		t.Fatalf("pending %+v", pending)
	}
	if _, err := a.Deny(ctx, cfg, "telegram", pending[0].ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Deny(ctx, cfg, "telegram", pending[0].ID, false); err == nil {
		t.Fatal("a request was denied twice")
	}
	set(t, cfg, accessconfig.Of(telegram, accessconfig.DirectPolicy), accessconfig.Open)
	verdict(t, a, cfg, direct("3"), Ignore)
	if _, blocked, _ := a.People(cfg); len(blocked) != 1 || blocked[0].User != "3" {
		t.Fatalf("blocked %+v", blocked)
	}
	if _, err := a.Unblock(ctx, cfg, "telegram", "3"); err != nil {
		t.Fatal(err)
	}
	verdict(t, a, cfg, direct("3"), Allow)
	if _, err := a.Unblock(ctx, cfg, "telegram", "3"); err == nil {
		t.Fatal("someone not blocked was unblocked")
	}
	// Blocking someone approved takes the approval, and approving someone blocked takes the block
	set(t, cfg, accessconfig.Of(telegram, accessconfig.DirectPolicy), nil)
	if _, err := a.Add(ctx, cfg, "telegram", "4", "Dee"); err != nil {
		t.Fatal(err)
	}
	if blocked, err := a.Block(ctx, cfg, "telegram", "4", ""); err != nil || blocked.Name != "Dee" {
		t.Fatalf("blocked %+v, %v", blocked, err)
	}
	approved, blocked, _ := a.People(cfg)
	if len(approved) != 0 || len(blocked) != 1 {
		t.Fatalf("people %+v %+v", approved, blocked)
	}
	if _, err := a.Add(ctx, cfg, "telegram", "4", "Dee"); err != nil {
		t.Fatal(err)
	}
	if approved, blocked, _ = a.People(cfg); len(approved) != 1 || len(blocked) != 0 {
		t.Fatalf("people %+v %+v", approved, blocked)
	}
	// Clearing lets every code that waits go
	set(t, cfg, accessconfig.MaxPending, 5)
	for _, user := range []string{"11", "12", "13"} {
		verdict(t, a, cfg, direct(user), Pair)
	}
	if cleared, err := a.Clear(ctx, cfg, ""); err != nil || cleared != 3 {
		t.Fatalf("cleared %d, %v", cleared, err)
	}
}

func TestTwoIcebathsShareTheFiles(t *testing.T) {
	a, cfg, _, _ := setup(t)
	b := New(cfg)
	b.now = a.now
	ctx := context.Background()
	given := code(t, verdict(t, a, cfg, direct("1"), Pair).Reply)
	verdict(t, b, cfg, direct("1"), Ignore)
	if _, err := b.Redeem(ctx, cfg, given); err != nil {
		t.Fatal(err)
	}
	verdict(t, a, cfg, direct("1"), Allow)
	if _, err := a.Revoke(ctx, cfg, "telegram", "1"); err != nil {
		t.Fatal(err)
	}
	verdict(t, b, cfg, direct("1"), Ignore)
	// The files are the person's alone, and one that does not read lets nobody in and is left as it is
	path := filepath.Join(Folder(cfg), peopleFile)
	if _, err := a.Add(ctx, cfg, "telegram", "2", ""); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", info, err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	set(t, cfg, accessconfig.Of(telegram, accessconfig.DirectPolicy), accessconfig.Allowlist)
	verdict(t, a, cfg, direct("2"), Ignore)
	if _, err := a.Add(ctx, cfg, "telegram", "3", ""); err == nil || !strings.Contains(err.Error(), "can't be read") {
		t.Fatalf("a change over a file that does not read: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "{not json" {
		t.Fatalf("the file was replaced by %q", data)
	}
}

func TestSummary(t *testing.T) {
	a, cfg, _, _ := setup(t)
	key := func(name string) string { return accessconfig.Of(telegram, name) }
	for _, step := range []struct {
		key   string
		value any
		want  string
	}{
		{"", nil, "Strangers get a pairing code."},
		{key(accessconfig.AllowFrom), []string{"1"}, "Only the people let in are answered."},
		{accessconfig.Strangers, accessconfig.Decline, "Strangers are declined."},
		{key(accessconfig.DirectPolicy), accessconfig.Open, "Anyone may write."},
		{key(accessconfig.DirectPolicy), accessconfig.Disabled, "Direct chats are off."},
	} {
		if step.key != "" {
			set(t, cfg, step.key, step.value)
		}
		if got := a.Summary(cfg, "telegram"); got != step.want {
			t.Errorf("after %s: %q, want %q", step.key, got, step.want)
		}
	}
}

func TestProfilesMadeFromAnother(t *testing.T) {
	a, cfg, _, _ := setup(t)
	ctx := context.Background()
	if _, err := a.Add(ctx, cfg, "telegram", "1", "Ann"); err != nil {
		t.Fatal(err)
	}
	verdict(t, a, cfg, direct("2"), Pair)
	for _, name := range []string{"with", "without", "whole"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A copy of every file comes with the folder, the others with none
	if err := os.CopyFS(filepath.Join(cfg.ProfileDir("whole"), folder), os.DirFS(Folder(cfg))); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(cfg.ProfileDir("without"), folder), os.DirFS(Folder(cfg))); err != nil {
		t.Fatal(err)
	}
	lines, err := a.Made(profile.Making{Profile: "with", Source: "default", Channels: true})
	if err != nil || len(lines) != 1 {
		t.Fatalf("made %q, %v", lines, err)
	}
	if _, err := a.Made(profile.Making{Profile: "whole", Source: "default", All: true, Channels: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Made(profile.Making{Profile: "without", Source: "default", All: true}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"with", "whole"} {
		approved, _, err := a.People(cfg.In(name))
		if err != nil || len(approved) != 1 || approved[0].User != "1" {
			t.Fatalf("%s: people %+v, %v", name, approved, err)
		}
		if pending, _ := a.Pending(cfg.In(name)); len(pending) != 0 {
			t.Fatalf("%s: codes carried over: %+v", name, pending)
		}
	}
	if approved, _, _ := a.People(cfg.In("without")); len(approved) != 0 {
		t.Fatalf("people carried over without the chat apps: %+v", approved)
	}
	if pending, _ := a.Pending(cfg); len(pending) != 1 {
		t.Fatalf("the source lost its codes: %+v", pending)
	}
	// A profile gone takes nothing in memory along, and nothing is written where its folder was
	if err := os.RemoveAll(cfg.ProfileDir("with")); err != nil {
		t.Fatal(err)
	}
	if err := a.Delete("with"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Add(ctx, cfg.In("with"), "telegram", "9", ""); err == nil {
		t.Fatal("a person was added to a profile that is gone")
	}
	verdict(t, a, cfg.In("with"), direct("9"), Ignore)
	if _, err := os.Stat(cfg.ProfileDir("with")); !os.IsNotExist(err) {
		t.Fatalf("the folder of a profile that is gone came back: %v", err)
	}
}

func TestHelpFitsWhateverAnIDLooksLike(t *testing.T) {
	long := Shape{ID: "the address of a person as the app writes it, with the name of the server after a colon, as in @ann:example.org, " +
		"which the page of the person in the app shows under the name"}
	for _, setting := range Settings(telegram, long) {
		if len(setting.Help) > helpLimit {
			t.Errorf("%s: help of %d characters: %q", setting.Key, len(setting.Help), setting.Help)
		}
	}
	if got := tidy("  Ann\n<b>Lee</b>\t@here  "); got != "Ann bLee/b here" {
		t.Errorf("tidy gave %q", got)
	}
}

// The rules the copy of every setting keeps to, as the audit of the settings lists them
func TestSettingsCopy(t *testing.T) {
	_, cfg, _, _ := setup(t)
	banned := regexp.MustCompile(`;|\bits\b|\bbackend|\bsurface|one-shot|oneshot|\bIcebath\b|\bpicture|\bdirector(y|ies)\b|\blog ?in\b|\blogins?\b|` +
		`summaris|\bturns?\b|\bconversation|\bempty\b|\b0 for\b|zero or less|\bunset\b|\bplatform|\bendpoint|\bLLM\b|\(.*\)|\bassistant\b|` +
		`\bTUI\b|\bgateway|[a-z_]+_[a-z_]+`)
	check := func(where, what, text string, limit int, period *bool, words bool) {
		t.Helper()
		if len(text) > limit {
			t.Errorf("%s: %s is %d long, over %d: %q", where, what, len(text), limit, text)
		}
		ends := strings.HasSuffix(text, ".") || strings.HasSuffix(text, "?")
		if period != nil && text != "" && *period != ends {
			t.Errorf("%s: %s ends wrongly: %q", where, what, text)
		}
		if found := banned.FindString(text); words && found != "" {
			t.Errorf("%s: %s holds %q: %q", where, what, found, text)
		}
	}
	yes, no := true, false
	var audit func(section config.Section, where string, settings []config.Setting)
	audit = func(section config.Section, where string, settings []config.Setting) {
		for _, setting := range settings {
			at := where + setting.Key
			check(at, "title", setting.Title, 28, nil, true)
			if len(strings.Fields(setting.Title)) > 4 || setting.Title == "" {
				t.Errorf("%s: title %q", at, setting.Title)
			}
			if strings.HasPrefix(strings.ToLower(setting.Title), strings.ToLower(section.Title)+" ") {
				t.Errorf("%s: title %q repeats the section", at, setting.Title)
			}
			if setting.About == "" {
				t.Errorf("%s: no about", at)
			}
			check(at, "about", setting.About, 90, &yes, true)
			check(at, "help", setting.Help, 200, &yes, true)
			if setting.Options != nil {
				for _, option := range setting.Options() {
					check(at+"="+option.Value, "option title", option.Title, 24, nil, true)
					if option.Title == "" {
						t.Errorf("%s=%s: no title", at, option.Value)
					}
					check(at+"="+option.Value, "option about", option.About, 70, &no, true)
				}
			}
			switch setting.Kind() {
			case config.Number:
				if setting.Counts == "" {
					t.Errorf("%s: a number that counts nothing", at)
				}
			case config.Table:
				if setting.Entry == nil {
					t.Errorf("%s: a table of nothing", at)
				}
			}
			// The default shows its value, and nothing for the empty value of an Empty setting
			defaulted := setting.DefaultValue()
			switch shown := setting.Say(defaulted); {
			case setting.Empty && setting.IsZero(defaulted) && shown != "":
				t.Errorf("%s: an empty default shows %q", at, shown)
			case !setting.IsZero(defaulted) && shown == "", shown == "-1", shown == "—":
				t.Errorf("%s: shows %q", at, shown)
			}
			if setting.Entry != nil {
				audit(section, at+".", setting.Entry.Fields)
			}
		}
	}
	seen := 0
	for _, section := range cfg.Sections() {
		if section.Key != accessconfig.Key && section.Parent != gatewayconfig.Key {
			continue
		}
		seen++
		if section.Key == accessconfig.Key {
			check(section.Key, "section title", section.Title, 24, nil, true)
			check(section.Key, "section about", section.About, 60, &no, true)
			if len(strings.Fields(section.Title)) > 3 || section.Into != gatewayconfig.Key {
				t.Errorf("section %+v", section)
			}
		}
		audit(section, "", section.Settings)
	}
	if seen != 4 {
		t.Fatalf("%d sections audited", seen)
	}
}

// The lists of people let in are shown as the settings write them, ${NAME} and all, while who is let in is read from the variables
func TestListsAreShownAsWritten(t *testing.T) {
	a, cfg, _, _ := setup(t)
	t.Setenv("ICEBATH_TEST_FRIEND", "111")
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), []string{"${ICEBATH_TEST_FRIEND}", "222"})
	set(t, cfg, accessconfig.AllowedUsers, []string{"${ICEBATH_TEST_FRIEND}"})
	verdict(t, a, cfg, direct("111"), Allow)
	if got := a.Listed(cfg, "telegram"); !slices.Equal(got, []string{"${ICEBATH_TEST_FRIEND}", "222"}) {
		t.Fatalf("the app's lists show %q", got)
	}
	if got := a.Shared(cfg); !slices.Equal(got, []string{"${ICEBATH_TEST_FRIEND}"}) {
		t.Fatalf("the shared list shows %q", got)
	}
}
