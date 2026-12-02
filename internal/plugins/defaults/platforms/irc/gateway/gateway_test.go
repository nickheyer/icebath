package gateway

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	ircconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/irc/config"
)

func TestParse(t *testing.T) {
	l := parse("@time=1 :ada!~a@host PRIVMSG #chan :hello : there\r\n")
	if nick, mask := l.who(); nick != "ada" || mask != "~a@host" || l.command != "PRIVMSG" || len(l.params) != 2 || l.params[1] != "hello : there" {
		t.Errorf("the line came apart as %+v", l)
	}
	if l := parse("PING :irc.example"); l.command != "PING" || l.params[0] != "irc.example" {
		t.Errorf("a ping came apart as %+v", l)
	}
	long := strings.Repeat("word ", 200)
	for _, part := range wrapped(long, lineLimit) {
		if len(part) > lineLimit {
			t.Errorf("a part of %d bytes is past what a line carries", len(part))
		}
	}
	if parts := wrapped(strings.Repeat("é", 300), lineLimit); len(parts) != 2 || !strings.HasPrefix(parts[1], "é") {
		t.Errorf("text with no spaces was cut inside a character: %d parts", len(parts))
	}
}

// An IRC server of the test's own, which takes one nick: the lines it reads go to read, and what is put into say goes to the nick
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

// The next line the server read that starts so, the test failed when none comes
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
			t.Fatalf("the server never read a line starting %q", start)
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
		t.Fatal("a profile with a server and a nick is not ready")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	// The nick that was taken is tried again with an underscore, then the nick signs in with NickServ and joins its channels
	expect(t, read, "NICK icebot_")
	expect(t, read, "PRIVMSG NickServ :IDENTIFY hunter2")
	expect(t, read, "JOIN #one")
	expect(t, read, "JOIN #two")
	if who := conn.(gateway.Identified).Identity(); who.Name != "icebot_" {
		t.Errorf("the nick is %q", who.Name)
	}

	say <- "PING :are-you-there"
	expect(t, read, "PONG :are-you-there")
	say <- ":ada!~a@host PRIVMSG #One :icebot_: what is the time"
	got := heard.Next(t)
	if got.Chat.ID != "#one" || got.Chat.Kind != gateway.Channel || got.Text != "what is the time" || !got.Mentioned || got.From.ID != "ada" ||
		got.From.Aliases[0] != "~a@host" {
		t.Errorf("the channel message came as %+v", got)
	}
	say <- ":ada!~a@host PRIVMSG #one :nothing for the bot"
	if got := heard.Next(t); got.Mentioned {
		t.Errorf("a message that names nobody came as one that calls the nick: %+v", got)
	}
	say <- ":ada!~a@host PRIVMSG icebot_ :\x01ACTION waves\x01"
	if got := heard.Next(t); got.Chat.Kind != gateway.Direct || got.Chat.ID != "ada" || got.Text != "* ada waves" || !got.Mentioned {
		t.Errorf("the direct action came as %+v", got)
	}
	say <- ":ada!~a@host PRIVMSG icebot_ :\x01VERSION\x01"

	if _, err := conn.Send(context.Background(), gateway.Chat{ID: "#one"}, gateway.Outgoing{Text: "first line\n\nsecond line"}); err != nil {
		t.Fatal(err)
	}
	if line := expect(t, read, "PRIVMSG #one"); line != "PRIVMSG #one :first line" {
		t.Errorf("the first line went as %q", line)
	}
	if line := expect(t, read, "PRIVMSG #one"); line != "PRIVMSG #one :second line" {
		t.Errorf("the second line went as %q", line)
	}
	if _, err := conn.Send(context.Background(), gateway.Chat{ID: "bad nick"}, gateway.Outgoing{Text: "x"}); err == nil {
		t.Error("a message to what is no nick was sent")
	}
}
