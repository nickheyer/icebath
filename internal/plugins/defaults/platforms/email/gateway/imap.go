package gateway

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	emailconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/email/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Port IMAP is encrypted on from the start
const imapsPort = 993

// Longest one command of the mailbox's server may take
const commandLimit = 2 * time.Minute

// Most bytes of the headers read to decide whether a mail is read whole, one more asked for so headers that are longer are told apart
const (
	headLimit = 64 << 10
	headAsked = "(BODY.PEEK[HEADER.FIELDS (FROM AUTHENTICATION-RESULTS AUTO-SUBMITTED PRECEDENCE X-AUTO-RESPONSE-SUPPRESS LIST-ID " +
		"LIST-UNSUBSCRIBE)]<0.65537>)"
)

// A mail of more bytes than one may be, which was read past and left out
var errTooLarge = errors.New("the mail is larger than the largest file a chat app's message may carry")

// A connection to the server mail is read from, signed in with the inbox selected. It speaks only what reading new mail takes
type imap struct {
	conn   net.Conn
	reader *bufio.Reader
	tag    int
	// Most bytes one mail may be, none when zero
	most int64
	// What the server numbers the mail of the inbox by, zero when it does not say: a number means another mail once this changes
	validity uint32
}

// What the server answered one command with, beside whether it went well
type imapAnswer struct {
	// Lines the server sent before the command's own answer, each without the star it starts with
	lines []string
	// Bytes the server sent as they are, in the order they came, such as a mail it was asked for
	literals [][]byte
	// The server sent more bytes at once than a mail may be, which were read past
	dropped bool
}

// A text as the server takes it in a command
func quoted(text string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(text) + `"`
}

// Whether the host is this computer itself
func local(host string) bool {
	return net.ParseIP(host).IsLoopback() || strings.EqualFold(host, "localhost")
}

// Opens a connection to the server, encrypted as the security says: from the start or once connected, and by the port for Automatic,
// from the start on the port that is and once connected on any other unless the server is this computer. Then it signs in, tells the
// server what program reads where the server asks programs to say, and selects the inbox
func dialIMAP(ctx context.Context, host string, port int, security string, secure *tls.Config, user, password string,
	most int64) (*imap, error) {
	address := net.JoinHostPort(host, strconv.Itoa(port))
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	encrypted := security == emailconfig.TLS || security != emailconfig.StartTLS && security != emailconfig.Unencrypted && port == imapsPort
	var conn net.Conn
	var err error
	if encrypted {
		conn, err = httpx.DialTLS(ctx, dialer, "tcp", address, secure)
	} else {
		conn, err = httpx.Dialing(dialer)(ctx, "tcp", address)
	}
	if err != nil {
		return nil, err
	}
	c := &imap{conn: conn, reader: bufio.NewReaderSize(conn, 64<<10), most: most}
	conn.SetDeadline(time.Now().Add(commandLimit))
	if greeting, err := c.reader.ReadString('\n'); err != nil || !strings.HasPrefix(greeting, "* OK") {
		conn.Close()
		return nil, fmt.Errorf("the server did not greet as a mail server does: %s", strings.TrimSpace(greeting))
	}
	if !encrypted && (security == emailconfig.StartTLS || security != emailconfig.Unencrypted && !local(host)) {
		if _, err := c.command("STARTTLS"); err != nil {
			conn.Close()
			return nil, fmt.Errorf("the server would not encrypt the connection: %w", err)
		}
		c.conn = tls.Client(conn, secure)
		c.reader = bufio.NewReaderSize(c.conn, 64<<10)
	}
	if _, err := c.command("LOGIN " + quoted(user) + " " + quoted(password)); err != nil {
		c.conn.Close()
		return nil, &refusedLogin{err}
	}
	// Some servers, such as those of NetEase, read no inbox for a program that does not say what it is
	abilities, _ := c.command("CAPABILITY")
	if strings.Contains(" "+strings.ToUpper(strings.Join(abilities.lines, " "))+" ", " ID ") {
		c.command(`ID ("name" "icebath" "version" ` + quoted(provider.Version()) + ` "vendor" "icebath")`)
	}
	selected, err := c.command("SELECT INBOX")
	if err != nil {
		c.conn.Close()
		return nil, err
	}
	for _, line := range selected.lines {
		if _, rest, ok := strings.Cut(strings.ToUpper(line), "[UIDVALIDITY "); ok {
			number, _ := strconv.ParseUint(strings.TrimRight(strings.Fields(rest)[0], "]"), 10, 32)
			c.validity = uint32(number)
		}
	}
	return c, nil
}

// The server would not sign the mailbox in
type refusedLogin struct{ error }

