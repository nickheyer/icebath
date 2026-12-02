package platforms

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/a2a"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/bluebubbles"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/buzz"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/dingtalk"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/email"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/feishu"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/googlechat"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/homeassistant"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/irc"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/line"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/matrix"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/mattermost"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/ntfy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/photon"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/qqbot"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/raft"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/signal"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/simplex"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/slack"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/sms"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/teams"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/wecom"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/weixin"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/whatsapp"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/whatsappcloud"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/yuanbao"
)

// The chat apps icebath answers people on, each a plugin that connects a profile's account and registers its own settings, in the order
// the settings show them, so every list of the apps reads the same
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
}
