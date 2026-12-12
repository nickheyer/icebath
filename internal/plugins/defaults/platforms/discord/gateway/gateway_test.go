package gateway

import (
	"encoding/json"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	discordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord/config"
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
