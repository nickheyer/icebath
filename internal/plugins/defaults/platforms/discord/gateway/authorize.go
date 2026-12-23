package gateway

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	discordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// openersKept caps the remembered openers of posted pickers and the remembered authors of received messages, and commandShown caps
// the command text quoted in an operator alert.
const (
	openersKept  = 2048
	commandShown = 500
)

// unauthorized is the private note shown to someone the chat's access rules turn away from a slash command.
const unauthorized = "This bot is private and you are not on its allowed list. If you own it, approve your account in the bot's " +
	"access settings."

// opener records who opened a picker posted by the bot: only that person or an admin may answer it.
type opener struct {
	id, name string
}

// automated reports whether m was written by a bot or a webhook. Discord guarantees only webhook_id on webhook posts, and the
// webhook's author object may omit the bot flag, so the author flag alone would admit a webhook as a person.
func automated(m *discordgo.Message) bool {
	return m.Author != nil && m.Author.Bot || m.WebhookID != ""
}

// tagWindow returns how long a bot's mention keeps its follow-up chunks addressed: the longer of the host's batch delays, or zero
// when batching is off.
func (b *bot) tagWindow() time.Duration {
	cfg := b.link.Config
	delay := cfg.GetDuration(gatewayconfig.BatchDelay)
	if delay <= 0 {
		return 0
	}
	return max(delay, cfg.GetDuration(gatewayconfig.BatchSplitDelay))
}

// admin reports whether the Discord user is listed in the Discord command admins, by user ID or username.
func (b *bot) admin(user *discordgo.User) bool {
	if user == nil {
		return false
	}
	for _, listed := range b.admins() {
		if listed == user.ID || strings.EqualFold(listed, user.Username) {
			return true
		}
	}
	return false
}

// admins returns the configured Discord command admins.
func (b *bot) admins() []string {
	var out []string
	for _, listed := range b.link.Config.GetStringSlice(accessconfig.Of(discordconfig.Key, accessconfig.CommandAdmins)) {
		if listed = strings.TrimSpace(listed); listed != "" {
			out = append(out, listed)
		}
	}
	return out
}

// refusal returns the private note shown to a clicker who may not press this button, or empty when the press may go to the host.
// With admin-only approvals on, only a Discord command admin may answer an approval prompt, and with no admins configured nobody can.
// A picker posted in answer to someone's command takes answers only from that person or an admin.
func (b *bot) refusal(user *discordgo.User, message, data string) string {
	if gateway.Approving(data) {
		if !b.link.Config.GetBool(discordconfig.ApprovalAdmins) || b.admin(user) {
			return ""
		}
		if len(b.admins()) == 0 {
			b.link.Log().Warn().Msg("Admin-only approvals are on but no Discord admins are configured, so nobody can answer approval " +
				"buttons. Add admin user IDs to Command admins in /settings discord, or turn off Admin-only approvals.")
			return "Approval buttons are limited to Discord admins, and none are configured. Ask the bot owner to add one."
		}
		return "Only a Discord admin can answer this approval."
	}
	b.mu.Lock()
	asker, ok := b.openers.get(message)
	b.mu.Unlock()
	if !ok || user == nil || asker.id == user.ID || b.admin(user) {
		return ""
	}
	return "Only " + strs.Filled(asker.name, "the person who asked") + " or an admin can answer this."
}

// opened remembers the opener of a prompt the bot posted: the person the gateway says it answers, else the author of the slash command
// or message it replies to.
func (b *bot) opened(posted, reply string, asker gateway.Person) {
	if posted == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if asker.ID != "" {
		b.openers.put(posted, opener{id: asker.ID, name: asker.Name}, openersKept)
		return
	}
	if reply == "" {
		return
	}
	author, ok := b.authors.get(reply)
	who := opener{id: author.ID, name: author.Name}
	if command := b.commands[reply]; command != nil {
		user := command.User
		if command.Member != nil && command.Member.User != nil {
			user = command.Member.User
		}
		if user != nil {
			who, ok = opener{id: user.ID, name: user.DisplayName()}, true
		}
	}
	if ok {
		b.openers.put(posted, who, openersKept)
	}
}

// wrote remembers the author of a received message, so a picker answering it knows its opener and a deletion of it names its author.
func (b *bot) wrote(id string, author gateway.Person) {
	if id == "" || author.ID == "" {
		return
	}
	b.mu.Lock()
	b.authors.put(id, author, openersKept)
	b.mu.Unlock()
}

// author returns the remembered author of message id. Discord does not say who deleted a message, so its author is the only person a
// deletion can name, and a message by a bot names nobody: a bot's own edits and deletions are not a person's chat events.
func (b *bot) author(id string) gateway.Person {
	b.mu.Lock()
	author, _ := b.authors.get(id)
	b.mu.Unlock()
	if author.Bot {
		return gateway.Person{}
	}
	return author
}

