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

	emailconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/email/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Standard IMAPS port using implicit TLS.
const imapsPort = 993

// Timeout per IMAP command.
const commandLimit = 2 * time.Minute

// Maximum header bytes read for pre-screening, requesting 1 extra byte to detect truncated headers.
const (
	headLimit = 64 << 10
	headAsked = "(BODY.PEEK[HEADER.FIELDS (FROM AUTHENTICATION-RESULTS AUTO-SUBMITTED PRECEDENCE X-AUTO-RESPONSE-SUPPRESS LIST-ID " +
		"LIST-UNSUBSCRIBE)]<0.65537>)"
)

// errTooLarge indicates an email exceeds the configured inbound size limit and was skipped.
var errTooLarge = errors.New("email exceeds the inbound message size limit")

// imap is a minimal IMAP client connected to and selected on INBOX.
type imap struct {
	conn   net.Conn
	reader *bufio.Reader
	tag    int
	// Maximum message literal size to buffer, or 0 for unlimited.
	most int64
	// Server-assigned INBOX UIDVALIDITY. A change indicates UIDs were reassigned.
	validity uint32
}

// imapAnswer holds untagged response lines and literal payloads from a single IMAP command.
type imapAnswer struct {
	// Untagged response lines (with leading "* " stripped).
	lines []string
	// Literal byte payloads in arrival order.
	literals [][]byte
	// True if any literal exceeded imap.most and was discarded.
	dropped bool
}

// quoted formats text as an escaped IMAP quoted string.
func quoted(text string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(text) + `"`
}

// local reports whether host resolves to loopback or localhost.
func local(host string) bool {
	return net.ParseIP(host).IsLoopback() || strings.EqualFold(host, "localhost")
}

// dialIMAP connects to the IMAP server, negotiates TLS/STARTTLS, authenticates, identifies the client, and selects INBOX.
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
		return nil, fmt.Errorf("unexpected IMAP greeting: %s", strings.TrimSpace(greeting))
	}
	if !encrypted && (security == emailconfig.StartTLS || security != emailconfig.Unencrypted && !local(host)) {
		if _, err := c.command("STARTTLS"); err != nil {
			conn.Close()
			return nil, fmt.Errorf("STARTTLS failed: %w", err)
		}
		c.conn = tls.Client(conn, secure)
		c.reader = bufio.NewReaderSize(c.conn, 64<<10)
	}
	if _, err := c.command("LOGIN " + quoted(user) + " " + quoted(password)); err != nil {
		c.conn.Close()
		return nil, &refusedLogin{err}
	}
	// Some providers (e.g. NetEase) reject mailbox access unless IMAP ID is sent.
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

// refusedLogin wraps an IMAP authentication error.
type refusedLogin struct{ error }

// command sends a tagged IMAP command and reads untagged responses and literals until the tagged completion line.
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
		// Read literal byte blocks indicated by trailing {N} or {N+} markers before continuing the line.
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

// next returns the server's predicted UIDNEXT for INBOX.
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
	return 0, errors.New("IMAP server did not report UIDNEXT for INBOX")
}

// since returns INBOX UIDs >= from in ascending order.
func (c *imap) since(from uint32) ([]uint32, error) {
	// Issue NOOP so servers flush new mail notifications before UID SEARCH.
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
		// UID SEARCH n:* returns the highest UID even if it is below n, so filter it out.
		for _, field := range fields[1:] {
			if number, err := strconv.ParseUint(field, 10, 32); err == nil && uint32(number) >= from {
				out = append(out, uint32(number))
			}
		}
	}
	return out, nil
}

// headers peeks screening headers for UID number without setting \Seen, returning false if missing or over headLimit.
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

// fetch peeks the full RFC 5322 message for UID number without setting \Seen, returning errTooLarge if oversized.
func (c *imap) fetch(number uint32) ([]byte, error) {
	answer, err := c.command(fmt.Sprintf("UID FETCH %d (BODY.PEEK[])", number))
	if err != nil {
		return nil, err
	}
	if answer.dropped {
		return nil, errTooLarge
	}
	if len(answer.literals) == 0 {
		return nil, fmt.Errorf("IMAP server returned no body for UID %d", number)
	}
	return answer.literals[0], nil
}

// seen marks UID number as \Seen in INBOX.
func (c *imap) seen(number uint32) error {
	_, err := c.command(fmt.Sprintf(`UID STORE %d +FLAGS.SILENT (\Seen)`, number))
	return err
}

// close logs out and closes the IMAP TCP connection.
func (c *imap) close() {
	c.conn.SetDeadline(time.Now().Add(5 * time.Second))
	c.conn.Write([]byte("a0 LOGOUT\r\n"))
	c.conn.Close()
}
