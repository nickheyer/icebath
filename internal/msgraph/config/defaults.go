package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Microsoft Graph",
		About: "The app icebath reaches Microsoft 365 with",
		Group: config.GroupSessions,
		Order: 74,
		Settings: []config.Setting{
			{Key: TenantID, Title: "Organisation", About: "The tenant id of the organisation the app belongs to.",
				Help: "Empty, the one of a chat app of Microsoft, such as Teams, is used.", Default: "", Zero: "From a chat app",
				Env: []string{"MSGRAPH_TENANT_ID"}},
			{Key: ClientID, Title: "App id", About: "The app id of the app registration icebath reaches Graph with.",
				Help: "It needs the Graph permissions of what is subscribed to, granted by an admin. Empty, the app of a chat app of " +
					"Microsoft is used.", Default: "", Zero: "From a chat app", Env: []string{"MSGRAPH_CLIENT_ID"}},
			{Key: ClientSecret, Title: "Client secret", About: "A client secret of that app registration.", Default: "", Secret: true,
				Zero: "From a chat app", Env: []string{"MSGRAPH_CLIENT_SECRET"}},
			{Key: NotificationURL, Title: "Notification address", About: "The https address Microsoft posts the changes subscribed to.",
				Help: "Empty, the public address of the server with /api/msgraph/notify after it. A tunnel or a proxy that adds HTTPS " +
					"forwards it to the server.", Default: "", Zero: "From the server", Starts: []string{"https://", "http://"}},
			{Key: AllowedSources, Title: "Allowed sources", About: "Networks notifications are taken from, such as 52.159.0.0/16.",
				Help: "Needed while the server answers other computers. Microsoft lists the addresses it posts from among those of " +
					"Microsoft 365.", Default: []string{}, Zero: "Any address", Env: []string{"MSGRAPH_WEBHOOK_ALLOWED_SOURCE_CIDRS"}},
			{Key: ClientState, Title: "Notification secret", About: "A secret every subscription carries in place of one made for each.",
				Help:    "Microsoft sends it with each notification to show the notification is Microsoft's. 128 characters at most.",
				Default: "", Secret: true, Zero: "One for each", Env: []string{"MSGRAPH_WEBHOOK_CLIENT_STATE"}, Advanced: true},
			{Key: RenewWithin, Title: "Renew before", About: "How long before the end a subscription is renewed.",
				Help:    "Each renewal lasts as long as Microsoft lets a subscription of that resource last, which it never renews by itself.",
				Default: 24 * time.Hour, Min: config.Bound(10 * time.Minute), Advanced: true},
			{Key: Authority, Title: "Sign-in address", About: "The address the app signs in with Microsoft at.", Default: "",
				Zero: "From a chat app", Starts: []string{"https://", "http://"}, Env: []string{"MSGRAPH_AUTHORITY_URL"}, Advanced: true},
			{Key: Scope, Title: "Token scope", About: "What the app's token is asked for.", Default: DefaultScope,
				Env: []string{"MSGRAPH_SCOPE"}, Advanced: true},
			{Key: GraphURL, Title: "Graph address", About: "The address of Microsoft Graph.", Default: DefaultGraphURL,
				Starts: []string{"https://", "http://"}, Advanced: true},
			{Key: MaxBody, Title: "Largest batch", About: "The largest batch of notifications taken, refused when bigger.",
				Default: 1 << 20, Counts: config.Bytes, Least: config.Num(1024), Advanced: true},
			{Key: Receipts, Title: "Notifications remembered", About: "How many notifications are remembered, so one sent again is taken once.",
				Default: 5000, Counts: "notifications", Least: config.Num(100), Advanced: true},
		},
	}})
}
