package config

const (
	Key = "security"
	// Interval is how often a server audits the profile, from its start. Zero never audits on its own.
	Interval = Key + ".audit_interval"
	// Least severity of a finding the person is told of without opening the audit, or never
	Notify = Key + ".notify"
	// Checks the audit never runs, each by its name or the start of names before a dot
	Skip = Key + ".skip"
	// Findings the person looked at and chose to keep, by their ids, which count for nothing
	Dismissed = Key + ".dismissed"
)

// Value of Notify that tells the person of nothing
const Never = "never"
