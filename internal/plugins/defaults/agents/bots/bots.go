package bots

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/api"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/profile"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/tools"
)

// Registers Bots: the profiles on this computer that work as teammates and message each other, together with their peers' bots. It adds
// the settings for Bot Sessions, the messages every profile shares, the roster and the relay. The relay answers each message with a run on
// the bot's profile through the runner host, or takes the message to a peer's icebath and brings the answer back. It also adds the tool
// for messages between bots, the teammate rules for a Bot Session, the slash command, the routes for programs and for other icebaths, the
// upkeep when a profile is renamed or deleted, and the facts for the doctor, the report, the audit and the backups
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	host := registries.Runner.Host()
	store := mail.New(registries.Config, host)
	bots := roster.New(registries.Config, registries.Peers.Host(), store)
	messages := relay.New(registries.Config, store, bots, host, registries.Peers.Host(), registries.Sessions, registries.Prompt)
	registerRunner(registries.Runner, messages)
	registerPeers(registries.Peers, store)
	tools.Register(registries.Tools, messages, bots)
	registerPrompt(registries.Prompt, bots, messages)
	verbs := server.Register(registries.Server, registries.Config, store, bots, messages, host)
	registerSlash(registries.Slash, verbs)
	api.Register(registries.API, verbs)
	profile.Register(registries.Profile, store, messages)
	doctor.Register(registries.Doctor, store, bots, messages)
	status.Register(registries.Status, store, bots)
	security.Register(registries.Security, bots)
	backup.Register(registries.Backup, store)
}
