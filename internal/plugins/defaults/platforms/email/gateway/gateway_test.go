package gateway

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	emailconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/email/config"
)

const sample = "From: =?utf-8?q?Ad=C3=A4_L?= <Ada@Example.com>\r\n" +
	"To: bot@example.com\r\n" +
	"Subject: =?utf-8?b?UXVlc3Rpb24gw7xiZXI=?= lunch\r\n" +
	"Message-ID: <m1@example.com>\r\n" +
	"References: <m0@example.com>\r\n" +
	"Date: Tue, 14 Nov 2023 22:13:20 +0000\r\n" +
	"Content-Type: multipart/mixed; boundary=outer\r\n\r\n" +
	"--outer\r\n" +
	"Content-Type: multipart/alternative; boundary=inner\r\n\r\n" +
	"--inner\r\n" +
	"Content-Type: text/plain; charset=iso-8859-1\r\n" +
	"Content-Transfer-Encoding: quoted-printable\r\n\r\n" +
	"Where do we eat? Caf=E9 or home.\r\n" +
	"--inner\r\n" +
	"Content-Type: text/html\r\n\r\n" +
	"<p>Where do we <b>eat</b>?</p>\r\n" +
	"--inner--\r\n" +
	"--outer\r\n" +
	"Content-Type: application/pdf; name=\"menu.pdf\"\r\n" +
	"Content-Disposition: attachment; filename=\"menu.pdf\"\r\n" +
	"Content-Transfer-Encoding: base64\r\n\r\n" +
	"JVBERi0x\r\nLjQ=\r\n" +
	"--outer--\r\n"

func TestParse(t *testing.T) {
	l, err := parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if l.from.Address != "Ada@Example.com" || l.from.Name != "Adä L" || l.subject != "Question über lunch" || l.id != "<m1@example.com>" ||
		l.references != "<m0@example.com>" || l.automated {
		t.Errorf("unexpected parsed headers: %+v", l)
	}
	if l.text != "Where do we eat? Café or home." {
		t.Errorf("unexpected parsed text: %q", l.text)
	}
	if len(l.files) != 1 || l.files[0].name != "menu.pdf" || string(l.files[0].data) != "%PDF-1.4" || l.files[0].kind != "application/pdf" {
		t.Errorf("unexpected parsed attachments: %+v", l.files)
	}
	page, err := parse([]byte("From: a@b.c\r\nContent-Type: text/html\r\n\r\n<style>p{}</style><p>Hello&nbsp;there</p><div>second<br>third</div>"))
	if err != nil || page.text != "Hello there\nsecond\nthird" {
		t.Errorf("HTML-only email parsed as %q, err=%v", page.text, err)
	}
	for _, header := range []string{"Auto-Submitted: auto-generated", "Precedence: bulk", "List-Unsubscribe: <mailto:x@y.z>"} {
		if robot, err := parse([]byte("From: news@b.c\r\n" + header + "\r\n\r\nhi")); err != nil || !robot.automated {
			t.Errorf("header %q was not flagged as automated: %v", header, err)
		}
	}
	if robot, _ := parse([]byte("From: no-reply@b.c\r\n\r\nhi")); !robot.automated {
		t.Error("no-reply address was not flagged as automated")
	}
}

func TestCompose(t *testing.T) {
	from := mail.Address{Name: "Ice", Address: "bot@example.com"}
	raw := compose(from, "ada@example.com", answering("Question über lunch"), "**Home**, at `noon`.\n\n- soup", "<out@example.com>", "<m1@example.com>",
		"<m0@example.com>", []attached{{name: "plan.txt", kind: "text/plain", data: []byte("bring bread")}}, time.Unix(1700000000, 0))
	l, err := parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if l.subject != "Re: Question über lunch" || l.from.Address != "bot@example.com" || l.id != "<out@example.com>" ||
		l.references != "<m0@example.com> <m1@example.com>" {
		t.Errorf("unexpected round-tripped headers: %+v", l)
	}
	if l.text != "Home, at noon.\n\n• soup" {
		t.Errorf("unexpected round-tripped text: %q", l.text)
	}
	if len(l.files) != 1 || l.files[0].name != "plan.txt" || string(l.files[0].data) != "bring bread" {
		t.Errorf("unexpected round-tripped attachments: %+v", l.files)
	}
	if !strings.Contains(string(raw), "<b>Home</b>") || !strings.Contains(string(raw), "In-Reply-To: <m1@example.com>") {
		t.Errorf("composed message missing HTML or In-Reply-To:\n%s", raw)
	}
	if got := answering("re: twice"); got != "re: twice" {
		t.Errorf("answering(\"re: twice\") = %q", got)
	}
	small := compose(from, "ada@example.com", "Note", "-# from the kitchen", "<n@example.com>", "", "", nil, time.Unix(1700000000, 0))
	if !strings.Contains(strings.ReplaceAll(string(small), "=\r\n", ""), "<small>from the kitchen</small>") {
		t.Errorf("composed subtext is not small HTML text:\n%s", small)
	}
}

