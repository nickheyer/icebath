package gateway

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	discordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/config"
)

// offline creates a test bot with pre-populated guild, channel, and DM state without dialing Discord.
func offline(t *testing.T, values map[string]any) (*bot, *gatewaytest.Heard) {
	t.Helper()
	return offlineWith(t, discordconfig.Register, values)
}

// offlineWith creates a test bot like offline whose profile registers its settings through register.
func offlineWith(t *testing.T, register func(cfg *config.Config), values map[string]any) (*bot, *gatewaytest.Heard) {
	t.Helper()
	settings := map[string]any{discordconfig.Token: "TOKEN"}
	for key, value := range values {
		settings[key] = value
	}
	cfg := gatewaytest.Config(t, register, settings)
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil, nil, nil, nil) })
	if !platform.Ready(cfg) {
		t.Fatal("profile with token should be ready")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	session, err := discordgo.New("Bot TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	session.State.User = &discordgo.User{ID: "1", Username: "icebot", Bot: true}
	guild := &discordgo.Guild{ID: "g", Channels: []*discordgo.Channel{
		{ID: "c", GuildID: "g", Name: "general", Type: discordgo.ChannelTypeGuildText},
		{ID: "t", GuildID: "g", Name: "a thread", Type: discordgo.ChannelTypeGuildPublicThread, ParentID: "c"},
	}, Members: []*discordgo.Member{{GuildID: "g", User: session.State.User, Roles: []string{"botrole"}}}}
	if err := session.State.GuildAdd(guild); err != nil {
		t.Fatal(err)
	}
	if err := session.State.ChannelAdd(&discordgo.Channel{ID: "d", Type: discordgo.ChannelTypeDM}); err != nil {
		t.Fatal(err)
	}
	return &bot{link: link, session: session, roles: map[string]held{}, presses: map[string]*discordgo.Interaction{}}, heard
}

func TestArrived(t *testing.T) {
	b, heard := offline(t, nil)
	ada := &discordgo.User{ID: "7", Username: "ada", GlobalName: "Ada"}
	b.arrived(&discordgo.Message{ID: "m1", ChannelID: "t", GuildID: "g", Author: ada, Content: "<@1> hello <@9> and <@&5>",
		Member:   &discordgo.Member{Roles: []string{"r1"}, Nick: "Countess"},
		Mentions: []*discordgo.User{session(b).State.User, {ID: "9", Username: "bob"}},
		Attachments: []*discordgo.MessageAttachment{{URL: "https://cdn/x.png", Filename: "x.png", ContentType: "image/png", Size: 12},
			{URL: "https://cdn/v", Filename: "voice-message", ContentType: "audio/ogg", Size: 5, DurationSecs: 2}},
		Flags: discordgo.MessageFlagsIsVoiceMessage}, false)
	got := heard.Next(t)
	if got.Chat.ID != "c" || got.Chat.Thread != "t" || got.Chat.Kind != gateway.Channel || got.Chat.Scope != "g" || got.Chat.Title != "#general" {
		t.Errorf("unexpected thread chat: %+v", got.Chat)
	}
	if got.Text != "hello @bob and <@&5>" || !got.Mentioned || got.Others {
		t.Errorf("unexpected text/mention state: text=%q, mentioned=%v, others=%v", got.Text, got.Mentioned, got.Others)
	}
	if got.From.Name != "Countess" || got.From.Aliases[0] != "ada" || len(got.From.Roles) != 1 || got.From.Roles[0] != "r1" {
		t.Errorf("unexpected sender: %+v", got.From)
	}
	if len(got.Files) != 2 || got.Files[0].Kind != gateway.Image || got.Files[1].Kind != gateway.Voice || got.Files[1].Seconds != 2 {
		t.Errorf("unexpected attachments: %+v", got.Files)
	}

	// Managed bot role mentions trigger Mentioned, own messages and system join notices are ignored, and DMs always count as mentioned.
	b.arrived(&discordgo.Message{ID: "m2", ChannelID: "c", GuildID: "g", Author: ada, Content: "<@&botrole> ping", MentionRoles: []string{"botrole"}}, false)
	if got := heard.Next(t); !got.Mentioned || got.Chat.Thread != "" || got.Chat.ID != "c" {
		t.Errorf("unexpected role mention result: %+v", got)
	}
	b.arrived(&discordgo.Message{ID: "m3", ChannelID: "c", GuildID: "g", Author: session(b).State.User, Content: "mine"}, false)
	b.arrived(&discordgo.Message{ID: "m4", ChannelID: "c", GuildID: "g", Author: ada, Type: discordgo.MessageTypeGuildMemberJoin}, false)
	b.arrived(&discordgo.Message{ID: "m5", ChannelID: "d", Author: ada, Content: "hi", ReferencedMessage: &discordgo.Message{ID: "m0",
		Author: session(b).State.User, Content: "earlier"}}, false)
	direct := heard.Next(t)
	if direct.ID != "m5" || direct.Chat.Kind != gateway.Direct || !direct.Mentioned || direct.Reply == nil || !direct.Reply.Own {
		t.Errorf("unexpected direct message: %+v", direct)
	}
}

func session(b *bot) *discordgo.Session { return b.session }

// TestChangedAndDeleted verifies that edited and deleted messages map to Edited and Withdrawn flags.
func TestChangedAndDeleted(t *testing.T) {
	b, heard := offline(t, nil)
	ada := &discordgo.User{ID: "7", Username: "ada"}
	b.arrived(&discordgo.Message{ID: "m1", ChannelID: "d", Author: ada, Content: "hello again"}, true)
	if got := heard.Next(t); got.ID != "m1" || !got.Edited || got.Text != "hello again" || got.Chat.ID != "d" {
		t.Errorf("unexpected edited message: %+v", got)
	}
	b.deleted("t", "g", "m2")
	if got := heard.Next(t); got.ID != "m2" || !got.Withdrawn || got.Chat.ID != "c" || got.Chat.Thread != "t" || got.Text != "" {
		t.Errorf("unexpected deleted message: %+v", got)
	}
	b.deleted("", "g", "m3")
	b.deleted("c", "g", "")
	select {
	case stray := <-heard.Messages:
		t.Errorf("unexpected deletion event with missing chat or ID: %+v", stray)
	default:
	}
}

func TestAttachmentLimit(t *testing.T) {
	b, heard := offline(t, map[string]any{discordconfig.MaxAttachment: 10})
	b.arrived(&discordgo.Message{ID: "m", ChannelID: "d", Author: &discordgo.User{ID: "7", Username: "ada"},
		Attachments: []*discordgo.MessageAttachment{{URL: "https://cdn/big.zip", Filename: "big.zip", Size: 11}}}, false)
	if got := heard.Next(t); len(got.Files) != 0 || got.Text == "" {
		t.Errorf("unexpected result for oversized attachment: %+v", got)
	}
}

func TestComponents(t *testing.T) {
	rows := components([][]gateway.Button{{{Label: "Yes", Data: "y"}, {Label: "Docs", URL: "https://example.com"}}})
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"components":[{"label":"Yes","style":2,"disabled":false,"custom_id":"y","type":2},` +
		`{"label":"Docs","style":5,"disabled":false,"url":"https://example.com","type":2}],"type":1}]`
	if string(data) != want {
		t.Errorf("got %s, want %s", data, want)
	}
	if components(nil) != nil {
		t.Error("expected nil components for empty input")
	}
	if got := target(gateway.Chat{ID: "c", Thread: "t"}); got != "t" {
		t.Errorf("target for thread = %q, want t", got)
	}
}

// TestCommandShapedMatchesDiscordNames verifies commandShaped accepts exactly the names ^[-_\p{L}\p{N}]{1,32}$ accepts.
func TestCommandShapedMatchesDiscordNames(t *testing.T) {
	shape := regexp.MustCompile(`^[-_\p{L}\p{N}]{1,32}$`)
	for name, want := range map[string]bool{
		"ask":                   true,
		"Ask":                   true,
		"x1_-":                  true,
		"café":                  true,
		"日本":                    true,
		"٣":                     true,
		"ǅ":                     true,
		strings.Repeat("a", 32): true,
		strings.Repeat("é", 32): true,
		"":                      false,
		"bad name":              false,
		"a.b":                   false,
		"e\u0301":               false,
		"🙂":                     false,
		"a\n":                   false,
		"\xff":                  false,
		strings.Repeat("a", 33): false,
		strings.Repeat("é", 33): false,
	} {
		if got := commandShaped(name); got != want || got != shape.MatchString(name) {
			t.Errorf("commandShaped(%q) = %t, want %t (pattern %t)", name, got, want, shape.MatchString(name))
		}
	}
}

// TestLinksMarksAndRefusals verifies channel links, channel marks, refusal codes, upload limits by boost tier, and offline notices.
func TestLinksMarksAndRefusals(t *testing.T) {
	b, _ := offline(t, nil)
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil, nil, nil, nil) })
	for address, want := range map[string]gateway.Chat{
		"https://discord.com/channels/123/456":             {ID: "456", Scope: "123"},
		"https://ptb.discordapp.com/channels/@me/456/789/": {ID: "456"},
		"456:789": {ID: "456", Thread: "789"},
	} {
		if got := platform.Address(address); got != want {
			t.Errorf("Address(%q) = %+v, want %+v", address, got, want)
		}
	}

	if err := session(b).State.ChannelAdd(&discordgo.Channel{ID: "42", GuildID: "g", Name: "news", Type: discordgo.ChannelTypeGuildText}); err != nil {
		t.Fatal(err)
	}
	if got := b.written(&discordgo.Message{GuildID: "g", Content: "see <#42> and <#43>"}); got != "see #news and <#43>" {
		t.Errorf("written channel marks = %q, want %q", got, "see #news and <#43>")
	}

	refusal := func(code int) error {
		return &discordgo.RESTError{Message: &discordgo.APIErrorMessage{Code: code, Message: "refused"}}
	}
	for _, c := range []struct {
		place       gateway.Chat
		files       bool
		code        int
		refused     bool
		gone        bool
		description string
	}{
		{gateway.Chat{ID: "c"}, false, 10003, true, true, "unknown channel"},
		{gateway.Chat{ID: "c"}, false, 50013, true, true, "missing permissions without files"},
		{gateway.Chat{ID: "c"}, true, 50013, true, false, "missing permissions with files"},
		{gateway.Chat{ID: "c", Thread: "t"}, false, 10003, true, false, "unknown channel inside a thread"},
		{gateway.Chat{ID: "c"}, false, 50035, true, false, "invalid form body"},
		{gateway.Chat{ID: "c"}, false, 30001, false, false, "too many guilds"},
	} {
		refused, ok := errors.AsType[*gateway.Refusal](settledIn(c.place, c.files, refusal(c.code)))
		if ok != c.refused || ok && refused.Gone != c.gone {
			t.Errorf("settledIn for %s = refused %t, gone %t, want refused %t, gone %t", c.description, ok, ok && refused.Gone, c.refused, c.gone)
		}
	}

	guild, err := session(b).State.Guild("g")
	if err != nil {
		t.Fatal(err)
	}
	for tier, want := range map[discordgo.PremiumTier]int64{discordgo.PremiumTierNone: 10 << 20, discordgo.PremiumTier1: 10 << 20,
		discordgo.PremiumTier2: 50 << 20, discordgo.PremiumTier3: 100 << 20, 7: 10 << 20} {
		guild.PremiumTier = tier
		if got := b.uploadLimit(gateway.Chat{ID: "c", Scope: "g"}); got != want {
			t.Errorf("uploadLimit at tier %d = %d, want %d", tier, got, want)
		}
	}
	if got := b.uploadLimit(gateway.Chat{ID: "d"}); got != 10<<20 {
		t.Errorf("uploadLimit outside a server = %d, want %d", got, 10<<20)
	}

	for text, want := range map[string]bool{"icebath is down": true, "the gateway appears to be offline": true,
		"agent is currently not running": true, "the agent is ready": false, "breakdown is down": false} {
		if got := downNotice().MatchString(text); got != want {
			t.Errorf("downNotice().MatchString(%q) = %t, want %t", text, got, want)
		}
	}
}
