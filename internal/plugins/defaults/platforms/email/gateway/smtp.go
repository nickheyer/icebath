package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	emailconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/email/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Port SMTP is encrypted on from the start
const smtpsPort = 465

// Most challenges of the server one way of signing in answers
const maxChallenges = 5

// Opens a connection to the server mail is sent through and signs in. It is encrypted as the security says, from the start or once
// connected, and by the port for Automatic: from the start on the port that is and once connected on any other, where a server that
// can't encrypt is sent no password unless it is this computer. A connection that fails is tried once more over IPv4 alone, for a
// network whose IPv6 leads nowhere
func (m *mailbox) dial(ctx context.Context) (*smtp.Client, error) {
	cfg := m.link.Config
	host := strings.TrimSpace(cfg.GetString(emailconfig.SMTPHost))
	port := cfg.GetInt(emailconfig.SMTPPort)
	security := cfg.GetString(emailconfig.SMTPSecurity)
	secure := m.secure(host, cfg.GetBool(emailconfig.SMTPVerify))
	encrypted := security == emailconfig.TLS || security != emailconfig.StartTLS && security != emailconfig.Unencrypted && port == smtpsPort
	address := net.JoinHostPort(host, strconv.Itoa(port))
	var conn net.Conn
	var err error
	for _, network := range []string{"tcp", "tcp4"} {
		dialer := &net.Dialer{Timeout: 30 * time.Second}
		if encrypted {
			conn, err = httpx.DialTLS(ctx, dialer, network, address, secure)
		} else {
			conn, err = httpx.Dialing(dialer)(ctx, network, address)
		}
		if _, untrusted := errors.AsType[*tls.CertificateVerificationError](err); err == nil || untrusted || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("The mail server %s can't be reached: %w. Check Outgoing server, its port and its encryption in "+
			"/settings email.", host, err)
	}
	conn.SetDeadline(time.Now().Add(sendLimit))
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return nil, err
	}
	starts, _ := client.Extension("STARTTLS")
	switch {
	case encrypted, security == emailconfig.Unencrypted:
	case starts:
		if err := client.StartTLS(secure); err != nil {
			client.Close()
			return nil, fmt.Errorf("The mail server %s would not encrypt the connection: %w.", host, err)
		}
	case security == emailconfig.StartTLS || !local(host):
		client.Close()
		return nil, fmt.Errorf("The mail server %s does not offer encryption on port %d, so the password was not sent. Use port 465 or 587, "+
			"or set Outgoing encryption in /settings email.", host, port)
	}
	if signs, _ := client.Extension("AUTH"); signs {
		if err := signIn(client, m.address, m.password); err != nil {
			client.Close()
			if refused, ok := errors.AsType[*textproto.Error](err); ok {
				return nil, fmt.Errorf("The mail server %s does not take the password of %s: %s. Put the right one, or an app password, "+
					"into Password in /settings email.", host, m.address, strings.TrimSpace(refused.Msg))
			}
			return nil, err
		}
	}
	return client, nil
}

// Signs in to the server mail is sent through and signs off again, which says whether it takes the password
func (m *mailbox) probe(ctx context.Context) error {
	client, err := m.dial(ctx)
	if err != nil {
		return err
	}
	defer client.Close()
	return client.Quit()
}

// Hands a mail to the server mail is sent through
func (m *mailbox) deliver(ctx context.Context, to string, message []byte) error {
	client, err := m.dial(ctx)
	if err != nil {
		return err
	}
	defer client.Close()
	if err := client.Mail(m.address); err != nil {
		return err
	}
	if err := client.Rcpt(to); err != nil {
		// A server that will not take mail for the address never will
		return gateway.Refuse(fmt.Errorf("The mail server would not take mail for %s: %w.", to, err))
	}
	body, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := body.Write(message); err != nil {
		return err
	}
	if err := body.Close(); err != nil {
		return err
	}
	return client.Quit()
}

// Signs in with the first of CRAM-MD5, PLAIN and LOGIN the server offers that takes the password, the next tried when one is refused
func signIn(client *smtp.Client, user, password string) error {
	_, offered := client.Extension("AUTH")
	ways := strings.Fields(strings.ToUpper(offered))
	var refused error
	for _, way := range []string{"CRAM-MD5", "PLAIN", "LOGIN"} {
		if !slices.Contains(ways, way) {
			continue
		}
		err := exchange(client.Text, way, user, password)
		if failed, ok := errors.AsType[*textproto.Error](err); ok && failed.Code/100 == 5 {
			refused = err
			continue
		}
		return err
	}
	if refused == nil {
		return fmt.Errorf("it does not offer a sign-in method that icebath supports, only %s", offered)
	}
	return refused
}

// One exchange that signs in the way given, each challenge of the server answered until it decides: a *textproto.Error where it refuses
func exchange(text *textproto.Conn, way, user, password string) error {
	line := "AUTH " + way
	if way == "PLAIN" {
		line += " " + base64.StdEncoding.EncodeToString([]byte("\x00"+user+"\x00"+password))
	}
	code, said, err := ask(text, line)
	for challenges := 0; err == nil && code == 334; challenges++ {
		challenge, bad := base64.StdEncoding.DecodeString(strings.TrimSpace(said))
		if bad != nil || challenges >= maxChallenges {
			ask(text, "*")
			return &textproto.Error{Code: 501, Msg: "the server asked what makes no sense"}
		}
		var answer string
		switch way {
		case "CRAM-MD5":
			mac := hmac.New(md5.New, []byte(password))
			mac.Write(challenge)
			answer = user + " " + hex.EncodeToString(mac.Sum(nil))
		case "LOGIN":
			answer = password
			if challenges == 0 {
				answer = user
			}
		default:
			answer = "\x00" + user + "\x00" + password
		}
		code, said, err = ask(text, base64.StdEncoding.EncodeToString([]byte(answer)))
	}
	switch {
	case err != nil:
		return err
	case code == 235 || code == 503:
		return nil
	}
	return &textproto.Error{Code: code, Msg: said}
}

// Sends the server one line and reads its answer, whatever its code
func ask(text *textproto.Conn, line string) (int, string, error) {
	id, err := text.Cmd("%s", line)
	if err != nil {
		return 0, "", err
	}
	text.StartResponse(id)
	defer text.EndResponse(id)
	return text.ReadResponse(0)
}