// TestConfirmed verifies sender authentication reads DMARC, SPF and DKIM verdicts and their domains from the trusted server's header.
func TestConfirmed(t *testing.T) {
	for _, c := range []struct {
		result string
		want   bool
	}{
		{"mx.example.net; dmarc=pass header.from=example.com; spf=fail smtp.mailfrom=other.org", true},
		{`mx.example.net; DMARC=PASS header.from="Example.com"`, true},
		{"mx.example.net; dmarc=fail header.from=example.com; spf=pass smtp.mailfrom=bounce.example.com", true},
		{"mx.example.net; spf=pass smtp.mailfrom=other.org", false},
		{"mx.example.net; dkim=pass header.d=other.org header.from=example.com", false},
		{"mx.example.net; dkim=pass header.d=mail.example.com", true},
		{"mx.example.net; dmarc=pass header.from=example.com; dmarc=pass header.from=example.com", false},
	} {
		if got, reason := confirmed([]string{c.result}, "ada@example.com", "mx.example.net"); got != c.want {
			t.Errorf("confirmed(%q) = %t (%s), want %t", c.result, got, reason, c.want)
		}
	}
	if got, reason := confirmed([]string{"evil.net; dmarc=pass header.from=example.com"}, "ada@example.com", "mx.example.net"); got ||
		reason != "top Authentication-Results header is from an untrusted server" {
		t.Errorf("header from another server = %t, %q", got, reason)
	}
}

// servers runs mock IMAP and SMTP servers for mailbox tests.
type servers struct {
	mu       sync.Mutex
	mails    map[uint32]string
	seen     []string
	logins   []string
	sent     chan string
	imapPort int
	smtpPort int
}

func serve(t *testing.T) *servers {
	t.Helper()
	s := &servers{mails: map[uint32]string{}, sent: make(chan string, 4)}
	listen := func(handle func(net.Conn)) int {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { listener.Close() })
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				go handle(conn)
			}
		}()
		return listener.Addr().(*net.TCPAddr).Port
	}
	s.imapPort = listen(s.imap)
	s.smtpPort = listen(s.smtp)
	return s
}

