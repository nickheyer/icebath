package sessions

import (
	"context"
	"net"
	"os"
	"strings"

	"connectrpc.com/connect/v2"
)

// OnThisMachine reports whether the client of the request runs on this machine: in this process, or connected from this machine's
// loopback and naming this machine
func OnThisMachine(ctx context.Context, host string) bool {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok || info.PeerAddr == "" {
		return true
	}
	address, _, err := net.SplitHostPort(info.PeerAddr)
	if err != nil {
		address = info.PeerAddr
	}
	if ip := net.ParseIP(address); ip == nil || !ip.IsLoopback() {
		return false
	}
	name, err := os.Hostname()
	return err == nil && host != "" && strings.EqualFold(host, name)
}
