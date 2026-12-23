package config

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Shape defines QQ bot access capabilities.
var Shape = access.Shape{Env: "QQ", Groups: true, Mentions: true, ID: "a QQ open ID for this bot"}

func Register(cfg *config.Config) {
	// A bot made from a QR scan keeps its app ID and secret in bot.json in the chat app's folder.
	cfg.Register(config.Credentials{Files: []config.CredentialFile{{Path: "gateway/" + Name + "/bot.json"}}})
	settings := []config.Setting{
		{Key: AppID, Title: "App ID", About: "QQ bot app ID.",
			Help: "To create a bot, leave the ID and secret empty, then scan the code with QQ.", Default: "",
			Empty: true, Env: []string{"QQ_APP_ID"}},
		{Key: ClientSecret, Title: "Client secret", About: "Bot app secret.", Default: "", Secret: true, Empty: true,
			Env: []string{"QQ_CLIENT_SECRET"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "QQ", gatewayconfig.Has{Reactions: true, Off: true, Quotes: true})...)
	settings = append(settings,
		config.Setting{Key: Markdown, Title: "Markdown", About: "Use Markdown for replies when the bot has permission.",
			Help: "Falls back to plain text if QQ has not granted Markdown access.", Default: true,
			Env: []string{"QQ_MARKDOWN"}},
		config.Setting{Key: Sandbox, Title: "Sandbox", About: "Use QQ's test servers.", Default: false,
			Env: []string{"QQ_SANDBOX"}, Advanced: true},
		config.Setting{Key: APIURL, Title: "Address", About: "QQ API base URL.", Default: DefaultAPIURL,
			Starts: []string{"http://", "https://"}, Env: []string{"QQ_API_URL"}, Advanced: true},
		config.Setting{Key: SandboxURL, Title: "Sandbox address", About: "QQ sandbox API URL.",
			Default: DefaultSandboxURL, Starts: []string{"http://", "https://"}, Env: []string{"QQ_SANDBOX_URL"}, Advanced: true},
		config.Setting{Key: TokenURL, Title: "Sign-in address", About: "Bot authentication URL.", Default: DefaultTokenURL,
			Starts: []string{"http://", "https://"}, Env: []string{"QQ_TOKEN_URL"}, Advanced: true},
		config.Setting{Key: PortalURL, Title: "Portal address", About: "Portal URL for creating a bot by scanning a code.",
			Default: DefaultPortalURL, Starts: []string{"http://", "https://"}, Env: []string{"QQ_PORTAL_URL"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "QQ",
		About:    "Your QQ bot",
		Order:    170,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
