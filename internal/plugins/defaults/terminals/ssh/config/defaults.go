package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: terminalconfig.Key,
		Title:  "SSH",
		About:  "Run commands on a remote computer over SSH",
		Order:  30,
		Settings: []config.Setting{
			{Key: Host, Title: "Host", About: "Remote host for agent commands.", Help: "Enter a hostname or IP address.", Default: "",
				Env: []string{"TERMINAL_SSH_HOST"}},
			{Key: User, Title: "User", About: "SSH username.", Default: "", Env: []string{"TERMINAL_SSH_USER"}},
			{Key: Port, Title: "Port", About: "SSH port.", Default: 22, Counts: config.Plain, Least: config.Num(1),
				Most: config.Num(65535), Env: []string{"TERMINAL_SSH_PORT"}},
			{Key: KeyFile, Title: "Key", About: "Private key file for SSH authentication.", Default: "", Empty: true,
				Path: &config.Path{Kind: config.PathFile, Exists: true},
				Env:  []string{"TERMINAL_SSH_KEY"}},
			{Key: Persistent, Title: "Persist variables", About: "Preserve exported environment variables between remote commands.",
				Help: "Disable to start each command with a fresh environment.", Default: true, Env: []string{"TERMINAL_PERSISTENT_SHELL"}},
		},
	}})
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: "TERMINAL_SSH_HOST"}, {Name: "TERMINAL_SSH_USER"}, {Name: "TERMINAL_SSH_PORT"}, {Name: "TERMINAL_SSH_KEY"}}})
}
