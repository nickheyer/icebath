package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Catalog of extensions icebath reads when no other address is set
const DefaultCatalog = "https://icebath.app/api/extension-catalog.json"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{
		{
			Key:   Key,
			Title: "Extensions",
			About: "Add extensions and turn them on or off",
			Group: config.GroupAbilities,
			Order: 65,
			Settings: []config.Setting{
				{Key: AutoApply, Title: "Autoupdate", About: "Put extension updates in without asking.",
					Help: "An update still asks first when it lets an extension do more, needs a value you have not set, builds from source or " +
						"holds something the scan flags.", Default: false},
				{Key: UpdateCheck, Title: "Update check", About: "How often icebath looks for extension updates.", Default: 24 * time.Hour,
					Unit: time.Hour, Zero: "Never", Advanced: true},
				{Key: Scan, Title: "Scan", About: "Check extensions for risky code when they are installed or updated.", Default: true,
					Advanced: true},
				{Key: DownloadLimit, Title: "Download limit", About: "How long an extension download or build may take.", Default: 5 * time.Minute,
					Min: config.Bound(time.Second), Max: config.Bound(time.Hour), DefaultBelow: true, Advanced: true},
				{Key: LoadLimit, Title: "Start limit", About: "How long one extension may take to start.", Default: DefaultLoadLimit,
					Zero: "No limit", Max: config.Bound(10 * time.Minute), Advanced: true},
				{Key: Launcher, Title: "Launcher", About: "The command extension programs run under, such as a sandbox.",
					Help: "Each item is one word of the command, such as firejail then --quiet.", Default: []string{}, Ordered: true,
					Entry: &config.Entry{Noun: "word"}, Advanced: true},
				{Key: Debug, Title: "Debug", About: "Log what extensions write as warnings.",
					Help: "Each extension writes to its own file in the logs folder either way.", Default: false,
					Env: []string{"ICEBATH_EXTENSIONS_DEBUG"}, Advanced: true},
				{Key: CatalogURL, Title: "Catalog", About: "The address of the extension catalog.", Default: DefaultCatalog,
					Starts: []string{"https://"}, Advanced: true},
				{Key: Projects, Title: "Project extensions", About: "Load the extensions a project keeps in the project folder.",
					Help:    "Each asks you before it runs, and again once its files change. A run nobody watches leaves them off.",
					Default: false, Env: []string{"ICEBATH_ENABLE_PROJECT_PLUGINS"}},
				{Key: ProjectIdle, Title: "Project idle", About: "How long a project extension runs once no session of the project is busy.",
					Default: 15 * time.Minute, Unit: time.Minute, Min: config.Bound(time.Minute), Max: config.Bound(24 * time.Hour),
					Advanced: true},
			},
		},
	})
}
