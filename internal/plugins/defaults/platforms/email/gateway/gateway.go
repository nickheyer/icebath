package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net/mail"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	emailconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/email/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Outbound SMTP timeout and maximum single attachment size.
const (
	sendLimit  = 2 * time.Minute
	attachment = 20 << 20
)

// Maximum attachments included in a single outgoing reply email.
const mostPictures = 100

// Retention period for downloaded inbound attachments from ignored or rejected senders.
const unclaimed = 24 * time.Hour

// Message-ID prefix for emails sent by icebath, used to identify replies to own messages.
const ownMark = "icebath-"

const hint = "You are answering by email. Your reply is sent as plain text and HTML, so Markdown renders: headings, lists, links, and code " +
	"all display. Write a complete reply rather than sending one line at a time, since each reply becomes a separate email. To attach a " +
	"file, put MEDIA:/absolute/path on its own line."

// Register registers the email gateway platform.
func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:   emailconfig.Name,
		IDFree: true,
		Title:  "Email",
		About:  "Mailbox for reading and replying to email",
		// Bundle all reply attachments into a single email.
		MostFiles: mostPictures,
		Hint:      hint,
		Access:    emailconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			for _, key := range []string{emailconfig.Address, emailconfig.Password, emailconfig.IMAPHost, emailconfig.SMTPHost} {
				if strings.TrimSpace(cfg.GetString(key)) == "" {
					return false
				}
			}
			return true
		},
		Connect: connect,
	})
}

// mailbox manages an IMAP/SMTP email gateway connection.
type mailbox struct {
	link              *gateway.Link
	address, password string
	// Omit inbound email attachments when true.
	skip bool
	// Require Authentication-Results verification against server before forwarding mail.
	confirmed bool
	server    string

	mu sync.Mutex
	// Most recent message metadata per sender address for threading outgoing replies.
	threads map[string]thread
	stop    context.CancelFunc
	done    chan struct{}
}

type thread struct {
	subject, id, references, name string
}

// connect verifies IMAP and SMTP credentials and starts polling for new mail.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	m := &mailbox{link: link, address: strings.TrimSpace(cfg.GetString(emailconfig.Address)), password: cfg.GetString(emailconfig.Password),
		skip: cfg.GetBool(emailconfig.SkipFiles), confirmed: cfg.GetBool(emailconfig.Confirmed),
		server: strings.ToLower(strings.TrimSpace(cfg.GetString(emailconfig.ServerID))), threads: map[string]thread{},
		done: make(chan struct{})}
	inbox, err := m.open(ctx)
	if fatal, ok := errors.AsType[*wire.Fatal](err); ok {
		return nil, fatal.Err
	}
	if err != nil {
		return nil, err
	}
	// Verify SMTP authentication up front rather than failing on the first reply.
	if err := m.probe(ctx); err != nil {
		inbox.close()
		return nil, err
	}
	// On initial startup, advance past existing inbox mail so historical messages are not processed.
	if next, _ := m.place(); next == 0 {
		first, err := inbox.next()
		if err != nil {
			inbox.close()
			return nil, fmt.Errorf("could not read mailbox: %w", err)
		}
		if err := m.keep(first, inbox.validity); err != nil {
			inbox.close()
			return nil, err
		}
	}
	if m.confirmed && m.server == "" {
		link.Tell("Email cannot read mail until Mail server ID in /settings email is set to your receiving mail server (the hostname at the " +
			"start of its Authentication-Results header). Or turn off Verify senders there to read mail from any From address.")
	}
	running, stop := context.WithCancel(link.Context())
	m.stop = stop
	go m.watch(running, inbox)
	return m, nil
}

// positionFile names the file in the mailbox folder that holds the next IMAP UID to fetch and the UIDVALIDITY it counts in. The two are
// one file, written with one rename, so a backup copying the folder, a restore putting it back, or a stop between two writes never pairs
// a UID with the UIDVALIDITY of another numbering.
const positionFile = "position"

