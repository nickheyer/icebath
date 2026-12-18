package httpx

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestDialTunnelReportsCancellationAndKeepsTrailingBytes(t *testing.T) {
	t.Run("canceled_during_connect", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		accepted := make(chan net.Conn, 1)
		go func() {
			c, err := ln.Accept()
			if err == nil {
				accepted <- c
			}
		}()

		ctx, cancel := context.WithCancel(context.Background())
		proxyURL := &url.URL{Scheme: "http", Host: ln.Addr().String()}
		done := make(chan error, 1)
		go func() {
			conn, err := DialTunnel(ctx, &net.Dialer{Timeout: 5 * time.Second}, proxyURL, "collector.example:4317", "icebath-test")
			if conn != nil {
				conn.Close()
			}
			done <- err
		}()

		select {
		case c := <-accepted:
			defer c.Close()
		case <-time.After(time.Second):
			t.Fatal("proxy listener never accepted connection")
		}
		cancel()

		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("DialTunnel error = %v, want context.Canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("DialTunnel did not return within 1s after cancellation")
		}
	})

	t.Run("trailing_bytes_readable_through_tunneled", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		const payload = "hello-after-connect"
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = http.ReadRequest(bufio.NewReader(c))
			_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n"+payload)
		}()

		proxyURL := &url.URL{Scheme: "http", Host: ln.Addr().String()}
		conn, err := DialTunnel(context.Background(), &net.Dialer{Timeout: 5 * time.Second}, proxyURL, "collector.example:4317", "icebath-test")
		if err != nil {
			t.Fatalf("DialTunnel failed: %v", err)
		}
		defer conn.Close()
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(conn, buf); err != nil {
			t.Fatalf("reading trailing bytes failed: %v", err)
		}
		if string(buf) != payload {
			t.Fatalf("read %q, want %q", string(buf), payload)
		}
	})
}
