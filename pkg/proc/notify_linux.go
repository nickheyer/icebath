//go:build linux

package proc

import (
	"net"
	"time"
)

// notify writes message to the systemd notification socket at address without blocking. A leading @ names an abstract socket.
func notify(address, message string) bool {
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: address, Net: "unixgram"})
	if err != nil {
		return false
	}
	defer conn.Close()
	// A full receiver buffer must not stall the caller.
	conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	_, err = conn.Write([]byte(message))
	return err == nil
}