// place returns the persisted next IMAP UID to fetch and the UIDVALIDITY value, or 0 if unset, falling back to legacy next/validity files
// so upgrades never lose their position and skip offline mail.
func (m *mailbox) place() (next, validity uint32) {
	data, err := os.ReadFile(filepath.Join(m.link.Folder(), positionFile))
	if errors.Is(err, os.ErrNotExist) {
		legacy := func(name string) uint32 {
			raw, _ := os.ReadFile(filepath.Join(m.link.Folder(), name))
			n, _ := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 32)
			return uint32(n)
		}
		return legacy("next"), legacy("validity")
	}
	fields := strings.Fields(string(data))
	number := func(i int) uint32 {
		if i >= len(fields) {
			return 0
		}
		n, _ := strconv.ParseUint(fields[i], 10, 32)
		return uint32(n)
	}
	return number(0), number(1)
}

// keep persists the next IMAP UID and UIDVALIDITY to disk. A zero validity keeps the one persisted before.
func (m *mailbox) keep(next, validity uint32) error {
	if validity == 0 {
		_, validity = m.place()
	}
	text := strconv.FormatUint(uint64(next), 10)
	if validity != 0 {
		text += " " + strconv.FormatUint(uint64(validity), 10)
	}
	return fsx.Write(filepath.Join(m.link.Folder(), positionFile), []byte(text), 0o600)
}

// secure builds a TLS config using the environment CA pool and optional certificate verification.
func (m *mailbox) secure(host string, verify bool) *tls.Config {
	return &tls.Config{ServerName: host, RootCAs: httpx.Pool(m.link.Env()), MinVersion: tls.VersionTLS12, InsecureSkipVerify: !verify}
}

// largest computes the maximum raw RFC 5322 message size allowed based on MaxInbound (accounting for base64 expansion and headers).
func (m *mailbox) largest() int64 {
	limit := int64(m.link.Config.GetInt(gatewayconfig.MaxInbound))
	if limit <= 0 || limit > math.MaxInt64/2 {
		return 0
	}
	return limit/3*4 + limit/28 + 1<<20
}

// open connects and logs in to the IMAP inbox.
func (m *mailbox) open(ctx context.Context) (*imap, error) {
	cfg := m.link.Config
	host := strings.TrimSpace(cfg.GetString(emailconfig.IMAPHost))
	inbox, err := dialIMAP(ctx, host, cfg.GetInt(emailconfig.IMAPPort), cfg.GetString(emailconfig.IMAPSecurity),
		m.secure(host, cfg.GetBool(emailconfig.IMAPVerify)), m.address, m.password, m.largest())
	if _, refused := errors.AsType[*refusedLogin](err); refused {
		return nil, &wire.Fatal{Err: fmt.Errorf("The mail server rejected the password for %s: %v. Set Password in /settings email to "+
			"the correct password or an app password.", m.address, err)}
	}
	if err != nil {
		return nil, fmt.Errorf("Could not reach mail server %s: %w. Check Incoming server, Incoming port, and Incoming encryption in "+
			"/settings email.", host, err)
	}
	return inbox, nil
}

// watch polls the inbox on the configured interval and reconnects with backoff on errors.
func (m *mailbox) watch(ctx context.Context, inbox *imap) {
	defer close(m.done)
	failed := 0
	for {
		if err := m.read(ctx, inbox); err != nil {
			inbox.close()
			if ctx.Err() != nil {
				return
			}
			for {
				failed++
				wait := wire.Backoff(failed, 5*time.Minute)
				m.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("Failed to read mailbox")
				if !wire.Sleep(ctx, wait) {
					return
				}
				if inbox, err = m.open(ctx); err == nil {
					break
				}
				if fatal, ok := errors.AsType[*wire.Fatal](err); ok {
					m.link.Lost(fatal.Err)
					return
				}
			}
			continue
		}
		failed = 0
		if !wire.Sleep(ctx, m.link.Config.GetDuration(emailconfig.Poll)) {
			inbox.close()
			return
		}
	}
}

