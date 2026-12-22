package config

const (
	Key = "security"
	// Interval sets how often a server audits the profile (0 disables periodic audits).
	Interval = Key + ".audit_interval"
	// Notify sets the minimum finding severity for automatic user notifications, or "never".
	Notify = Key + ".notify"
	// Skip lists check names or dot prefixes to exclude from audits.
	Skip = Key + ".skip"
	// Dismissed lists the dismissed findings of the profile's own checks, which SecurityService.Dismiss writes.
	Dismissed = Key + ".dismissed"
)

// Settings every profile shares about the findings of the checks that inspect the server's computer.
const (
	HostKey = "security_host"
	// HostDismissed lists the dismissed findings of the checks that inspect the server's computer, dismissed for every profile, which
	// SecurityService.Dismiss writes.
	HostDismissed = HostKey + ".dismissed"
)

// Never disables automatic security audit notifications.
const Never = "never"
