package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	// Each Microsoft Graph subscription keeps the secret that proves its notifications genuine.
	cfg.Register(config.Credentials{Files: []config.CredentialFile{{Path: "msgraph/subscriptions.json"}}})
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Microsoft Graph",
		About: "Microsoft 365 application access",
		Group: config.GroupSessions,
		Order: 74,
		Settings: []config.Setting{
			{Key: TenantID, Title: "Tenant ID", About: "Tenant ID for the app registration.",
				Help: "Leave empty to use the Teams tenant.", Default: "", Empty: true,
				Env: []string{"MSGRAPH_TENANT_ID"}},
			{Key: ClientID, Title: "App ID", About: "Application ID for Microsoft Graph access.",
				Help:    "An administrator must grant the required Graph permissions. Leave empty to use the Teams app.",
				Default: "", Empty: true, Env: []string{"MSGRAPH_CLIENT_ID"}},
			{Key: ClientSecret, Title: "Client secret", About: "Client secret for the app registration.", Default: "", Secret: true,
				Empty: true, Env: []string{"MSGRAPH_CLIENT_SECRET"}},
			{Key: NotificationURL, Title: "Notification address", About: "Public HTTPS URL for subscription notifications.",
				Help: "Leave empty to append /api/msgraph/notify to the server's public URL. Use a tunnel or proxy for HTTPS.", Default: "", Empty: true, Starts: []string{"https://", "http://"}},
			{Key: AllowedSources, Title: "Allowed sources", About: "CIDR ranges allowed to send notifications.",
				Help: "Required for remote access. Use the notification source ranges published for Microsoft 365.", Default: []string{}, Empty: true, Env: []string{"MSGRAPH_WEBHOOK_ALLOWED_SOURCE_CIDRS"}},
			{Key: ClientState, Title: "Notification secret", About: "Shared notification secret to use instead of generating one per subscription.",
				Help:    "Microsoft includes this value in each notification for verification. Maximum 128 characters.",
				Default: "", Secret: true, Empty: true, Env: []string{"MSGRAPH_WEBHOOK_CLIENT_STATE"}, Advanced: true},
			{Key: RenewWithin, Title: "Renewal window", About: "Renew subscriptions this long before they expire.",
				Help:    "Renewals use the maximum lifetime allowed for each resource. Microsoft does not renew subscriptions automatically.",
				Default: 24 * time.Hour, Min: config.Bound(10 * time.Minute), Advanced: true},
			{Key: Authority, Title: "Sign-in address", About: "Microsoft authentication URL.", Default: "",
				Empty: true, Starts: []string{"https://", "http://"}, Env: []string{"MSGRAPH_AUTHORITY_URL"}, Advanced: true},
			{Key: Scope, Title: "Token scope", About: "Scope requested for the access token.", Default: DefaultScope,
				Env: []string{"MSGRAPH_SCOPE"}, Advanced: true},
			{Key: GraphURL, Title: "Graph address", About: "Microsoft Graph API base URL.", Default: DefaultGraphURL,
				Starts: []string{"https://", "http://"}, Advanced: true},
			{Key: MaxBody, Title: "Batch size limit", About: "Maximum size of an incoming notification batch.",
				Default: 1 << 20, Counts: config.Bytes, Least: config.Num(1024), Advanced: true},
			{Key: Receipts, Title: "Deduplication cache", About: "Recent notifications to remember when filtering duplicates.",
				Default: 5000, Counts: "notifications", Least: config.Num(100), Advanced: true},
		},
	}})
}
