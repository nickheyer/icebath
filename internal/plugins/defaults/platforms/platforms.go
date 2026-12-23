package platforms

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/a2a"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/bluebubbles"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/buzz"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/dingtalk"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/email"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/feishu"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/googlechat"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/homeassistant"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/irc"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/line"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/mattermost"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/ntfy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/photon"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/qqbot"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/raft"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/signal"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/simplex"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/sms"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/teams"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/wecom"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/weixin"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/whatsapp"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/whatsappcloud"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/yuanbao"
)

// Register registers all built-in chat platform plugins in settings display order.
func Register(registries *plugins.Registries) {
	telegram.Register(registries)
	discord.Register(registries)
	slack.Register(registries)
	whatsapp.Register(registries)
	whatsappcloud.Register(registries)
	signal.Register(registries)
	mattermost.Register(registries)
	bluebubbles.Register(registries)
	photon.Register(registries)
	matrix.Register(registries)
	simplex.Register(registries)
	teams.Register(registries)
	googlechat.Register(registries)
	email.Register(registries)
	sms.Register(registries)
	line.Register(registries)
	feishu.Register(registries)
	dingtalk.Register(registries)
	wecom.Register(registries)
	weixin.Register(registries)
	yuanbao.Register(registries)
	qqbot.Register(registries)
	ntfy.Register(registries)
	irc.Register(registries)
	homeassistant.Register(registries)
	a2a.Register(registries)
	buzz.Register(registries)
	raft.Register(registries)
	connector.Register(registries)
}
