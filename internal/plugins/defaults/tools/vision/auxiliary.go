package vision

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	visionconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/vision/config"
)

type tasks struct{}

func registerAuxiliary(registry *auxiliary.Registry) {
	registry.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{
		{Name: visionconfig.Task, Title: "Images", About: "Model used for image analysis", Order: 30, Timeout: 120, Vision: true,
			Critical: true, Settings: []config.Setting{
				{Key: visionconfig.Temperature, Title: "Temperature", About: "Sampling randomness for image and video descriptions.",
					Help: "Low values give steadier descriptions.", Default: 0.1, Least: config.Num(0), Most: config.Num(2), Advanced: true},
				{Key: visionconfig.DownloadTimeout, Title: "Timeout", About: "Stall timeout for image and video downloads.",
					Default: 30 * time.Second, Min: config.Bound(time.Second), Advanced: true},
				{Key: visionconfig.MaxConcurrency, Title: "Parallel", About: "Maximum number of images prepared concurrently.", Default: 0,
					Follows: config.FollowsCores, Empty: true, Counts: "images", Least: config.Num(1), Advanced: true},
			}},
		{Name: visionconfig.VideoTask, Title: "Videos", About: "Model used for video analysis", Order: 40, Inherit: visionconfig.Task,
			Least: 3 * time.Minute, Vision: true, Critical: true},
	}
}
