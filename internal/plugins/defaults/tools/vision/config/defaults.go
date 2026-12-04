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
		About:  "Image and video analysis",
		Order:  100,
		Settings: []config.Setting{
			{Key: Video, Title: "Video", About: "Let the agent analyze videos with the video helper model.", Default: false},
			{Key: MaxCallsPerImage, Title: "Image load limit", About: "Maximum loads of the same image per session.", Default: 0,
				Empty: true, Counts: "loads", Least: config.Num(1)},
			{Key: SubagentLooks, Title: "Subagent load limit", About: "Maximum loads of the same image per subagent.", Default: 3,
				Empty: true, Counts: "loads", Least: config.Num(1)},
			{Key: EmbedTargetBytes, Title: "Image size", About: "Target image size when sending images directly to the model.", Default: 262144,
				Counts: config.Bytes, Least: config.Num(65536), Most: config.Num(4194304), Advanced: true},
			{Key: Debug, Title: "Debug", About: "Save image and video analysis requests as JSON in the profile's logs folder.", Default: false,
				Env: []string{"VISION_TOOLS_DEBUG"}, Advanced: true},
		},
	}})
}
