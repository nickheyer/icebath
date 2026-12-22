package remote

import (
	"net"
	"strings"
	"testing"
)

// TestTheLinkIsWhereAnotherComputerReachesTheServer verifies the link for a public address, a listener on every interface, a listener
// on one network address, a loopback listener the Address setting chose or a program chose, no listener at all, and no password.
func TestTheLinkIsWhereAnotherComputerReachesTheServer(t *testing.T) {
	const password = "server-password"
	for _, tc := range []struct {
		name, public, listen, configured string
		url, address, problem            string
	}{
		{name: "public https", public: "https://icebath.example.com/", listen: "127.0.0.1:7433", configured: "127.0.0.1:7433",
			url: "https://icebath:server-password@icebath.example.com", address: "https://icebath.example.com"},
		{name: "public host", public: "spark.lan:7433", listen: "127.0.0.1:7433", configured: "127.0.0.1:7433",
			url: "http://icebath:server-password@spark.lan:7433", address: "http://spark.lan:7433"},
		{name: "public with credentials", public: "https://someone:other@icebath.example.com/base?x=1", listen: "0.0.0.0:7433",
			url: "https://icebath:server-password@icebath.example.com/base", address: "https://icebath.example.com/base"},
		{name: "public not an address", public: "ftp://icebath.example.com", listen: "0.0.0.0:7433", problem: "server.public_url is not"},
		{name: "one network address", listen: "192.168.1.20:7433", configured: "192.168.1.20:7433",
			url: "http://icebath:server-password@192.168.1.20:7433", address: "http://192.168.1.20:7433"},
		{name: "loopback the setting chose", listen: "127.0.0.1:7433", configured: "127.0.0.1:7433",
			problem: "Set server.address to 0.0.0.0:7433 and restart"},
		{name: "loopback on a port the system picked", listen: "127.0.0.1:41000", configured: "localhost:0",
			problem: "Set server.address to 0.0.0.0:0 and restart"},
		{name: "loopback a program chose", listen: "127.0.0.1:41000", configured: "127.0.0.1:7433",
			problem: "The program that runs it chose that address. Set server.public_url"},
		{name: "ipv6 loopback", listen: "[::1]:7433", configured: "[::1]:7433", problem: "listens only on [::1]:7433"},
		{name: "no listener", public: "https://icebath.example.com", problem: "listens on no network address"},
	} {
		linked := Link(tc.public, tc.listen, tc.configured, password)
		switch {
		case tc.problem != "":
			if !strings.Contains(linked.Problem, tc.problem) || linked.URL != "" {
				t.Errorf("%s: Link() = %+v, want no link and a problem saying %q", tc.name, linked, tc.problem)
			}
		case linked.Problem != "" || linked.URL != tc.url || linked.Address != tc.address || linked.Password != password:
			t.Errorf("%s: Link() = %+v, want %s at %s", tc.name, linked, tc.url, tc.address)
		}
	}
}

// TestALinkOnEveryInterfaceUsesAnAddressOfThisComputer verifies that a server listening on every interface is linked at an address of
// this computer that another computer reaches, with an IPv6 address in brackets, or says there is none.
func TestALinkOnEveryInterfaceUsesAnAddressOfThisComputer(t *testing.T) {
	reached := reachable()
	for _, listen := range []string{"0.0.0.0:7433", "[::]:7433", ":7433"} {
		linked := Link("", listen, "0.0.0.0:7433", "pw")
		if reached == "" {
			if !strings.Contains(linked.Problem, "no network address another computer can reach") {
				t.Errorf("Link(%q) on a computer with no reachable address = %+v", listen, linked)
			}
			continue
		}
		want := "http://" + net.JoinHostPort(reached, "7433")
		if linked.Problem != "" || linked.Address != want || linked.URL != "http://icebath:pw@"+net.JoinHostPort(reached, "7433") {
			t.Errorf("Link(%q) = %+v, want %s", listen, linked, want)
		}
		if ip := net.ParseIP(reached); ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || !ip.IsGlobalUnicast() {
			t.Errorf("reachable() = %q, want a global unicast address other computers reach", reached)
		}
	}
}

// TestALinkNeedsThePassword verifies that a server without a password yet gets its address and no link.
func TestALinkNeedsThePassword(t *testing.T) {
	linked := Link("", "192.168.1.20:7433", "192.168.1.20:7433", "")
	if linked.URL != "" || linked.Address != "http://192.168.1.20:7433" || !strings.Contains(linked.Problem, "has no password") {
		t.Fatalf("Link() without a password = %+v, want the address and no link", linked)
	}
}
