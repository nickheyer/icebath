package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: generationconfig.ImageKey,
		Title:  "Meta AI",
		About:  "Image generation through your Meta account",
		Order:  80,
		Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "Meta image model.", Help: "Leave empty to use the first image model listed by Meta.", Default: "",
				Empty: true, Env: []string{"META_IMAGE_MODEL"}, Picks: generationconfig.ImageModelOf(Name)},
		},
	}})
}