// approvalPing returns the allowed Discord users an approval prompt in out mentions, listed by user ID, or nil when approval mentions
// are off or out is not an approval prompt. Usernames in the allowed list cannot be mentioned and are skipped.
func (b *bot) approvalPing(out gateway.Outgoing) []string {
	cfg := b.link.Config
	if !cfg.GetBool(discordconfig.ApprovalMentions) || !slices.ContainsFunc(out.Buttons, func(row []gateway.Button) bool {
		return slices.ContainsFunc(row, func(button gateway.Button) bool { return gateway.Approving(button.Data) })
	}) {
		return nil
	}
	var ids []string
	for _, listed := range cfg.GetStringSlice(accessconfig.Of(discordconfig.Key, accessconfig.AllowFrom)) {
		if listed = strings.TrimSpace(listed); numeric(listed) && !slices.Contains(ids, listed) {
			ids = append(ids, listed)
		}
	}
	slices.Sort(ids)
	return ids
}

// pings formats ids as Discord user mentions on one line.
func pings(ids []string) string {
	var line strings.Builder
	for i, id := range ids {
		if i > 0 {
			line.WriteByte(' ')
		}
		line.WriteString("<@" + id + ">")
	}
	return line.String()
}

// refuseCommand fills the acknowledgment of a slash command from someone the chat's access rules turn away with a private note, logs
// the attempt, and alerts the profile's operators on another chat app.
func (b *bot) refuseCommand(i *discordgo.Interaction, user *discordgo.User, place gateway.Chat, text string, acked bool) {
	command, _, _ := strings.Cut(text, " ")
	b.link.Log().Warn().Str("user", user.ID).Str("channel", i.ChannelID).Str("server", i.GuildID).Str("command", command).
		Msg("Refused a Discord slash command from someone the access rules do not allow here")
	if acked {
		ctx, cancel := context.WithTimeout(b.link.Context(), callLimit)
		b.acknowledged(ctx, i, []string{unauthorized})
		cancel()
	}
	alert := fmt.Sprintf("⚠️ Unauthorized Discord slash command\nUser: %s (%s)\nChannel: %s (server %s)\nCommand: %s\n"+
		"Reason: the Discord access rules do not allow this user in this chat.", user.Username, user.ID,
		strs.Filled(place.Title, i.ChannelID), strs.Filled(i.GuildID, "none, a direct message"), strs.Head(text, commandShown))
	go b.alert(alert)
}

// alert posts text to the home chat of the first other chat app of the profile that takes it, in registry order. An app set to hide
// warnings ends the search: its operator chose not to get such notices, which is not a reason to send them somewhere else.
func (b *bot) alert(text string) {
	if b.apps == nil || b.apps.Host() == nil {
		return
	}
	host, cfg := b.apps.Host(), b.link.Config
	ctx, cancel := context.WithTimeout(b.link.Context(), callLimit)
	defer cancel()
	for _, platform := range b.apps.Platforms(cfg) {
		if platform.Name == discordconfig.Name || !gateway.Wanted(cfg, platform) ||
			strings.TrimSpace(cfg.GetString(gatewayconfig.Home(platform.Name))) == "" {
			continue
		}
		if gatewayconfig.ShownOn(cfg, platform.Name, gatewayconfig.LeafQuietWarnings, false) {
			return
		}
		if err := host.Tell(ctx, cfg, platform.Name, "", text); err != nil {
			b.link.Log().Debug().Str("app", platform.Name).Err(err).Msg("Could not alert operators about a refused Discord slash command")
			continue
		}
		return
	}
}

// refuse answers a deferred component press with a private refusal note.
func (b *bot) refuse(ctx context.Context, i *discordgo.Interaction, note string) {
	if _, err := b.session.FollowupMessageCreate(i, false, &discordgo.WebhookParams{Content: note, Flags: discordgo.MessageFlagsEphemeral},
		discordgo.WithContext(ctx)); err != nil {
		b.link.Log().Debug().Err(err).Msg("Could not tell a Discord user why their button press was refused")
	}
}

// ring is a bounded map that forgets its oldest entries past a cap.
type ring[V any] struct {
	values map[string]V
	order  []string
}

// put stores value under key and evicts the oldest entries beyond most.
func (r *ring[V]) put(key string, value V, most int) {
	if r.values == nil {
		r.values = map[string]V{}
	}
	if _, ok := r.values[key]; !ok {
		r.order = append(r.order, key)
	}
	r.values[key] = value
	for len(r.order) > most {
		delete(r.values, r.order[0])
		r.order = r.order[1:]
	}
}

// get returns the value stored under key.
func (r *ring[V]) get(key string) (V, bool) {
	value, ok := r.values[key]
	return value, ok
}
