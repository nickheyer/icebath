package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Vision",
		About:  "Images and videos the agent looks at",
		Order:  100,
		Settings: []config.Setting{
			{Key: Video, Title: "Video", About: "Let the agent analyze videos with the video helper model.", Default: false},
			{Key: MaxCallsPerImage, Title: "Looks", About: "How many times the same image may be loaded in one session.", Default: 0,
				Empty: true, Counts: "looks", Least: config.Num(1)},
			{Key: SubagentLooks, Title: "Subagent looks", About: "How many times a subagent may load the same image.", Default: 3,
				Empty: true, Counts: "looks", Least: config.Num(1)},
			{Key: EmbedTargetBytes, Title: "Size", About: "The size that an image is shrunk to when the model looks at the image itself.", Default: 262144,
				Counts: config.Bytes, Least: config.Num(65536), Most: config.Num(4194304), Advanced: true},
			{Key: Debug, Title: "Debug", About: "Record every image and video analysis in a JSON file in the logs folder of the profile.", Default: false,
				Env: []string{"VISION_TOOLS_DEBUG"}, Advanced: true},
		},
	}})
}
