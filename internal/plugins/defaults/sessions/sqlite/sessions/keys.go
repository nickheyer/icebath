package sessions

// Key prefixes and fixed keys used in state_meta. Prefixes contain no LIKE or GLOB wildcard characters so prefix queries match exactly.
const (
	// Pending model or reasoning pick awaiting turn end, keyed as deferredPrefix + sessionID.
	deferredPrefix = "deferred-pick:"
	// Retired replacement input record, keyed as replacementPrefix + principal/session/request fingerprint.
	replacementPrefix = "replacement:"
	// Pending viewer-initiated session close request, keyed as closePrefix + sessionID.
	closePrefix = "viewer-close:"
	// Adoption binding for an imported or adopted session without a receipt, keyed as adoptedPrefix + sessionID.
	adoptedPrefix = "adopted:"
	// Monotonic counter incremented whenever listed session fields change.
	listRevisionKey = "sessions_list_revision"
)
