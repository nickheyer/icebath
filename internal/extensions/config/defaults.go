package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// DefaultCatalog is the extension catalog URL used when no custom URL is configured.
const DefaultCatalog = "https://icebath.app/api/extension-catalog.json"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{
		{
			Key:   Key,
			Title: "Extensions",
			About: "Updates, scans and catalog",
			Group: config.GroupAbilities,
			Order: 65,
			Settings: []config.Setting{
				{Key: AutoApply, Title: "Autoupdate", About: "Install extension updates automatically.",
					Help: "Still asks for approval if an update expands permissions, needs missing settings, builds from source, or triggers a scan warning.", Default: false},
				{Key: UpdateCheck, Title: "Update check", About: "How often to check for extension updates.", Default: 24 * time.Hour,
					Unit: time.Hour, Empty: true, Advanced: true},
				{Key: Scan, Title: "Scan", About: "Check extensions for risky code when they are installed or updated.", Default: true,
					Advanced: true},
				{Key: DownloadLimit, Title: "Download timeout", About: "Maximum time to download or build an extension.", Default: 5 * time.Minute,
					Min: config.Bound(time.Second), Max: config.Bound(time.Hour), DefaultBelow: true, Advanced: true},
				{Key: LoadLimit, Title: "Startup timeout", About: "Maximum time for an extension to start.", Default: DefaultLoadLimit,
					Empty: true, Max: config.Bound(10 * time.Minute), Advanced: true},
				{Key: Launcher, Title: "Launcher", About: "Command used to launch extensions.",
					Help: "Enter the executable and its arguments.", Default: []string{}, Ordered: true, Split: config.SplitArgs,
					Entry: &config.Entry{Noun: "word"}, Advanced: true},
				{Key: Debug, Title: "Debug", About: "Include extension output as warnings in the main log.",
					Help: "Extension output is always saved to separate log files.", Default: false,
					Env: []string{"ICEBATH_EXTENSIONS_DEBUG"}, Advanced: true},
				{Key: CatalogURL, Title: "Catalog", About: "Extension catalog URL.", Default: DefaultCatalog,
					Starts: []string{"https://"}, Advanced: true},
				{Key: Projects, Title: "Project extensions", About: "Load extensions from project folders.",
					Help:    "Requires approval before first use and after file changes. Disabled in unattended runs.",
					Default: false, Env: []string{"ICEBATH_ENABLE_PROJECT_PLUGINS"}},
				{Key: ProjectIdle, Title: "Idle timeout", About: "How long to keep project extensions running after all project sessions become idle.",
					Default: 15 * time.Minute, Unit: time.Minute, Min: config.Bound(time.Minute), Max: config.Bound(24 * time.Hour),
					Advanced: true},
				{Key: ForkTools, Title: "Background run tools", About: "Agent tools available to extension background runs.",
					Help: "List tool names under each extension name. Approvals are denied in background runs.", Default: map[string]any{},
					Empty: true, Advanced: true, Entry: &config.Entry{Noun: "extension", Name: "Extension", Fields: []config.Setting{
						{Key: "", Title: "Tools", About: "Agent tools allowed in background runs.", Default: []string{}, Need: true}}}},
			},
		},
	})
}
