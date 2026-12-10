package config

const (
	Key = "security"
	// Interval sets how often a server audits the profile (0 disables periodic audits).
	Interval = Key + ".audit_interval"
	// Notify sets the minimum finding severity for automatic user notifications, or "never".
	Notify = Key + ".notify"
	// Skip lists check names or dot prefixes to exclude from audits.
	Skip = Key + ".skip"
	// Dismissed lists accepted finding IDs excluded from totals.
	Dismissed = Key + ".dismissed"
)

// Never disables automatic security audit notifications.
const Never = "never"
