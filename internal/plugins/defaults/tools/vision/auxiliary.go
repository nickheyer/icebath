package vision

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	visionconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/vision/config"
)

type tasks struct{}

func registerAuxiliary(registry *auxiliary.Registry) {
	registry.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{
		{Name: visionconfig.Task, Title: "Images", About: "The model that looks at images for the agent", Order: 30, Timeout: 120, Vision: true,
			Critical: true, Settings: []config.Setting{
				{Key: visionconfig.Temperature, Title: "Temperature", About: "How much the descriptions of images and videos may vary.",
					Help: "Low values give steadier descriptions.", Default: 0.1, Least: config.Num(0), Most: config.Num(2), Advanced: true},
				{Key: visionconfig.DownloadTimeout, Title: "Timeout", About: "Stall timeout for image and video downloads.",
					Default: 30 * time.Second, Min: config.Bound(time.Second), Advanced: true},
				{Key: visionconfig.MaxConcurrency, Title: "Parallel", About: "How many images are prepared at the same time.", Default: 0,
					Follows: config.FollowsCores, Empty: true, Counts: "images", Least: config.Num(1), Advanced: true},
			}},
		{Name: visionconfig.VideoTask, Title: "Videos", About: "The model that watches videos for the agent", Order: 40, Inherit: visionconfig.Task,
			Least: 3 * time.Minute, Vision: true, Critical: true},
	}
}
