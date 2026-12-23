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

	"github.com/lotekrelay/icebath/v2/internal/config"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// full defines a chat app Shape with all access capabilities enabled.
var full = Shape{Env: "TELEGRAM", Groups: true, Mentions: true, Bots: true, Roles: true, ID: "a number, such as 123456789"}

// relayed defines a trusted chat app Shape that enforces access control externally.
var relayed = Shape{Env: "RELAY", Groups: true, Mentions: true, Bots: true, Trusted: true}

// telegram is the config section key used across tests.
var telegram = gatewayconfig.Platform("telegram")

// clock provides a manually controlled time source for tests.
type clock struct {
	at time.Time
}

func (c *clock) now() time.Time { return c.at }

func (c *clock) pass(length time.Duration) { c.at = c.at.Add(length) }

// setup creates a config and Access instance with Telegram, Email, and Relay apps registered.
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

// direct constructs a Telegram direct-message Request.
func direct(user string) Request {
	return Request{Platform: "telegram", Chat: user, Kind: Direct, User: user, Name: "Ann"}
}

// group constructs a Telegram group-message Request.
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

// codeIn extracts an 8-character pairing code from a pairing reply.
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
			t.Errorf("%q and %q should match, forms %v and %v", pair[0], pair[1], forms(pair[0]), forms(pair[1]))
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
		t.Error("whitespace-only input produced forms")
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
	if len(*told) != 1 || !strings.Contains((*told)[0], "Ann (111) messaged you on Telegram") {
		t.Fatalf("told %q", *told)
	}
	// A quick repeat is throttled; after the interval a new code replaces the old one.
	c.pass(time.Minute)
	verdict(t, a, cfg, direct("111"), Ignore)
	c.pass(10 * time.Minute)
	again := code(t, verdict(t, a, cfg, direct("111"), Pair).Reply)
	if again == given {
		t.Fatal("duplicate pairing code returned")
	}
	pending, err := a.Pending(cfg)
	if err != nil || len(pending) != 1 || pending[0].User != "111" || pending[0].Platform != "telegram" || pending[0].Name != "Ann" {
		t.Fatalf("pending %+v, %v", pending, err)
	}
	if _, err := a.Redeem(ctx, cfg, given); err == nil {
		t.Fatal("superseded pairing code remained redeemable")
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
	if len(posted) != 1 || !strings.HasPrefix(posted[0], "telegram 111 You have been approved.") {
		t.Fatalf("posted %q", posted)
	}
	verdict(t, a, cfg, direct("111"), Allow)
	// Approved users must still mention the bot in groups unless configured otherwise.
	asked := group("111")
	if got := verdict(t, a, cfg, asked, Ignore); !got.Unaddressed {
		t.Fatalf("unmentioned message from approved user = %+v", got)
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
	// Unconnected instance queues approval confirmations for the connected host process.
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
	// Undelivered approval confirmations expire after one hour.
	c.pass(61 * time.Minute)
	connected.Greet(ctx, cfg)
	if held, err := load[waiting](a.store(cfg), waitingFile); err != nil || len(held.Welcomes) != 0 {
		t.Fatalf("stale welcome notices left: %+v, %v", held.Welcomes, err)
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
	// A fourth request exceeds capacity: refused once, then ignored until slots expire.
	if got := verdict(t, a, cfg, direct("4"), Refuse); got.Reply != busy {
		t.Fatalf("reply %q", got.Reply)
	}
	verdict(t, a, cfg, direct("4"), Ignore)
	c.pass(61 * time.Minute)
	if pending, _ := a.Pending(cfg); len(pending) != 0 {
		t.Fatalf("expired codes still pending: %+v", pending)
	}
	if _, err := a.Redeem(ctx, cfg, first); err == nil {
		t.Fatal("expired pairing code remained redeemable")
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
			t.Fatal("invalid pairing code accepted")
		}
		if last := i == accessconfig.DefaultFailures-1; last != strings.Contains(err.Error(), "locked for") {
			t.Fatalf("try %d: %v", i, err)
		}
	}
	if _, err := a.Redeem(ctx, cfg, given); err == nil || !strings.Contains(err.Error(), "locked for") {
		t.Fatalf("valid code accepted during lockout: %v", err)
	}
	// New pairing requests are refused during lockout, while pending IDs can still be approved.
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
	// Once an allowlist is populated, unknown senders are ignored and reported once.
	verdict(t, a, cfg, direct("333"), Ignore)
	verdict(t, a, cfg, direct("333"), Ignore)
	if len(*told) != 1 || !strings.Contains((*told)[0], "received no reply") {
		t.Fatalf("told %q", *told)
	}
	// Explicit pairing policy overrides the allowlist auto mode.
	set(t, cfg, accessconfig.Of(telegram, accessconfig.DirectPolicy), accessconfig.Pairing)
	verdict(t, a, cfg, direct("333"), Pair)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.DirectPolicy), accessconfig.Allowlist)
	verdict(t, a, cfg, direct("444"), Ignore)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.DirectPolicy), accessconfig.Open)
	verdict(t, a, cfg, direct("444"), Allow)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.DirectPolicy), accessconfig.Disabled)
	verdict(t, a, cfg, direct("111"), Ignore)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.DirectPolicy), nil)
	// Global allowlist, wildcard entries, and allow-all toggles admit users.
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
	// Blocklists take precedence over all allow rules.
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
	// App setting overrides shared default, and apps defaulting to ignore do not issue codes when global defaults change.
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AppStrangers), accessconfig.Pair)
	verdict(t, a, cfg, direct("2"), Pair)
	set(t, cfg, accessconfig.Strangers, accessconfig.Pair)
	verdict(t, a, cfg, Request{Platform: "email", Chat: "x@y.z", Kind: Direct, User: "x@y.z"}, Ignore)
	set(t, cfg, accessconfig.Notify, false)
	before := len(*told)
	verdict(t, a, cfg, Request{Platform: "email", Chat: "q@y.z", Kind: Direct, User: "q@y.z"}, Ignore)
	if len(*told) != before {
		t.Fatalf("unexpected notification when Notify=false: %q", (*told)[before:])
	}
	// Requests without a primary user ID or without a valid platform never receive pairing codes.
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
	// Unapproved users in groups are ignored without pairing codes.
	verdict(t, a, cfg, named("1"), Ignore)
	if pending, _ := a.Pending(cfg); len(pending) != 0 {
		t.Fatalf("group message unexpectedly issued pairing code: %+v", pending)
	}
	set(t, cfg, key(accessconfig.GroupAllowFrom), []string{"1"})
	verdict(t, a, cfg, named("1"), Allow)
	verdict(t, a, cfg, direct("1"), Ignore)
	// Open chats admit all users by chat ID or alias.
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
	// Mention requirements: mention-free chats/topics, always-mention overrides, and regex mention words.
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
	// Chat and topic allowlists and blocklists.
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
	// Messages explicitly mentioning other bots are ignored unless this bot is also mentioned.
	others := group("1")
	others.Others = true
	set(t, cfg, key(accessconfig.RequireMention), false)
	verdict(t, a, cfg, others, Ignore)
	set(t, cfg, key(accessconfig.RequireMention), true)
	// Allowed roles admit matching senders.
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
		t.Fatalf("trusted app issued pairing code: %+v", pending)
	}
	// Blocklists and chat/mention filters still apply on trusted apps.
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
	// Trusted apps omit user allowlist settings.
	for _, setting := range Settings(relay, relayed) {
		switch setting.Key {
		case accessconfig.Of(relay, accessconfig.AllowFrom), accessconfig.Of(relay, accessconfig.DirectPolicy),
			accessconfig.Of(relay, accessconfig.GroupAllowFrom), accessconfig.Of(relay, accessconfig.AllowedRoles):
			t.Errorf("trusted app exposes allowlist setting %s", setting.Key)
		case accessconfig.Of(relay, accessconfig.ChatRules):
			for _, field := range setting.Entry.Fields {
				if field.Key == accessconfig.RuleAllowFrom {
					t.Errorf("trusted app chat rule exposes allowlist field: %+v", field)
				}
			}
			if last := setting.Entry.Fields[len(setting.Entry.Fields)-1]; last.Key != accessconfig.RuleMention {
				t.Errorf("trusted app chat rule fields end with %s, want %s", last.Key, accessconfig.RuleMention)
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
		// Default chats inherit "*" rules; chats with rules inherit unset fields from "*".
		{"5", "", "", ChatRules{Instructions: "Be brief.", Silence: accessconfig.MayNot}},
		{"-100200", "", "", ChatRules{Instructions: "Be brief.", Skills: []string{"notes", "trips"}, Provider: "local", Model: "small",
			Silence: accessconfig.MayNot}},
		// Topic rules layer on top of chat rules, keyed by "<chat>:<topic>" or bare topic ID.
		{"-100200", "7", "", ChatRules{Instructions: "Only the trip is talked of here.", Skills: []string{"notes", "trips"}, Provider: "local",
			Model: "small", Silence: accessconfig.May}},
		{"-100200", "9", "", ChatRules{Instructions: "Be brief.", Skills: []string{"cooking"}, Provider: "local", Model: "small",
			Silence: accessconfig.MayNot}},
		{"-100300", "11", "", ChatRules{Instructions: "Be brief.", Model: "large", Silence: accessconfig.MayNot}},
		{"-100300", "12", "", ChatRules{Instructions: "Be brief.", Silence: accessconfig.MayNot}},
		// Chat aliases match rules, and unrecognized enum values fall back to inherited values.
		{"-100400", "", "book club", ChatRules{Instructions: "Talk of books.", Silence: accessconfig.MayNot}},
	} {
		got := a.Rules(cfg, "Telegram", c.chat, c.thread, c.title)
		if got.Instructions != c.want.Instructions || !slices.Equal(got.Skills, c.want.Skills) || got.Provider != c.want.Provider ||
			got.Model != c.want.Model || got.Silence != c.want.Silence {
			t.Errorf("rules for %s %s %s: %+v, want %+v", c.chat, c.thread, c.title, got, c.want)
		}
	}
	if got := a.Rules(cfg, "no such app", "5", ""); got.Instructions != "" || got.Skills != nil {
		t.Fatalf("expected empty rules for unknown app, got %+v", got)
	}
	// Topic-specific allowlists layer over chat allowlists without widening parent chat access.
	set(t, cfg, accessconfig.Of(telegram, accessconfig.ChatRules), map[string]any{
		"-100200":   map[string]any{accessconfig.RuleAllowFrom: []any{"5"}, accessconfig.RuleMention: accessconfig.Never},
		"-100200:7": map[string]any{accessconfig.RuleAllowFrom: []any{"6"}},
	})
	inTopic := group("6")
	inTopic.Thread = "7"
	if got := verdict(t, a, cfg, inTopic, Allow); got.Named {
		t.Fatalf("unmentioned message unexpectedly marked Named: %+v", got)
	}
	verdict(t, a, cfg, group("6"), Ignore)
	named := group("5")
	named.Mentioned = true
	if got := verdict(t, a, cfg, named, Allow); !got.Named {
		t.Fatalf("mentioned message missing Named=true: %+v", got)
	}
	if got := verdict(t, a, cfg, Request{Platform: "telegram", Chat: "1", Kind: Direct, User: "1", Trusted: true}, Allow); !got.Named {
		t.Fatalf("direct message missing Named=true: %+v", got)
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
	// Subsequent messages in an engaged thread require no mention across instances.
	verdict(t, a, cfg, inThread, Allow)
	other := New(cfg)
	other.now = a.now
	verdict(t, other, cfg, inThread, Allow)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.ThreadMention), true)
	verdict(t, a, cfg, inThread, Ignore)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.ThreadMention), false)
	// Explicit Engage or platform-reported Joined flag also exempts the thread.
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
	// Bots never receive pairing codes; direct bot messages count as mentioned.
	alone := Request{Platform: "telegram", Chat: "900", Kind: Direct, User: "900", Bot: true}
	verdict(t, a, cfg, alone, Allow)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowBots), accessconfig.BotsNone)
	verdict(t, a, cfg, alone, Ignore)
	if pending, _ := a.Pending(cfg); len(pending) != 0 {
		t.Fatalf("bot message issued pairing code: %+v", pending)
	}
	// Explicitly allowlisted bots are admitted; wildcards and allow-all toggles do not admit bots.
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), []string{"*"})
	verdict(t, a, cfg, alone, Ignore)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowEveryone), true)
	verdict(t, a, cfg, alone, Ignore)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), []string{"900"})
	verdict(t, a, cfg, alone, Allow)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), nil)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowEveryone), false)
	// Bot loop guard isolates only the offending chat during cooldown.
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
		t.Fatal("added user on unknown chat app")
	}
	if _, err := a.Add(ctx, cfg, "telegram", " ", ""); err == nil {
		t.Fatal("added user without user ID")
	}
	// Adding a user clears their pending pairing code and preserves collected metadata.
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
	// Revoke removes approvals and writable app lists, reporting modified settings and remaining global access.
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), []string{"@Ann", "2"})
	set(t, cfg, accessconfig.AllowedUsers, []string{"1"})
	_, listed, ok := cfg.Setting(accessconfig.Of(telegram, accessconfig.AllowFrom))
	if !ok {
		t.Fatal("missing AllowFrom setting definition")
	}
	revoked, err := a.Revoke(ctx, cfg, "telegram", "1")
	if err != nil || revoked.Person.Name != "Ann" || !slices.Equal(revoked.Settings, []string{listed.Title}) || revoked.Still == "" {
		t.Fatalf("revoked %+v, %v", revoked, err)
	}
	if left := cfg.GetStringSlice(accessconfig.Of(telegram, accessconfig.AllowFrom)); !slices.Equal(left, []string{"2"}) {
		t.Fatalf("remaining allowlist %v, want [2]", left)
	}
	verdict(t, a, cfg, direct("1"), Allow)
	set(t, cfg, accessconfig.AllowedUsers, nil)
	verdict(t, a, cfg, direct("1"), Ignore)
	if _, err := a.Revoke(ctx, cfg, "telegram", "1"); err == nil {
		t.Fatal("revoking unknown user succeeded")
	}
	// Denying a pending request with block=true keeps the user blocked until Unblock.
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
		t.Fatal("duplicate Deny succeeded")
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
		t.Fatal("unblocking non-blocked user succeeded")
	}
	// Block supersedes approval, and Add supersedes block.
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
	// Clear removes all pending pairing codes.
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
	// Stored files use 0600 permissions; unreadable JSON fails closed without overwriting the corrupt file.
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
	if _, err := a.Add(ctx, cfg, "telegram", "3", ""); err == nil || !strings.Contains(err.Error(), "cannot read") {
		t.Fatalf("mutating corrupt store succeeded: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "{not json" {
		t.Fatalf("corrupt file was overwritten with %q", data)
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
		{"", nil, "Unknown senders get a pairing code."},
		{key(accessconfig.AllowFrom), []string{"1"}, "Only approved users receive replies."},
		{accessconfig.Strangers, accessconfig.Decline, "Unknown senders are declined."},
		{key(accessconfig.DirectPolicy), accessconfig.Open, "Anyone can message."},
		{key(accessconfig.DirectPolicy), accessconfig.Disabled, "Direct chats are disabled."},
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
	// All=true copies the whole profile directory, whereas selective clones start without pairing files.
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
		t.Fatalf("approved users carried over without channels: %+v", approved)
	}
	if pending, _ := a.Pending(cfg); len(pending) != 1 {
		t.Fatalf("source profile lost pending codes: %+v", pending)
	}
	// Deleting a profile clears in-memory state and prevents recreating its directory.
	if err := os.RemoveAll(cfg.ProfileDir("with")); err != nil {
		t.Fatal(err)
	}
	if err := a.Delete("with"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Add(ctx, cfg.In("with"), "telegram", "9", ""); err == nil {
		t.Fatal("added user to deleted profile")
	}
	verdict(t, a, cfg.In("with"), direct("9"), Ignore)
	if _, err := os.Stat(cfg.ProfileDir("with")); !os.IsNotExist(err) {
		t.Fatalf("deleted profile directory was recreated: %v", err)
	}
}

func TestHelpFitsWhateverAnIDLooksLike(t *testing.T) {
	long := Shape{ID: "the user address format on this app, including the server domain after a colon such as @ann:example.org shown in user profiles"}
	for _, setting := range Settings(telegram, long) {
		if len(setting.Help) > helpLimit {
			t.Errorf("%s: help of %d characters: %q", setting.Key, len(setting.Help), setting.Help)
		}
	}
	if got := tidy("  Ann\n<b>Lee</b>\t@here  "); got != "Ann bLee/b here" {
		t.Errorf("tidy gave %q", got)
	}
}

// Listed and Shared preserve ${NAME} env placeholders while evaluation resolves them.
func TestListsAreShownAsWritten(t *testing.T) {
	a, cfg, _, _ := setup(t)
	t.Setenv("ICEBATH_TEST_FRIEND", "111")
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), []string{"${ICEBATH_TEST_FRIEND}", "222"})
	set(t, cfg, accessconfig.AllowedUsers, []string{"${ICEBATH_TEST_FRIEND}"})
	verdict(t, a, cfg, direct("111"), Allow)
	if got := a.Listed(cfg, "telegram"); !slices.Equal(got, []string{"${ICEBATH_TEST_FRIEND}", "222"}) {
		t.Fatalf("Listed returned %q", got)
	}
	if got := a.Shared(cfg); !slices.Equal(got, []string{"${ICEBATH_TEST_FRIEND}"}) {
		t.Fatalf("Shared returned %q", got)
	}
}

