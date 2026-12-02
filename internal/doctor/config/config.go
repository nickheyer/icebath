package config

const (
	Key = "doctor"
	// Longest a check that is not live may take before it is stopped and said to have taken too long
	Timeout = Key + ".timeout"
	// Longest a live check may take, such as a short reply of a model or a voice spoken and heard back
	LiveTimeout = Key + ".live_timeout"
	// Longest a repair may take, such as a program downloaded again
	RepairTimeout = Key + ".repair_timeout"
	// Most checks that run at once
	Parallel = Key + ".parallel"
	// Findings the person accepts as they are, each the name of its check and its own after a slash, which no report counts again
	Dismissed = Key + ".dismissed"
)
