package kernel

// dumpOnSignal listens for nothing on Windows, which has no user signal such as SIGUSR2 to ask a running process for its stacks; the
// shutdown watchdog still dumps every goroutine when a stop hangs.
func dumpOnSignal(string) (stop func()) {
	return func() {}
}