// read fetches new messages since the last saved UID, resetting to UIDNEXT if UIDVALIDITY changes.
func (m *mailbox) read(ctx context.Context, inbox *imap) error {
	from, validity := m.place()
	if inbox.validity != 0 && validity != inbox.validity {
		if validity != 0 {
			next, err := inbox.next()
			if err != nil {
				return err
			}
			m.link.Log().Warn().Uint32("before", validity).Uint32("now", inbox.validity).
				Msg("Mail server changed inbox UIDVALIDITY, skipping existing mail")
			return m.keep(next, inbox.validity)
		}
		if err := m.keep(max(from, 1), inbox.validity); err != nil {
			return err
		}
	}
	numbers, err := inbox.since(max(from, 1))
	if err != nil {
		return err
	}
	for _, number := range numbers {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := m.take(inbox, number); err != nil {
			return err
		}
		if err := inbox.seen(number); err != nil {
			return err
		}
		if err := m.keep(number+1, inbox.validity); err != nil {
			return err
		}
	}
	m.sweep()
	return nil
}

// take screens headers before fetching the full email body, skipping oversized or rejected messages.
func (m *mailbox) take(inbox *imap, number uint32) error {
	head, whole, err := inbox.headers(number)
	if err != nil {
		return err
	}
	if !whole {
		m.link.Log().Warn().Uint32("number", number).Msg("Skipped email with unreadable or truncated headers")
		return nil
	}
	screened, err := parse(append(head, "\r\n"...))
	if err != nil {
		m.link.Log().Warn().Uint32("number", number).Err(err).Msg("Skipped email with malformed headers")
		return nil
	}
	if why, unconfirmed := m.refused(screened); why != "" {
		m.left(number, why, unconfirmed)
		return nil
	}
	raw, err := inbox.fetch(number)
	if errors.Is(err, errTooLarge) {
		m.link.Log().Warn().Uint32("number", number).AnErr("why", err).Msg("Skipped oversized email")
		return nil
	}
	if err != nil {
		return err
	}
	m.arrived(raw, number)
	return nil
}

// refused returns a rejection reason if l should not be processed (multi-sender, automated, self-sent, or unauthenticated).
func (m *mailbox) refused(l *letter) (why string, unconfirmed bool) {
	sender := strings.ToLower(l.from.Address)
	switch {
	case l.senders > 1:
		return "multiple senders in From header", false
	case sender == "":
		return "missing sender address", false
	case sender == strings.ToLower(m.address):
		return "sent by this mailbox", false
	case l.automated:
		return "automated or bulk message", false
	case !m.confirmed:
		return "", false
	}
	if ok, why := confirmed(l.results, sender, m.server); !ok {
		return why, true
	}
	return "", false
}

// left logs skipped messages, warning when sender authentication failed.
func (m *mailbox) left(number uint32, why string, unconfirmed bool) {
	if unconfirmed {
		m.link.Log().Warn().Uint32("number", number).Str("why", why).Msg("Skipped email with unconfirmed sender")
		return
	}
	m.link.Log().Debug().Uint32("number", number).Str("why", why).Msg("Skipped email")
}

