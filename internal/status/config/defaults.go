package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "System report",
		About: "Section and service timeouts",
		Group: config.GroupApp,
		Order: 61,
		Settings: []config.Setting{
			{Key: Timeout, Title: "Section timeout", About: "Maximum time for each report section before it is skipped.",
				Help: "Skipped sections are counted at the end of the report in System and /system.", Default: 10 * time.Second,
				Min: config.Bound(time.Second), Max: config.Bound(2 * time.Minute), Advanced: true},
			{Key: CheckTimeout, Title: "Service timeout", About: "Maximum time for service checks.",
				Help:    "Deep reports in System and /system deep verify provider credentials.",
				Default: 30 * time.Second, Min: config.Bound(time.Second), Max: config.Bound(5 * time.Minute), Advanced: true},
			{Key: ReportURL, Title: "Report address", About: "Web address that receives a health report from this computer every few minutes.",
				Help: "Set by a hosting service. It must be an https address whose t parameter holds the access token. Leave blank to send " +
					"no reports.", Default: "", Empty: true, Secret: true, Private: true, Starts: []string{"https://"},
				Env: []string{ReportURLVariable, ReportURLStamped}, Advanced: true},
		},
	}})
}
