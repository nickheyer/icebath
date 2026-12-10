package config

// ProtectedStores lists home-relative paths that file and shell tools must not overwrite or delete without confirmation.
var ProtectedStores = []string{"sessions.db", "state.db", "sessions", "browser-profile", "webapp", "mcp-tokens", "vault", "pairing",
	"platforms/pairing", "whatsapp/session", "platforms/whatsapp/session", "matrix/store", "platforms/matrix/store"}
