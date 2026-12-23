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
		Title:  "Daytona",
		About:  "A Daytona cloud sandbox for each session",
		Order:  50,
		Settings: []config.Setting{
			{Key: APIKey, Title: "Key", About: "Your Daytona API key.", Help: "Get a key at daytona.io.", Default: "", Env: []string{"DAYTONA_API_KEY"},
				Secret: true},
			{Key: Target, Title: "Region", About: "Region for new Daytona sandboxes.", Default: "", Empty: true,
				Env: []string{"DAYTONA_TARGET"}},
			{Key: Image, Title: "Image", About: "Base image for Daytona sandboxes.",
				Help: "The default builds an icebath sandbox image on Daytona.", Default: sandbox.Image, Env: []string{"TERMINAL_DAYTONA_IMAGE"}},
			{Key: APIURL, Title: "Address", About: "Daytona API base URL.", Default: StandardURL,
				Env: []string{"DAYTONA_API_URL", "DAYTONA_SERVER_URL"}, Advanced: true},
		},
	}})
}
