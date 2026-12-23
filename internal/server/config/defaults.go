package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Server",
		About:  "Address, password and public URL",
		Group:  config.GroupApp,
		Order:  40,
		Settings: []config.Setting{
			{Key: Address, Title: "Address", About: "Address and port to listen on.",
				Help: "Addresses starting with 127 are accessible only from this computer.", Default: "127.0.0.1:" + Port,
				Env: []string{AddressVariable}, Apply: config.Restart},
			{Key: Token, Title: "Password", About: "Password a client on another computer connects with.",
				Help: "Generated and saved when the server first starts. ICEBATH_SERVER_TOKEN in the server's environment, as in a " +
					"container, sets it instead and is never saved.", Default: "",
				Env: []string{TokenVariable}, Secret: true, Apply: config.Restart},
			{Key: PublicURL, Title: "Public address", About: "Public URL for connections from other icebath instances.",
				Help: "Remote rooms use this URL to reach your profiles. HTTPS is required except on localhost.", Default: "",
				Empty: true, Starts: []string{"https://", "http://"}},
			{Key: KillGrace, Title: "Shutdown grace period", About: "Time for remaining processes to exit before they are killed during shutdown.",
				Help: "When icebath is PID 1, applies to all other container processes. Under a container init, applies to orphaned descendants.", Default: 3 * time.Second, Env: []string{"ICEBATH_KILL_GRACE"},
				Min: config.Bound(0), Advanced: true},
			{Key: OpenFiles, Title: "Open files", About: "Requested limit for open files and connections.",
				Help: "Set at startup, capped by the user's system limit. More sessions and integrations need more open files.", Default: 4096, Empty: true, Counts: "files", Least: config.Num(1), Most: config.Num(1 << 20),
				Apply: config.Restart, Advanced: true},
			{Key: Arenas, Title: "Memory arenas", About: "Maximum C memory allocation arenas, to reduce memory growth on Linux.",
				Help:    "Applies to glibc allocations. MALLOC_ARENA_MAX set at startup overrides this value.",
				Default: 4, Empty: true, Counts: "arenas", Least: config.Num(1), Most: config.Num(1024),
				Apply: config.Restart, Advanced: true},
			{Key: ServiceWatchdog, Title: "Service watchdog", About: "Tells systemd the server is alive so a hung server is restarted.",
				Help: "Applies when systemd starts icebath with WatchdogSec set in the unit.", Default: true, Apply: config.Restart, Advanced: true},
		},
	}})
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: APIKeyVariable}}})
}
