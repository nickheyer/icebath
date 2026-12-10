package httpx

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
)

// TestUnaddressed verifies that URLs and network addresses are stripped from connection errors.
func TestUnaddressed(t *testing.T) {
	const at = "10.1.2.3:8644"
	addr, err := net.ResolveTCPAddr("tcp", at)
	if err != nil {
		t.Fatal(err)
	}
	refused := os.NewSyscallError("connect", syscall.ECONNREFUSED)
	for _, c := range []struct {
		err  error
		want string
	}{
		{&net.OpError{Op: "listen", Net: "tcp", Addr: addr, Err: os.NewSyscallError("bind", syscall.EADDRINUSE)}, "bind: address already in use"},
		{&net.OpError{Op: "listen", Net: "tcp", Err: &net.AddrError{Err: "missing port in address", Addr: at}}, "missing port in address"},
		{&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: at}}, "no such host"},
		{&url.Error{Op: "Post", URL: "http://" + at + "/hook", Err: &net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: refused}},
			"connect: connection refused"},
		{errors.New("plain"), "plain"},
	} {
		said := Unaddressed(c.err).Error()
		if said != c.want || strings.Contains(said, at) {
			t.Errorf("Unaddressed(%v) = %q, want %q", c.err, said, c.want)
		}
	}
}

// TestSaid verifies that expanded addresses and hosts in errors are replaced with their unexpanded text.
func TestSaid(t *testing.T) {
	inner := errors.New("connect: connection refused")
	err := &url.Error{Op: "Post", URL: "http://10.1.2.3:8644/v1/sessions", Err: inner}
	said := Said(err, "http://10.1.2.3:8644", "${BASE}")
	if said.Error() != `Post "${BASE}/v1/sessions": connect: connection refused` || !errors.Is(said, inner) {
		t.Errorf("Said() = %q", said)
	}
	if Said(err, "http://10.1.2.3:8644", "http://10.1.2.3:8644") != error(err) || Said(nil, "a", "b") != nil {
		t.Error("identical used and shown addresses should return the original error")
	}
	// Wrapped dial errors also strip repeated IP addresses and hosts.
	dial := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(10, 1, 2, 3), Port: 8644}, Err: inner}
	wrapped := fmt.Errorf("The API could not be reached: %w", &url.Error{Op: "Get", URL: "http://10.1.2.3:8644/health", Err: dial})
	if got := Said(wrapped, "http://10.1.2.3:8644", "${BASE}").Error(); got != `The API could not be reached: Get "${BASE}/health": `+
		"connect: connection refused" || strings.Contains(got, "10.1.2.3") {
		t.Errorf("Said(wrapped) = %q", got)
	}
	if got := Said(errors.New("no answer from 10.1.2.3:8644"), "http://10.1.2.3:8644", "${BASE}").Error(); strings.Contains(got, "10.1.2.3") {
		t.Errorf("Said(host) = %q still contains host", got)
	}
}
