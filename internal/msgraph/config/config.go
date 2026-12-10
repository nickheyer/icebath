package config

// Microsoft Graph configuration keys.
const (
	Key = "msgraph"
	// App registration settings; empty fields fall back to a configured Microsoft chat app.
	TenantID     = Key + ".tenant_id"
	ClientID     = Key + ".client_id"
	ClientSecret = Key + ".client_secret"
	Authority    = Key + ".authority"
	Scope        = Key + ".scope"
	GraphURL     = Key + ".graph_url"
	// Public HTTPS webhook URL; defaults to the server public URL.
	NotificationURL = Key + ".notification_url"
	// Allowed source IP/CIDR list; empty permits loopback only when server is bound locally.
	AllowedSources = Key + ".allowed_sources"
	// Optional shared clientState secret used across all subscriptions.
	ClientState = Key + ".client_state"
	// Lead time before expiration to renew subscriptions.
	RenewWithin = Key + ".renew_within"
	// Maximum webhook request body size and deduplication cache capacity.
	MaxBody  = Key + ".max_body"
	Receipts = Key + ".receipts"
)

// Default Microsoft identity and Graph API URLs and scopes.
const (
	DefaultAuthority = "https://login.microsoftonline.com"
	DefaultGraphURL  = "https://graph.microsoft.com/v1.0"
	DefaultScope     = "https://graph.microsoft.com/.default"
)

// NotifyPath is the HTTP route for Microsoft Graph change notifications.
const NotifyPath = "/api/msgraph/notify"
