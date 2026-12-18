package httpx

import (
	"errors"
	"fmt"
	"net"
	"net/http"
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

// TestProxyChoicesListsEveryProxyTheSelectorCanPick verifies that ProxyChoices lists the http and https proxies whatever NO_PROXY
// says, leaves out an HTTP_PROXY refused under CGI, and returns a selector that still honours NO_PROXY.
func TestProxyChoicesListsEveryProxyTheSelectorCanPick(t *testing.T) {
	values := map[string]string{"HTTP_PROXY": "http://plain.example.test:3128", "HTTPS_PROXY": "secure.example.test:3129", "NO_PROXY": "*"}
	env := Env(func(name string) string { return values[name] })
	pick, choices := ProxyChoices(env)
	var hosts []string
	for _, choice := range choices {
		hosts = append(hosts, choice.Scheme+"://"+choice.Host)
	}
	if want := []string{"http://plain.example.test:3128", "http://secure.example.test:3129"}; strings.Join(hosts, " ") != strings.Join(want, " ") {
		t.Errorf("ProxyChoices listed %v, want %v", hosts, want)
	}
	request := &http.Request{URL: &url.URL{Scheme: "https", Host: "site.example.test"}}
	if via, err := pick(request); err != nil || via != nil {
		t.Errorf("selector under NO_PROXY=* picked %v, %v, want no proxy", via, err)
	}
	values["NO_PROXY"] = ""
	values["REQUEST_METHOD"] = "GET"
	pick, choices = ProxyChoices(env)
	if len(choices) != 1 || choices[0].Host != "secure.example.test:3129" {
		t.Errorf("ProxyChoices under CGI listed %v, want only the HTTPS proxy", choices)
	}
	if via, err := pick(request); err != nil || via == nil || via.Host != "secure.example.test:3129" {
		t.Errorf("selector under CGI picked %v, %v for an https request, want the HTTPS proxy", via, err)
	}
}

func TestLoopback(t *testing.T) {
	for _, host := range []string{"localhost:8080", "[::1]:80", "::1%lo", "localhost.", "::ffff:127.0.0.1"} {
		if !Loopback(host) {
			t.Errorf("Loopback(%q) = false, want true", host)
		}
	}
	for _, host := range []string{".localhost", "example.com", "10.0.0.1"} {
		if Loopback(host) {
			t.Errorf("Loopback(%q) = true, want false", host)
		}
	}
}
