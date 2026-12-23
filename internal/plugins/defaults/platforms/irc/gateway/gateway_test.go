package gateway

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	ircconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/irc/config"
)

func TestParse(t *testing.T) {
	l := parse("@time=1 :ada!~a@host PRIVMSG #chan :hello : there\r\n")
	if nick, mask := l.who(); nick != "ada" || mask != "~a@host" || l.command != "PRIVMSG" || len(l.params) != 2 || l.params[1] != "hello : there" {
		t.Errorf("unexpected parsed line: %+v", l)
	}
	if l := parse("PING :irc.example"); l.command != "PING" || l.params[0] != "irc.example" {
		t.Errorf("unexpected parsed PING: %+v", l)
	}
	long := strings.Repeat("word ", 200)
	for _, part := range wrapped(long, lineLimit) {
		if len(part) > lineLimit {
			t.Errorf("wrapped part length %d exceeds limit %d", len(part), lineLimit)
		}
	}
	if parts := wrapped(strings.Repeat("é", 300), lineLimit); len(parts) != 2 || !strings.HasPrefix(parts[1], "é") {
		t.Errorf("UTF-8 character split unexpectedly: %d parts", len(parts))
	}
}

// serve starts a single-client mock IRC server returning lines read and accepting lines to send.
func serve(t *testing.T) (address string, read chan string, say chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	read, say = make(chan string, 64), make(chan string, 16)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		go func() {
			for line := range say {
				conn.Write([]byte(line + "\r\n"))
			}
		}()
		lines := bufio.NewScanner(conn)
		taken := false
		for lines.Scan() {
			line := lines.Text()
			read <- line
			switch {
			case strings.HasPrefix(line, "NICK ") && !taken:
				taken = true
				say <- ":irc.test 433 * icebot :Nickname is already in use"
			case strings.HasPrefix(line, "NICK "):
				say <- ":irc.test 001 " + strings.TrimPrefix(line, "NICK ") + " :Welcome"
			}
		}
	}()
	return listener.Addr().String(), read, say
}

// expect waits for a line starting with start on read.
func expect(t *testing.T, read chan string, start string) string {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case line := <-read:
			if strings.HasPrefix(line, start) {
				return line
			}
		case <-deadline:
			t.Fatalf("timed out waiting for line starting with %q", start)
		}
	}
}

func TestIRC(t *testing.T) {
	address, read, say := serve(t)
	host, port, _ := net.SplitHostPort(address)
	number, _ := strconv.Atoi(port)
	cfg := gatewaytest.Config(t, ircconfig.Register, map[string]any{ircconfig.Server: host, ircconfig.Port: number, ircconfig.TLS: false,
		ircconfig.Nickname: "icebot", ircconfig.NickServPassword: "hunter2", ircconfig.Channels: []string{"#one,two"}})
	platform := gatewaytest.Platform(t, Register)
	if !platform.Ready(cfg) {
		t.Fatal("expected platform to be ready with server and nickname")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	// Retry nick with an underscore suffix after 433, identify with NickServ, and join configured channels.
	expect(t, read, "NICK icebot_")
	expect(t, read, "PRIVMSG NickServ :IDENTIFY hunter2")
	expect(t, read, "JOIN #one")
	expect(t, read, "JOIN #two")
	if who := conn.(gateway.Identified).Identity(); who.Name != "icebot_" {
		t.Errorf("unexpected identity name: %q", who.Name)
	}

	say <- "PING :are-you-there"
	expect(t, read, "PONG :are-you-there")
	say <- ":ada!~a@host PRIVMSG #One :icebot_: what is the time"
	got := heard.Next(t)
	if got.Chat.ID != "#one" || got.Chat.Kind != gateway.Channel || got.Text != "what is the time" || !got.Mentioned || got.From.ID != "ada" ||
		got.From.Aliases[0] != "~a@host" {
		t.Errorf("unexpected channel message: %+v", got)
	}
	say <- ":ada!~a@host PRIVMSG #one :nothing for the bot"
	if got := heard.Next(t); got.Mentioned {
		t.Errorf("expected Mentioned=false for unaddressed channel message: %+v", got)
	}
	say <- ":ada!~a@host PRIVMSG icebot_ :\x01ACTION waves\x01"
	if got := heard.Next(t); got.Chat.Kind != gateway.Direct || got.Chat.ID != "ada" || got.Text != "* ada waves" || !got.Mentioned {
		t.Errorf("unexpected direct action message: %+v", got)
	}
	say <- ":ada!~a@host PRIVMSG icebot_ :\x01VERSION\x01"

	if _, err := conn.Send(context.Background(), gateway.Chat{ID: "#one"}, gateway.Outgoing{Text: "first line\n\nsecond line"}); err != nil {
		t.Fatal(err)
	}
	if line := expect(t, read, "PRIVMSG #one"); line != "PRIVMSG #one :first line" {
		t.Errorf("unexpected first line: %q", line)
	}
	if line := expect(t, read, "PRIVMSG #one"); line != "PRIVMSG #one :second line" {
		t.Errorf("unexpected second line: %q", line)
	}
	if _, err := conn.Send(context.Background(), gateway.Chat{ID: "bad nick"}, gateway.Outgoing{Text: "x"}); err == nil {
		t.Error("expected invalid target error")
	}
}

// TestTagValues verifies IRCv3 tag values escape the five reserved characters and decode back to the original text.
func TestTagValues(t *testing.T) {
	value := "a;b c\\d\re\nf"
	want := `a\:b\sc\\d\re\nf`
	if got := escaped(value); got != want {
		t.Errorf("escaped(%q) = %q, want %q", value, got, want)
	}
	if got := unescaped(want); got != value {
		t.Errorf("unescaped(%q) = %q, want %q", want, got, value)
	}
}
