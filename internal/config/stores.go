package config

// Home paths the agent must not rewrite with the file tools or destroy from the shell without a prompt: the session stores and the
// credential trees. Control files such as config.yaml are not here: the user may ask to edit them
var ProtectedStores = []string{"sessions.db", "state.db", "sessions", "browser-profile", "webapp", "mcp-tokens", "vault", "pairing",
	"platforms/pairing", "whatsapp/session", "platforms/whatsapp/session", "matrix/store", "platforms/matrix/store"}