func (s *servers) imap(conn net.Conn) {
	defer conn.Close()
	fmt.Fprint(conn, "* OK ready\r\n")
	lines := bufio.NewScanner(conn)
	for lines.Scan() {
		tag, command, _ := strings.Cut(lines.Text(), " ")
		upper := strings.ToUpper(command)
		s.mu.Lock()
		switch {
		case strings.HasPrefix(upper, "LOGIN"):
			s.logins = append(s.logins, command)
			if !strings.Contains(command, `"pass \"word\""`) {
				fmt.Fprintf(conn, "%s NO [AUTHENTICATIONFAILED] Invalid credentials\r\n", tag)
				s.mu.Unlock()
				continue
			}
		case strings.HasPrefix(upper, "STATUS"):
			fmt.Fprint(conn, "* STATUS INBOX (UIDNEXT 7)\r\n")
		case strings.HasPrefix(upper, "UID SEARCH"):
			found := ""
			for number := range s.mails {
				found += " " + strconv.FormatUint(uint64(number), 10)
			}
			// Simulate IMAP servers returning the highest existing UID when searching past UIDNEXT.
			fmt.Fprintf(conn, "* SEARCH 6%s\r\n", found)
		case strings.HasPrefix(upper, "UID FETCH"):
			number, _ := strconv.ParseUint(strings.Fields(command)[2], 10, 32)
			body := s.mails[uint32(number)]
			fmt.Fprintf(conn, "* 1 FETCH (UID %d BODY[] {%d}\r\n%s)\r\n", number, len(body), body)
		case strings.HasPrefix(upper, "UID STORE"):
			s.seen = append(s.seen, strings.Fields(command)[2])
			delete(s.mails, 7)
		case strings.HasPrefix(upper, "LOGOUT"):
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		fmt.Fprintf(conn, "%s OK done\r\n", tag)
	}
}

func (s *servers) smtp(conn net.Conn) {
	defer conn.Close()
	fmt.Fprint(conn, "220 ready\r\n")
	lines := bufio.NewScanner(conn)
	var data strings.Builder
	reading := false
	for lines.Scan() {
		line := lines.Text()
		switch {
		case reading && line == ".":
			reading = false
			s.sent <- data.String()
			fmt.Fprint(conn, "250 taken\r\n")
		case reading:
			data.WriteString(line + "\n")
		case strings.HasPrefix(line, "EHLO"):
			fmt.Fprint(conn, "250-hello\r\n250 AUTH PLAIN\r\n")
		case strings.HasPrefix(line, "RCPT TO:<gone@"):
			fmt.Fprint(conn, "550 no such mailbox\r\n")
		case strings.HasPrefix(line, "DATA"):
			reading = true
			fmt.Fprint(conn, "354 go on\r\n")
		case strings.HasPrefix(line, "QUIT"):
			fmt.Fprint(conn, "221 bye\r\n")
			return
		case strings.HasPrefix(line, "AUTH"):
			fmt.Fprint(conn, "235 signed in\r\n")
		default:
			fmt.Fprint(conn, "250 ok\r\n")
		}
	}
}

func TestMailbox(t *testing.T) {
	s := serve(t)
	values := map[string]any{emailconfig.Address: "bot@example.com", emailconfig.Password: `pass "word"`, emailconfig.IMAPHost: "127.0.0.1",
		emailconfig.IMAPPort: s.imapPort, emailconfig.SMTPHost: "127.0.0.1", emailconfig.SMTPPort: s.smtpPort,
		emailconfig.Poll: "5s", emailconfig.DisplayName: "Ice", emailconfig.Confirmed: false}
	cfg := gatewaytest.Config(t, emailconfig.Register, values)
	platform := gatewaytest.Platform(t, Register)
	if !platform.Ready(cfg) {
		t.Fatal("configured email profile should be ready")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	// Seed state as if UID 6 was already processed and UID 7 arrived offline.
	os.MkdirAll(link.Folder(), 0o700)
	os.WriteFile(filepath.Join(link.Folder(), positionFile), []byte("7"), 0o600)
	s.mails[7] = sample
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	got := heard.Next(t)
	if got.ID != "<m1@example.com>" || got.Chat.ID != "ada@example.com" || got.Chat.Kind != gateway.Direct || got.From.Name != "Adä L" ||
		got.Text != "Subject: Question über lunch\n\nWhere do we eat? Café or home." {
		t.Errorf("unexpected incoming email message: %+v", got)
	}
	if len(got.Files) != 1 || got.Files[0].Name != "menu.pdf" || got.Files[0].Kind != gateway.Document {
		t.Fatalf("unexpected incoming email attachments: %+v", got.Files)
	}
	if data, _ := os.ReadFile(got.Files[0].Path); string(data) != "%PDF-1.4" {
		t.Errorf("saved attachment content = %q", data)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, _ := os.ReadFile(filepath.Join(link.Folder(), positionFile))
		if next, _, _ := strings.Cut(string(data), " "); next == "8" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("saved next UID = %q, want 8", data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.mu.Lock()
	if len(s.seen) != 1 || s.seen[0] != "7" {
		t.Errorf("UIDs marked seen = %v, want [7]", s.seen)
	}
	s.mu.Unlock()

	sent, err := conn.Send(context.Background(), got.Chat, gateway.Outgoing{Text: "At **home**."})
	if err != nil || sent.ID() == "" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	answer, err := parse([]byte(strings.ReplaceAll(<-s.sent, "\n", "\r\n")))
	if err != nil {
		t.Fatal(err)
	}
	if answer.subject != "Re: Question über lunch" || answer.from.Name != "Ice" || answer.text != "At home." ||
		answer.references != "<m0@example.com> <m1@example.com>" {
		t.Errorf("unexpected outgoing email reply: %+v", answer)
	}
	if _, err := conn.Send(context.Background(), gateway.Chat{ID: "gone@example.com"}, gateway.Outgoing{Text: "x"}); err == nil {
		t.Error("expected error sending to rejected recipient")
	} else if _, ok := err.(*gateway.Refusal); !ok {
		t.Errorf("rejected recipient returned %v, want *gateway.Refusal", err)
	}

	values[emailconfig.Password] = "wrong"
	cfg = gatewaytest.Config(t, emailconfig.Register, values)
	link, _ = gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "app password") {
		t.Errorf("unexpected error for invalid password: %v", err)
	}
}