// Sends one command and reads what the server answers until the command's own answer, a failure when that is no success
func (c *imap) command(text string) (imapAnswer, error) {
	c.tag++
	tag := "a" + strconv.Itoa(c.tag)
	c.conn.SetDeadline(time.Now().Add(commandLimit))
	if _, err := c.conn.Write([]byte(tag + " " + text + "\r\n")); err != nil {
		return imapAnswer{}, err
	}
	var answer imapAnswer
	for {
		line, err := c.reader.ReadString('\n')
		if err != nil {
			return answer, err
		}
		line = strings.TrimRight(line, "\r\n")
		// A line that ends in a count in braces is followed by that many bytes as they are, and then goes on
		for strings.HasSuffix(line, "}") {
			open := strings.LastIndexByte(line, '{')
			if open < 0 {
				break
			}
			size, err := strconv.ParseInt(strings.TrimSuffix(line[open+1:len(line)-1], "+"), 10, 64)
			if err != nil || size < 0 {
				break
			}
			if c.most > 0 && size > c.most {
				if _, err := io.CopyN(io.Discard, c.reader, size); err != nil {
					return answer, err
				}
				answer.dropped = true
			} else {
				literal := make([]byte, size)
				if _, err := io.ReadFull(c.reader, literal); err != nil {
					return answer, err
				}
				answer.literals = append(answer.literals, literal)
			}
			rest, err := c.reader.ReadString('\n')
			if err != nil {
				return answer, err
			}
			line = line[:open] + strings.TrimRight(rest, "\r\n")
		}
		switch {
		case strings.HasPrefix(line, "* "):
			answer.lines = append(answer.lines, line[2:])
		case strings.HasPrefix(line, tag+" "):
			if status := strings.TrimPrefix(line, tag+" "); !strings.HasPrefix(strings.ToUpper(status), "OK") {
				return answer, errors.New(strings.TrimSpace(status))
			}
			return answer, nil
		}
	}
}

// The number the server gives the next mail that arrives, so only mail from then on is read
func (c *imap) next() (uint32, error) {
	answer, err := c.command("STATUS INBOX (UIDNEXT)")
	if err != nil {
		return 0, err
	}
	for _, line := range answer.lines {
		if _, rest, ok := strings.Cut(strings.ToUpper(line), "UIDNEXT "); ok {
			number, err := strconv.ParseUint(strings.TrimRight(strings.Fields(rest)[0], ")"), 10, 32)
			return uint32(number), err
		}
	}
	return 0, errors.New("the server did not say where its inbox ends")
}

// Numbers of the mail in the inbox from the number given on, lowest first
func (c *imap) since(from uint32) ([]uint32, error) {
	// Asking so the inbox is looked at anew, as some servers tell of new mail only then
	if _, err := c.command("NOOP"); err != nil {
		return nil, err
	}
	answer, err := c.command(fmt.Sprintf("UID SEARCH UID %d:*", from))
	if err != nil {
		return nil, err
	}
	var out []uint32
	for _, line := range answer.lines {
		fields := strings.Fields(line)
		if len(fields) == 0 || !strings.EqualFold(fields[0], "SEARCH") {
			continue
		}
		// A range that starts past the last mail still names the last one, which is no new mail
		for _, field := range fields[1:] {
			if number, err := strconv.ParseUint(field, 10, 32); err == nil && uint32(number) >= from {
				out = append(out, uint32(number))
			}
		}
	}
	return out, nil
}

// The headers of the mail of the number that say who sent it and whether a program did, read without marking it as read: false when
// the server sends none or more than are read
func (c *imap) headers(number uint32) ([]byte, bool, error) {
	answer, err := c.command(fmt.Sprintf("UID FETCH %d %s", number, headAsked))
	if err != nil {
		return nil, false, err
	}
	if answer.dropped || len(answer.literals) == 0 || len(answer.literals[0]) > headLimit {
		return nil, false, nil
	}
	return answer.literals[0], true, nil
}

// The whole mail of the number as the server keeps it, read without marking it as read; errTooLarge for one of more bytes than a mail
// may be
func (c *imap) fetch(number uint32) ([]byte, error) {
	answer, err := c.command(fmt.Sprintf("UID FETCH %d (BODY.PEEK[])", number))
	if err != nil {
		return nil, err
	}
	if answer.dropped {
		return nil, errTooLarge
	}
	if len(answer.literals) == 0 {
		return nil, fmt.Errorf("the server sent no mail for number %d", number)
	}
	return answer.literals[0], nil
}

// Marks the mail of the number as read
func (c *imap) seen(number uint32) error {
	_, err := c.command(fmt.Sprintf(`UID STORE %d +FLAGS.SILENT (\Seen)`, number))
	return err
}

// Signs off and closes the connection
func (c *imap) close() {
	c.conn.SetDeadline(time.Now().Add(5 * time.Second))
	c.conn.Write([]byte("a0 LOGOUT\r\n"))
	c.conn.Close()
}