func TestOpenPolicyRequiresExplicitConfirmation(t *testing.T) {
	a, cfg, _, _ := setup(t)
	if err := a.RefusesStart(cfg, "telegram", "Telegram", full); err != nil {
		t.Fatalf("default policy refused start: %v", err)
	}
	unconfirmed := func() bool {
		for _, o := range a.Open(cfg) {
			if o.App == "telegram" && o.Unconfirmed {
				return true
			}
		}
		return false
	}
	for _, policyKey := range []string{accessconfig.DirectPolicy, accessconfig.GroupPolicy} {
		set(t, cfg, accessconfig.Of(telegram, policyKey), accessconfig.Open)
		err := a.RefusesStart(cfg, "telegram", "Telegram", full)
		if err == nil || !strings.Contains(err.Error(), "Allow everyone") {
			t.Fatalf("%s open without confirmation gave %v", policyKey, err)
		}
		if !unconfirmed() {
			t.Fatalf("%s open without confirmation was not marked Unconfirmed in Open", policyKey)
		}
		// Trusted platforms enforce access control externally and never refuse start.
		if err := a.RefusesStart(cfg, "relay", "Relay", relayed); err != nil {
			t.Fatalf("trusted platform refused start: %v", err)
		}
		// Per-platform allow_everyone confirms open policy.
		set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowEveryone), true)
		if err := a.RefusesStart(cfg, "telegram", "Telegram", full); err != nil || unconfirmed() {
			t.Fatalf("%s with allow_everyone refused start: err=%v unconfirmed=%v", policyKey, err, unconfirmed())
		}
		set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowEveryone), false)
		// Shared allow_all_users also confirms open policy.
		set(t, cfg, accessconfig.AllowAll, true)
		if err := a.RefusesStart(cfg, "telegram", "Telegram", full); err != nil || unconfirmed() {
			t.Fatalf("%s with allow_all_users refused start: err=%v unconfirmed=%v", policyKey, err, unconfirmed())
		}
		set(t, cfg, accessconfig.AllowAll, false)
		set(t, cfg, accessconfig.Of(telegram, policyKey), nil)
	}
}

func TestBotReplyCountsSurviveQueuedHumanMessage(t *testing.T) {
	a, cfg, _, _ := setup(t)
	if ok, why := a.Chain(cfg, "telegram", "-100200", "bot900", "hello", true); !ok {
		t.Fatalf("initial bot message was dropped: %s", why)
	}
	// A human message queued while the bot turn is still running resets the chain, yet the bot's reply at turn completion still records replied.
	a.Chain(cfg, "telegram", "-100200", "u1", "hold on", false)
	a.Replied(cfg, "telegram", "-100200", "bot900")
	if ok, _ := a.Chain(cfg, "telegram", "-100200", "bot900", "thanks", true); ok {
		t.Fatal("follow-up bot reply to delivered bot answer bypassed BotReplies=false")
	}
}
