//go:build !unix

package client

// inspect finds nothing to check where the control channel is not a socket in the settings folder: a named pipe is guarded by its
// access list, which the server sets and the pipe client verifies.
func inspect(string) *Unsafe {
	return nil
}
