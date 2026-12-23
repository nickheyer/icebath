package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: terminalconfig.Key,
		Title:  "Modal",
		About:  "A Modal cloud sandbox for each session",
		Order:  40,
		Settings: []config.Setting{
			{Key: TokenID, Title: "ID", About: "Your Modal token ID.",
				Help: "Find the token at modal.com/settings.", Default: "", Empty: true, Env: []string{"MODAL_TOKEN_ID"}, Secret: true},
			{Key: TokenSecret, Title: "Secret", About: "Your Modal token secret.",
				Help: "Find the token at modal.com/settings.", Default: "", Empty: true, Env: []string{"MODAL_TOKEN_SECRET"}, Secret: true},
			{Key: Image, Title: "Image", About: "Base image for Modal sandboxes.",
				Help: "Use a registry image or Modal image ID starting with im-. The default builds an icebath image on Modal.", Default: sandbox.Image, Env: []string{"TERMINAL_MODAL_IMAGE"}},
		},
	}})
}
