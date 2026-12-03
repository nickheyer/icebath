package bots

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/api"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/profile"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/prompt"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/tools"
)

// Bots, the profiles of this computer that are teammates and message each other, and the bots of its peers: the settings of their Bot
// Sessions, the messages every profile shares, the roster, the relay that has each message answered as a run of its bot's profile through the
// runner host or carries it to the icebath of a peer and brings the answer back, the tool a bot messages another with and the teammate rules
// of its Bot Session, the bots as a screen, a slash command, a program and another icebath reach them, what becomes of the messages of a profile as it
// is renamed or deleted, what the doctor, the report, the audit and the backups know of them, and the Bots screen
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	host := registries.Runner.Host()
	store := mail.New(registries.Config, host)
	bots := roster.New(registries.Config, registries.Peers.Host(), store)
	messages := relay.New(registries.Config, store, bots, host, registries.Peers.Host(), registries.Sessions, registries.Prompt)
	runner.Register(registries.Runner, messages)
	peers.Register(registries.Peers, store)
	tools.Register(registries.Tools, messages, bots)
	prompt.Register(registries.Prompt, bots)
	verbs := server.Register(registries.Server, registries.Config, store, bots, messages, host)
	slash.Register(registries.Slash, verbs)
	api.Register(registries.API, verbs)
	profile.Register(registries.Profile, store, messages)
	doctor.Register(registries.Doctor, store, bots, messages)
	status.Register(registries.Status, store, bots)
	security.Register(registries.Security, bots)
	backup.Register(registries.Backup, store)
	app.Register(registries.App)
}
