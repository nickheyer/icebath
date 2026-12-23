package client

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// pingAnswer is the longest a connection waits for the answer to one of its HTTP/2 pings.
const pingAnswer = 15 * time.Second

// Remote returns a client of the icebath server at address, which may be on another computer. A user name and password in the address
// become HTTP Basic authentication on every request and never reach the transport's URL. Redirects are never followed, with or without
// credentials, so the password never reaches a third party. env supplies the proxy and certificate environment of the connection, and
// a nil env reads the environment of this process.
func Remote(address string, id *Identity, env httpx.Env) *connect.Client {
	conn, _ := Dial(address, id, env)
	return conn
}

// Dial is Remote with what frees the connection. A client that waits for its server (Identity's wait) gets a transport of its own, and
// free closes the connections that transport keeps open. A client with no wait shares the transport of its environment, which outlives
// it, and free does nothing. The caller calls free once it is done with the client.
func Dial(address string, id *Identity, env httpx.Env) (conn *connect.Client, free func()) {
	if env == nil {
		env = os.Getenv
	}
	shared := httpx.Transport(env)
	transport := lively(shared, address, id.waited())
	free = func() {}
	if transport != shared {
		free = transport.CloseIdleConnections
	}
	parsed, err := url.Parse(address)
	if err != nil || parsed.User == nil {
		return connected(connecthttp.NewTransport(&http.Client{Transport: transport, CheckRedirect: unfollowed}, address), id, nil), free
	}
	user := parsed.User
	parsed.User = nil
	return connected(connecthttp.NewTransport(&http.Client{Transport: authorized{user: user, next: transport}, CheckRedirect: unfollowed},
		parsed.String()), id, nil), free
}

// authorized puts HTTP Basic authentication from user on each request. A client that uses it must not follow redirects.
type authorized struct {
	user *url.Userinfo
	next http.RoundTripper
}

func (a authorized) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	password, _ := a.user.Password()
	request.SetBasicAuth(a.user.Username(), password)
	return a.next.RoundTrip(request)
}

// unfollowed refuses every HTTP redirect, so a call fails rather than forwarding its credentials.
func unfollowed(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// keptAlive returns a dial function with TCP keepalives that notice a dead peer within about wait.
func keptAlive(wait time.Duration) func(ctx context.Context, network, address string) (net.Conn, error) {
	return httpx.Dialing(&net.Dialer{Timeout: 30 * time.Second, KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: wait / 2,
		Interval: max(wait/6, time.Second), Count: 3}})
}

// lively gives shared, when wait is set, HTTP/2 pings every wait with an answer bounded by pingAnswer, TCP keepalives, and unencrypted
// HTTP/2 for an http address the connection reaches directly. With no wait it returns shared unchanged.
func lively(shared *http.Transport, address string, wait time.Duration) *http.Transport {
	if wait = Waited(wait); wait == 0 {
		return shared
	}
	transport := shared.Clone()
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: wait, PingTimeout: min(wait, pingAnswer)}
	transport.DialContext = keptAlive(wait)
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "http" {
		return transport
	}
	// Unencrypted HTTP/2 needs a direct connection, and a transport without a proxy function always dials directly.
	if transport.Proxy == nil {
		transport.Protocols = cleartext()
		return transport
	}
	if proxy, err := transport.Proxy(&http.Request{URL: parsed}); err == nil && proxy == nil {
		transport.Protocols = cleartext()
	}
	return transport
}

// cleartext returns the protocols of a direct http connection: HTTP/2, with and without TLS.
func cleartext() *http.Protocols {
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)
	return protocols
}
