package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Code execution",
		About:  "Python scripts that the agent writes to call tools",
		Order:  80,
		Settings: []config.Setting{
			{Key: Mode, Title: "Folder", About: "Working folder for agent scripts.", Default: Project, Options: config.Options(
				config.Option{Value: Project, Title: "Project", About: "Project folder and environment"},
				config.Option{Value: Strict, Title: "Scratch", About: "Temporary folder separate from the project"},
			)},
			{Key: MaxToolCalls, Title: "Call limit", About: "Maximum tool calls per script.", Default: 50, Counts: "calls"},
			{Key: MaxSessionKernels, Title: "Session limit", About: "Maximum concurrent code sessions.", Default: 4,
				Counts: "sessions", Least: config.Num(1)},
			{Key: Timeout, Title: "Timeout", About: "Maximum script runtime.", Default: 5 * time.Minute,
				Min: config.Bound(time.Second), Advanced: true},
			{Key: KernelIdleTimeout, Title: "Idle timeout", About: "Close code sessions after this much inactivity.", Default: 30 * time.Minute,
				Min: config.Bound(time.Second), Advanced: true},
		},
	}})
}
