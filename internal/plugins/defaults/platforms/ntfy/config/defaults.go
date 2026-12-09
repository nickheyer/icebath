package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access ntfy has: a topic tells nothing of who publishes to it, so the topic itself stands for the sender
var Shape = access.Shape{Env: "NTFY", ID: "the name of a topic"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: Topic, Title: "Topic", About: "Topic for incoming messages.",
			Help:    "On public servers, anyone who knows the topic name can read and publish messages. Choose a name that is hard to guess.",
			Default: "", Env: []string{"NTFY_TOPIC"}},
		{Key: Server, Title: "Server", About: "ntfy server URL.", Default: DefaultServer,
			Starts: []string{"http://", "https://"}, Env: []string{"NTFY_SERVER_URL"}},
		{Key: Token, Title: "Token", About: "Access token or username:password for the server.",
			Help: "Required only for protected topics. Use a token starting with tk or username:password.", Default: "", Secret: true, Env: []string{"NTFY_TOKEN"}},
		{Key: Publish, Title: "Reply topic", About: "Topic for outgoing replies.",
			Help: "Set to separate incoming messages from replies.", Default: "", Empty: true, Follows: Topic,
			Env: []string{"NTFY_PUBLISH_TOPIC"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "ntfy", gatewayconfig.Has{})...)
	settings = append(settings, config.Setting{Key: Markdown, Title: "Markdown",
		About: "Format replies using Markdown.",
		Help:  "Disable for plain text replies in apps without Markdown support.", Default: true,
		Env: []string{"NTFY_MARKDOWN"}, Advanced: true})
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "ntfy",
		About:    "Chat through an ntfy topic",
		Order:    200,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
