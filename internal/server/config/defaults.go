package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Server",
		About:  "The address and password apps use to reach icebath",
		Group:  config.GroupApp,
		Order:  40,
		Settings: []config.Setting{
			{Key: Address, Title: "Address", About: "The address and port the server listens on.",
				Help: "Such as 127.0.0.1:" + Port + ". Only this computer can reach an address that starts with 127.", Default: "127.0.0.1:" + Port,
				Env: []string{AddressVariable}, Apply: config.Restart},
			{Key: Token, Title: "Password", About: "The password apps connect with.", Help: "icebath makes one the first time the server starts.", Default: "",
				Secret: true, Apply: config.Restart},
			{Key: PublicURL, Title: "Public address", About: "The address other icebaths reach this server at.",
				Help: "Such as https://spark.example.com. Rooms of other icebaths seat your profiles through it, over https unless it is on " +
					"this computer.", Default: "", Zero: "Not reachable", Starts: []string{"https://", "http://"}},
			{Key: KillGrace, Title: "Processes stop", About: "How long the processes left get to end once the server stopped, before they are killed.",
				Help: "For the first process of a container, every other process in it. For a server under the init of a container, the " +
					"processes orphaned below it.", Default: 3 * time.Second, Zero: "Right away", Env: []string{"ICEBATH_KILL_GRACE"},
				Min: config.Bound(0), Advanced: true},
			{Key: OpenFiles, Title: "Open files", About: "How many files and connections icebath asks the system to let it hold open at once.",
				Help: "Raised as icebath starts, up to what the system allows this user. Many sessions, chat apps and servers each hold " +
					"some open.", Default: 4096, Zero: "As given", Counts: "files", Least: config.Num(0), Most: config.Num(1 << 20),
				Apply: config.Restart, Advanced: true},
			{Key: Arenas, Title: "Memory arenas", About: "Most pools of memory the C code of icebath may take, so memory grows less on Linux.",
				Help:    "It holds where that code uses the memory allocator of glibc. MALLOC_ARENA_MAX given as icebath starts wins over it.",
				Default: 4, Zero: "As glibc decides", Counts: "arenas", Least: config.Num(0), Most: config.Num(1024),
				Apply: config.Restart, Advanced: true},
		},
	}})
}
