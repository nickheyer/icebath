package config

const (
	Key = "security"
	// The profile is audited on its own as a server starts
	Startup = Key + ".audit_on_start"
	// How often a running server audits the profile again, only at its start for zero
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
