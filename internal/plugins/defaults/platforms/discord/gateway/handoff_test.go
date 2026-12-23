package gateway

import (
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	discordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/config"
)

// TestRejectedReplyPingOpensNoWindow verifies that when bots must type the mention, another bot's reply ping is refused without
// opening a follow-up window, while a typed mention opens one and a reply ping inside it is admitted.
func TestRejectedReplyPingOpensNoWindow(t *testing.T) {
	b, _ := offlineWith(t, func(cfg *config.Config) {
		discordconfig.Register(cfg)
		cfg.Register(config.Sections{{Key: gatewayconfig.SessionsKey, Parent: gatewayconfig.Key, Title: "Sessions", Settings: []config.Setting{
			{Key: gatewayconfig.BatchDelay, Title: "Message batching", Default: 2 * time.Second},
			{Key: gatewayconfig.BatchSplitDelay, Title: "Split-message wait", Default: 2 * time.Second},
		}}})
	}, map[string]any{discordconfig.BotsInline: true})
	self := session(b).State.User
	helper := &discordgo.User{ID: "8", Username: "helper", Bot: true}
	at := time.Now()
	ping := func(id string, when time.Time) *discordgo.Message {
		return &discordgo.Message{ID: id, ChannelID: "c", GuildID: "g", Author: helper, Content: "here is the rest", Timestamp: when,
			Type: discordgo.MessageTypeReply, Mentions: []*discordgo.User{self},
			ReferencedMessage: &discordgo.Message{ID: "m0", Author: self, Content: "go on"}}
	}
	if got, ok := b.message(ping("p1", at), false); ok {
		t.Fatalf("a reply ping without a typed mention was admitted: %+v", got)
	}
	chunk := &discordgo.Message{ID: "p2", ChannelID: "c", GuildID: "g", Author: helper, Content: "and more", Timestamp: at.Add(time.Second)}
	if got, ok := b.message(chunk, false); ok {
		t.Fatalf("a refused reply ping opened a follow-up window: %+v", got)
	}
	typed := &discordgo.Message{ID: "p3", ChannelID: "c", GuildID: "g", Author: helper, Content: "<@1> start here",
		Mentions: []*discordgo.User{self}, Timestamp: at.Add(2 * time.Second)}
	if got, ok := b.message(typed, false); !ok || !got.Mentioned {
		t.Fatalf("typed mention = %+v, %v, want admitted", got, ok)
	}
	if got, ok := b.message(ping("p4", at.Add(3*time.Second)), false); !ok || !got.Mentioned {
		t.Errorf("reply ping inside an open window = %+v, %v, want admitted", got, ok)
	}
}
