package failure

// Crashed is the failure code of a reply that ended because code it ran panicked.
const Crashed Code = "internal_error"

// Crash is the error a reply or summary ends with when code it ran panicked. icebath recovers the panic, writes its stack to the
// profile's error log and keeps every other session running, so only the reply that hit it fails.
type Crash struct {
	// Doing names the step that panicked, in words that complete "while ...".
	Doing string
	// Value is the recovered panic value. It goes to the log, never to the person.
	Value any
}

func (c *Crash) Error() string {
	doing := c.Doing
	if doing == "" {
		doing = "running this reply"
	}
	return "icebath hit an internal error while " + doing + " and kept running. Type /logs --level error to see what failed."
}
