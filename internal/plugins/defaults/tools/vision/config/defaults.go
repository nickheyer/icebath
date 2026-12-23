package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Vision",
		About:  "Image and video analysis",
		Order:  100,
		Settings: []config.Setting{
			{Key: Video, Title: "Video", About: "Enable video analysis using the configured video model.", Default: false},
			{Key: MaxCallsPerImage, Title: "Image load limit", About: "Maximum loads per image in a session.", Default: 0,
				Empty: true, Counts: "loads", Least: config.Num(1)},
			{Key: SubagentLooks, Title: "Subagent load limit", About: "Maximum loads per image in a subagent.", Default: 3,
				Empty: true, Counts: "loads", Least: config.Num(1)},
			{Key: EmbedTargetBytes, Title: "Image size", About: "Target image size when sending images directly to the model.", Default: 262144,
				Counts: config.Bytes, Least: config.Num(65536), Most: config.Num(4194304), Advanced: true},
			{Key: Debug, Title: "Debug", About: "Save image and video analysis requests as JSON in the profile's logs folder.", Default: false,
				Env: []string{"VISION_TOOLS_DEBUG"}, Advanced: true},
		},
	}})
}
