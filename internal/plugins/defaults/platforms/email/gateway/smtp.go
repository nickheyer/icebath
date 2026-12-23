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

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	emailconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/email/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Standard SMTPS port using implicit TLS.
const smtpsPort = 465

// Maximum SASL challenge round-trips during SMTP authentication.
const maxChallenges = 5

// dial connects to the SMTP server (retrying IPv4 on dual-stack failure), negotiates TLS/STARTTLS, and authenticates.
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
		return nil, fmt.Errorf("Could not reach mail server %s: %w. Check Outgoing server, Outgoing port, and Outgoing encryption in "+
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
			return nil, fmt.Errorf("Mail server %s failed TLS negotiation: %w.", host, err)
		}
	case security == emailconfig.StartTLS || !local(host):
		client.Close()
		return nil, fmt.Errorf("Mail server %s does not support encryption on port %d, so the password was not sent. Use port 465 or 587, "+
			"or change Outgoing encryption in /settings email.", host, port)
	}
	if signs, _ := client.Extension("AUTH"); signs {
		if err := signIn(client, m.address, m.password); err != nil {
			client.Close()
			if refused, ok := errors.AsType[*textproto.Error](err); ok {
				return nil, fmt.Errorf("Mail server %s rejected the password for %s: %s. Set Password in /settings email to the "+
					"correct password or an app password.", host, m.address, strings.TrimSpace(refused.Msg))
			}
			return nil, err
		}
	}
	return client, nil
}

// probe verifies SMTP connectivity and credentials.
func (m *mailbox) probe(ctx context.Context) error {
	client, err := m.dial(ctx)
	if err != nil {
		return err
	}
	defer client.Close()
	return client.Quit()
}

// deliver sends an RFC 5322 email via SMTP.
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
		// A temporary rejection (such as greylisting) is retried. A mailbox the server does not have or will not take is lost for good,
		// so scheduled deliveries stop trying it until it is reached again; any other permanent rejection refuses this message only.
		refused, ok := errors.AsType[*textproto.Error](err)
		switch {
		case ok && (refused.Code == 550 || refused.Code == 551 || refused.Code == 553):
			return gateway.RefuseGone(fmt.Errorf("Mail server rejected recipient %s: %w.", to, err))
		case ok && refused.Code >= 500:
			return gateway.Refuse(fmt.Errorf("Mail server rejected recipient %s: %w.", to, err))
		}
		return fmt.Errorf("Mail server turned recipient %s away for now: %w.", to, err)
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

// signIn authenticates using the first supported SASL mechanism (CRAM-MD5, PLAIN, or LOGIN) accepted by the server.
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
		return fmt.Errorf("server does not offer a supported SMTP auth method (offered: %s)", offered)
	}
	return refused
}

// exchange runs one SASL AUTH mechanism exchange, answering server challenges up to maxChallenges.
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
			return &textproto.Error{Code: 501, Msg: "invalid SMTP AUTH challenge"}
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

// ask sends one SMTP command line and returns the response code and message.
func ask(text *textproto.Conn, line string) (int, string, error) {
	id, err := text.Cmd("%s", line)
	if err != nil {
		return 0, "", err
	}
	text.StartResponse(id)
	defer text.EndResponse(id)
	return text.ReadResponse(0)
}
