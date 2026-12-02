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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	emailconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/email/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest sending one mail may take, and the largest file an answer carries
const (
	sendLimit  = 2 * time.Minute
	attachment = 20 << 20
)

// Most pictures one mail of a reply carries, every picture of a reply as far as replies go
const mostPictures = 100

// How long the files of a mail stay in the folder of the connection when the host did not take them, such as those of someone the
// profile does not let in
const unclaimed = 24 * time.Hour

// Start of the ids of the mail the mailbox sends, which tells an answer to it from an answer to someone else's mail
const ownMark = "icebath-"

const hint = "You are answering by email. Your reply is sent as a mail in plain text and HTML, so Markdown is fine: headings, lists, " +
	"links and code all show. Write as one writes mail: a whole answer rather than a line at a time, since each reply is a mail of " +
	"its own. To attach a file, put MEDIA:/absolute/path on a line of its own."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:  emailconfig.Name,
		Title: "Email",
		About: "A mailbox the agent reads and answers",
		// The pictures of a reply go in one mail, attached together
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

// A profile's mailbox
type mailbox struct {
	link              *gateway.Link
	address, password string
	// The files mail carries are left out
	skip bool
	// Only mail whose sender the server of the name confirmed is read
	confirmed bool
	server    string

	mu sync.Mutex
	// The last mail of each sender: what it was about, its id, the ids it answered and the sender's name, so an answer goes out as an
	// answer to it
	threads map[string]thread
	stop    context.CancelFunc
	done    chan struct{}
}

type thread struct {
	subject, id, references, name string
}

// Signs in to the mailbox and to the server mail is sent through, which says whether both take the password, and keeps looking at the
// mailbox for new mail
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
	// A password the server mail is sent through does not take shows now rather than at the first answer
	if err := m.probe(ctx); err != nil {
		inbox.close()
		return nil, err
	}
	// Mail that was there before the mailbox was first read is nobody's message to the agent
	if next, _ := m.place(); next == 0 {
		first, err := inbox.next()
		if err != nil {
			inbox.close()
			return nil, fmt.Errorf("The mailbox can't be read: %w.", err)
		}
		if err := m.keep(first, inbox.validity); err != nil {
			inbox.close()
			return nil, err
		}
	}
	if m.confirmed && m.server == "" {
		link.Tell("Email reads no mail until Mail server ID in /settings email names the server your mail arrives at, the name that " +
			"starts the Authentication-Results line it adds to each mail. Or turn Confirmed senders only off there to read mail whoever " +
			"its From line names.")
	}
	running, stop := context.WithCancel(link.Context())
	m.stop = stop
	go m.watch(running, inbox)
	return m, nil
}

// Where reading the mailbox left off: the number of the next mail to read and what the server numbered its mail by then, either zero
// when it is not known
func (m *mailbox) place() (next, validity uint32) {
	number := func(name string) uint32 {
		data, _ := os.ReadFile(filepath.Join(m.link.Folder(), name))
		n, _ := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 32)
		return uint32(n)
	}
	return number("next"), number("validity")
}

// Keeps where reading the mailbox left off, so mail that came while nothing ran is read once it does
func (m *mailbox) keep(next, validity uint32) error {
	if err := fsx.Write(filepath.Join(m.link.Folder(), "next"), []byte(strconv.FormatUint(uint64(next), 10)), 0o600); err != nil {
		return err
	}
	if validity == 0 {
		return nil
	}
	return fsx.Write(filepath.Join(m.link.Folder(), "validity"), []byte(strconv.FormatUint(uint64(validity), 10)), 0o600)
}

// How a connection to the server of the host is encrypted: with the authorities of the profile's environment, and without a check of
// the certificate the server shows where the profile turned the check off
func (m *mailbox) secure(host string, verify bool) *tls.Config {
	return &tls.Config{ServerName: host, RootCAs: httpx.Pool(m.link.Env()), MinVersion: tls.VersionTLS12, InsecureSkipVerify: !verify}
}

// Most bytes one mail may be: a file as large as the settings take from a message, in the base64 mail carries files in with its line
// ends, and a MiB more for the headers and the text; no limit where the settings set none
func (m *mailbox) largest() int64 {
	limit := int64(m.link.Config.GetInt(gatewayconfig.MaxInbound))
	if limit <= 0 || limit > math.MaxInt64/2 {
		return 0
	}
	return limit/3*4 + limit/28 + 1<<20
}

// Opens the mailbox on the server mail is read from
func (m *mailbox) open(ctx context.Context) (*imap, error) {
	cfg := m.link.Config
	host := strings.TrimSpace(cfg.GetString(emailconfig.IMAPHost))
	inbox, err := dialIMAP(ctx, host, cfg.GetInt(emailconfig.IMAPPort), cfg.GetString(emailconfig.IMAPSecurity),
		m.secure(host, cfg.GetBool(emailconfig.IMAPVerify)), m.address, m.password, m.largest())
	if _, refused := errors.AsType[*refusedLogin](err); refused {
		return nil, &wire.Fatal{Err: fmt.Errorf("The mail server does not take the password of %s: %v. Put the right one, or an app "+
			"password, into Password in /settings email.", m.address, err)}
	}
	if err != nil {
		return nil, fmt.Errorf("The mail server %s can't be reached: %w. Check Incoming server, its port and its encryption in "+
			"/settings email.", host, err)
	}
	return inbox, nil
}

