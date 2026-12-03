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
		{Key: Topic, Title: "Topic", About: "The topic that you publish to and the agent reads.",
			Help:    "Anyone who knows the name of a topic on a public server can read and publish it, so pick one that is hard to guess.",
			Default: "", Env: []string{"NTFY_TOPIC"}},
		{Key: Server, Title: "Server", About: "The address of the ntfy server.", Default: DefaultServer,
			Starts: []string{"http://", "https://"}, Env: []string{"NTFY_SERVER_URL"}},
		{Key: Token, Title: "Token", About: "The access token, or the user name and password, of your account on the server.",
			Help: "Needed only when the topic is protected: a token that starts with tk, or a user name and a password with a colon " +
				"between them.", Default: "", Secret: true, Env: []string{"NTFY_TOKEN"}},
		{Key: Publish, Title: "Answer topic", About: "The topic that answers are published on.",
			Help: "Set it to keep what you write and what the agent answers on two topics.", Default: "", Empty: true, Follows: Topic,
			Env: []string{"NTFY_PUBLISH_TOPIC"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "ntfy", gatewayconfig.Has{})...)
	settings = append(settings, config.Setting{Key: Markdown, Title: "Markdown",
		About: "Send answers as Markdown, which the ntfy apps show formatted.",
		Help:  "Turn it off for an app that shows the marks as they are, and answers go as plain text.", Default: true,
		Env: []string{"NTFY_MARKDOWN"}, Advanced: true})
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "ntfy",
		About:    "A topic of an ntfy server",
		Order:    200,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