// arrived parses a fetched email, saves attachments, and forwards it to the host.
func (m *mailbox) arrived(raw []byte, number uint32) {
	l, err := parse(raw)
	if err != nil {
		m.link.Log().Warn().Uint32("number", number).Err(err).Msg("Failed to parse email")
		return
	}
	if why, unconfirmed := m.refused(l); why != "" {
		m.left(number, why, unconfirmed)
		return
	}
	sender := strings.ToLower(l.from.Address)
	m.mu.Lock()
	m.threads[sender] = thread{subject: l.subject, id: l.id, references: l.references, name: l.from.Name}
	m.mu.Unlock()
	out := gateway.Message{ID: strs.Filled(l.id, strconv.FormatUint(uint64(number), 10)), Chat: gateway.Chat{ID: sender, Kind: gateway.Direct,
		Title: l.from.Name}, From: gateway.Person{ID: sender, Name: strs.Filled(l.from.Name, sender)}, Mentioned: true, Time: l.date}
	out.Text = l.text
	if subject := strings.TrimSpace(l.subject); subject != "" && !strings.HasPrefix(strings.ToLower(subject), "re:") {
		out.Text = strings.TrimSpace("Subject: " + subject + "\n\n" + l.text)
	}
	if l.answers != "" {
		out.Reply = &gateway.Quote{ID: l.answers, Own: strings.HasPrefix(l.answers, "<"+ownMark)}
	}
	folder := filepath.Join(m.link.Folder(), "media", time.Now().Format("2006-01-02"))
	for _, file := range l.files {
		if m.skip || os.MkdirAll(folder, 0o700) != nil {
			break
		}
		path := filepath.Join(folder, strs.Random(8)+"-"+strings.Map(func(r rune) rune {
			if r == '/' || r == '\\' || r < ' ' {
				return '_'
			}
			return r
		}, file.name))
		if err := os.WriteFile(path, file.data, 0o600); err != nil {
			continue
		}
		out.Files = append(out.Files, gateway.File{Kind: fileKind(file), Name: file.name, MIME: file.kind, Size: int64(len(file.data)), Path: path})
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	m.link.Receive(out)
}

// sweep removes unclaimed inbound attachment files older than 24 hours.
func (m *mailbox) sweep() {
	root := filepath.Join(m.link.Folder(), "media")
	days, _ := os.ReadDir(root)
	for _, day := range days {
		folder := filepath.Join(root, day.Name())
		files, _ := os.ReadDir(folder)
		for _, file := range files {
			if info, err := file.Info(); err == nil && time.Since(info.ModTime()) > unclaimed {
				os.Remove(filepath.Join(folder, file.Name()))
			}
		}
		// Ignore non-empty date directories.
		os.Remove(folder)
	}
}

func (m *mailbox) Identity() gateway.Person {
	return gateway.Person{ID: m.address, Name: m.address, Bot: true}
}

// Describe returns chat metadata for an email address using the sender's last known display name.
func (m *mailbox) Describe(_ context.Context, id string) (gateway.Chat, error) {
	m.mu.Lock()
	last := m.threads[strings.ToLower(id)]
	m.mu.Unlock()
	return gateway.Chat{ID: id, Kind: gateway.Direct, Title: strs.Filled(last.name, id)}, nil
}

func (m *mailbox) Close() error {
	m.stop()
	select {
	case <-m.done:
	case <-time.After(5 * time.Second):
	}
	return nil
}

// Send sends an email reply to place.ID, threading it onto the sender's last message when available.
func (m *mailbox) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	to, err := mail.ParseAddress(place.ID)
	if err != nil {
		return gateway.Sent{}, gateway.Refuse(fmt.Errorf("%q is not a valid email address.", place.ID))
	}
	var files []attached
	for _, file := range out.Files {
		body, size, err := m.link.Open(ctx, file)
		if err != nil {
			return gateway.Sent{}, err
		}
		if size > attachment {
			body.Close()
			return gateway.Sent{}, gateway.Refuse(fmt.Errorf("%s is %s, exceeding the email attachment limit.", file.Name, strs.Size(float64(size))))
		}
		data, err := io.ReadAll(io.LimitReader(body, attachment+1))
		body.Close()
		if err != nil {
			return gateway.Sent{}, err
		}
		files = append(files, attached{name: strs.Filled(file.Name, filepath.Base(file.Path), "file"), kind: file.MIME, data: data})
	}
	m.mu.Lock()
	last := m.threads[strings.ToLower(to.Address)]
	m.mu.Unlock()
	subject := "Message from " + strs.Filled(m.link.Config.GetString(emailconfig.DisplayName), "icebath")
	if last.id != "" || last.subject != "" {
		subject = answering(last.subject)
	}
	_, domain, _ := strings.Cut(m.address, "@")
	id := "<" + ownMark + strs.Random(24) + "@" + strs.Filled(domain, "icebath") + ">"
	from := mail.Address{Name: strings.TrimSpace(m.link.Config.GetString(emailconfig.DisplayName)), Address: m.address}
	message := compose(from, to.Address, subject, out.Text, id, last.id, last.references, files, time.Now())
	if err := m.deliver(ctx, to.Address, message); err != nil {
		return gateway.Sent{}, err
	}
	// Update thread metadata so subsequent replies chain onto this message.
	m.mu.Lock()
	m.threads[strings.ToLower(to.Address)] = thread{subject: strs.Filled(last.subject, subject), id: id,
		references: strings.TrimSpace(last.references + " " + last.id), name: last.name}
	m.mu.Unlock()
	return gateway.Sent{IDs: []string{id}}, nil
}
