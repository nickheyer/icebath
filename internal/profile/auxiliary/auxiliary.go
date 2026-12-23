package auxiliary

import (
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	profileconfig "github.com/lotekrelay/icebath/v2/internal/profile/config"
)

type tasks struct{}

// Register adds the profile describer helper task.
func Register(host *auxiliary.Auxiliary) {
	host.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: profileconfig.DescribeTask, Title: "Profile descriptions",
		About: "Writes what each profile is good at for routing work", Order: 75, Timeout: 60}}
}