// Looks at the mailbox for new mail every little while until the connection ends, opening it again after a wait when it falls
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
				m.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("The mailbox can't be read")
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

// Reads the mail that arrived since the last look, each handed on, marked as read and the place moved past it. Where the server
// numbered its mail anew since, the mail it holds now is taken as read, as the place kept counts in numbers that mean other mail now
func (m *mailbox) read(ctx context.Context, inbox *imap) error {
	from, validity := m.place()
	if inbox.validity != 0 && validity != inbox.validity {
		if validity != 0 {
			next, err := inbox.next()
			if err != nil {
				return err
			}
			m.link.Log().Warn().Uint32("before", validity).Uint32("now", inbox.validity).
				Msg("The mail server numbered the mail of its inbox anew, so the mail in it now is taken as read")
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

// Hands on the mail of the number unless it is no message to answer, which its headers tell before the mail is read whole. A mail
// larger than one may be is left out
func (m *mailbox) take(inbox *imap, number uint32) error {
	head, whole, err := inbox.headers(number)
	if err != nil {
		return err
	}
	if !whole {
		m.link.Log().Warn().Uint32("number", number).Msg("A mail whose headers can't be read was left out")
		return nil
	}
	screened, err := parse(append(head, "\r\n"...))
	if err != nil {
		m.link.Log().Warn().Uint32("number", number).Err(err).Msg("A mail whose headers can't be read was left out")
		return nil
	}
	if why, unconfirmed := m.refused(screened); why != "" {
		m.left(number, why, unconfirmed)
		return nil
	}
	raw, err := inbox.fetch(number)
	if errors.Is(err, errTooLarge) {
		m.link.Log().Warn().Uint32("number", number).AnErr("why", err).Msg("A mail was left out")
		return nil
	}
	if err != nil {
		return err
	}
	m.arrived(raw, number)
	return nil
}

// Why a mail is no message to answer, empty for one that is: one that names more senders than one or none, the mailbox's own, one a
// program sent, and where only confirmed senders are read one whose sender the server it arrived at did not confirm, which unconfirmed
// says
func (m *mailbox) refused(l *letter) (why string, unconfirmed bool) {
	sender := strings.ToLower(l.from.Address)
	switch {
	case l.senders > 1:
		return "it names more than one sender", false
	case sender == "":
		return "it names no sender", false
	case sender == strings.ToLower(m.address):
		return "the mailbox sent it", false
	case l.automated:
		return "a program sent it", false
	case !m.confirmed:
		return "", false
	}
	if ok, why := confirmed(l.results, sender, m.server); !ok {
		return why, true
	}
	return "", false
}

// Says a mail was left out and why: as a warning where its sender was not confirmed, which may be a forged sender or a server named
// wrong, and quietly for the rest
func (m *mailbox) left(number uint32, why string, unconfirmed bool) {
	if unconfirmed {
		m.link.Log().Warn().Uint32("number", number).Str("why", why).Msg("A mail whose sender was not confirmed was left out")
		return
	}
	m.link.Log().Debug().Uint32("number", number).Str("why", why).Msg("A mail was left out")
}

// Hands a mail to the host as a message of its sender: what it is about over its text, unless it only answers an earlier mail, and its
// files kept in the profile's folder where the profile takes them
func (m *mailbox) arrived(raw []byte, number uint32) {
	l, err := parse(raw)
	if err != nil {
		m.link.Log().Warn().Uint32("number", number).Err(err).Msg("A mail can't be read")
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

// Removes the files of mail the host did not take, such as mail of someone the profile does not let in, once they are a day old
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
		// A folder that still holds files stays
		os.Remove(folder)
	}
}

func (m *mailbox) Identity() gateway.Person {
	return gateway.Person{ID: m.address, Name: m.address, Bot: true}
}

// What email knows of a chat: the one person in it, by the name their last mail came with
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

// Sends the message as a mail to the chat's address: an answer to the sender's last mail when there is one, with its files attached
func (m *mailbox) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	to, err := mail.ParseAddress(place.ID)
	if err != nil {
		return gateway.Sent{}, gateway.Refuse(fmt.Errorf("%q is no email address.", place.ID))
	}
	var files []attached
	for _, file := range out.Files {
		body, size, err := m.link.Open(ctx, file)
		if err != nil {
			return gateway.Sent{}, err
		}
		if size > attachment {
			body.Close()
			return gateway.Sent{}, gateway.Refuse(fmt.Errorf("%s is %s, more than a mail carries.", file.Name, strs.Size(float64(size))))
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
	subject := "A message from " + strs.Filled(m.link.Config.GetString(emailconfig.DisplayName), "icebath")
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
	// The next answer in a row hangs under this one
	m.mu.Lock()
	m.threads[strings.ToLower(to.Address)] = thread{subject: strs.Filled(last.subject, subject), id: id,
		references: strings.TrimSpace(last.references + " " + last.id), name: last.name}
	m.mu.Unlock()
	return gateway.Sent{IDs: []string{id}}, nil
}
