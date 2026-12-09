package sessions

// deferredPrefix, replacementPrefix, closePrefix and adoptedPrefix begin the state_meta keys for the runtime authority records, and
// listRevisionKey is the state_meta key for the session list counter. Each record is read by its exact key only. No prefix has a
// character that LIKE or GLOB reads as a wildcard, so a pattern made from a prefix and one wildcard matches exactly the keys that start
// with that prefix
const (
	// A model or reasoning pick that waits for the end of the session's turn, after the prefix and the session id
	deferredPrefix = "deferred-pick:"
	// The input a replacement retired, after the prefix and the fingerprint of the replacing input's sender, session and request id
	replacementPrefix = "replacement:"
	// A session close that a client window requested and that has not run, after the prefix and the session id
	closePrefix = "viewer-close:"
	// The binding for an adopted session that an import, adoption or restore made without a receipt, after the prefix and the session id
	adoptedPrefix = "adopted:"
	// Count of the changes to the fields that a session list shows, which a list compares to tell whether it is current
	listRevisionKey = "sessions_list_revision"
)
