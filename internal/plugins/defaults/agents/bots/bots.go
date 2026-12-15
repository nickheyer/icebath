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

// Register wires the Bots plugin into all runtime registries (config, mail store, roster, relay, tools, API, slash commands, and upkeep).
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	host := registries.Runner.Host()
	store := mail.New(registries.Config, host)
	bots := roster.New(registries.Config, registries.Peers.Host(), store)
	messages := relay.New(registries.Config, store, bots, host, registries.Peers.Host(), registries.Sessions, registries.Prompt)
	registerRunner(registries.Runner, messages, registries.Slash)
	registerHooks(registries.Hooks, messages)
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
