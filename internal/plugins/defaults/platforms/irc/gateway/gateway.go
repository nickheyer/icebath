package gateway

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	ircconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/irc/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Default maximum payload bytes per IRC line, leaving headroom for the 512-byte RFC limit and prefix.
const lineLimit = 400

// Connection idle timeout and keepalive ping interval.
const (
	silence = 4 * time.Minute
	pingGap = 90 * time.Second
)

// Flood-protection burst count and delay between subsequent lines.
const (
	burst   = 4
	spacing = 700 * time.Millisecond
)

// Registration timeout and delay before joining channels after NickServ IDENTIFY.
const (
	welcomeWait  = 45 * time.Second
	identifyWait = 3 * time.Second
)

const hint = "You are on IRC, using plain text (do not use Markdown, as markup renders literally). Each line is sent as a separate " +
	"message, so reply in short lines rather than long paragraphs or lists. File attachments are not supported; share a link instead."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:      ircconfig.Name,
		Title:     "IRC",
		About:     "An IRC network connection",
		Render:    func(markdown string) string { return markup.Render(markdown, markup.Plain) },
		Hint:      hint,
		Soundless: true,
		Access:    ircconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			return strings.TrimSpace(cfg.GetString(ircconfig.Server)) != "" && strings.TrimSpace(cfg.GetString(ircconfig.Nickname)) != ""
		},
		Connect: connect,
	})
}

// client manages a connection to an IRC server.
type client struct {
	link *gateway.Link

	mu sync.Mutex
	// Active TCP/TLS connection (nil while disconnected) and current nickname.
	conn net.Conn
	nick string
	// True when the server acknowledged the IRCv3 message-tags capability.
	tagged bool
	// Connection awaiting channel joins once NickServ identification finishes.
	unjoined net.Conn
	// Recent line counter and timestamp for flood-protection throttling.
	sent int
	last time.Time
	stop context.CancelFunc
	done chan struct{}
}

// Parsed IRC protocol line.
type line struct {
	tags            map[string]string
	prefix, command string
	params          []string
}

// parse splits a raw IRC protocol line into tags, prefix, command, and parameters.
func parse(raw string) line {
	var l line
	raw = strings.TrimRight(raw, "\r\n")
	if strings.HasPrefix(raw, "@") {
		var tags string
		tags, raw, _ = strings.Cut(raw[1:], " ")
		l.tags = map[string]string{}
		for _, tag := range strings.Split(tags, ";") {
			if name, value, _ := strings.Cut(tag, "="); name != "" {
				l.tags[name] = unescaped(value)
			}
		}
		raw = strings.TrimLeft(raw, " ")
	}
	if strings.HasPrefix(raw, ":") {
		l.prefix, raw, _ = strings.Cut(raw[1:], " ")
	}
	head, trailing, long := strings.Cut(raw, " :")
	fields := strings.Fields(head)
	if len(fields) == 0 {
		return l
	}
	l.command, l.params = strings.ToUpper(fields[0]), fields[1:]
	if long {
		l.params = append(l.params, trailing)
	}
	return l
}

// tagMarks returns the replacer applying the IRCv3 tag value escape sequences.
var tagMarks = sync.OnceValue(func() *strings.Replacer {
	return strings.NewReplacer(`\`, `\\`, ";", `\:`, " ", `\s`, "\r", `\r`, "\n", `\n`)
})

// escaped encodes an IRCv3 tag value.
func escaped(value string) string {
	return tagMarks().Replace(value)
}

// unescaped decodes an IRCv3 tag value.
func unescaped(value string) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] != '\\' || i+1 == len(value) {
			out.WriteByte(value[i])
			continue
		}
		i++
		switch value[i] {
		case ':':
			out.WriteByte(';')
		case 's':
			out.WriteByte(' ')
		case 'r':
			out.WriteByte('\r')
		case 'n':
			out.WriteByte('\n')
		default:
			out.WriteByte(value[i])
		}
	}
	return out.String()
}

// who splits the line prefix into nickname and user@host mask.
func (l line) who() (nick, mask string) {
	nick, mask, _ = strings.Cut(l.prefix, "!")
	return nick, mask
}

// another generates an alternate nickname when the requested one is already in use.
func another(asked, taken string) string {
	if taken == asked {
		return asked + "_"
	}
	if at := strings.LastIndexByte(taken, '_'); at >= 0 {
		if number, err := strconv.Atoi(taken[at+1:]); err == nil {
			return asked + "_" + strconv.Itoa(number+1)
		}
	}
	return asked + "_1"
}

// channel reports whether id begins with an IRC channel prefix.
func channel(id string) bool {
	return id != "" && strings.ContainsAny(id[:1], "#&!+")
}

// connect dials the IRC server, completes registration, and starts the reconnect loop.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	c := &client{link: link, done: make(chan struct{})}
	conn, reader, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	running, stop := context.WithCancel(link.Context())
	c.stop = stop
	go func() {
		defer close(c.done)
		failed := 0
		for {
			began := time.Now()
			err := c.listen(running, conn, reader)
			c.mu.Lock()
			c.conn = nil
			c.mu.Unlock()
			conn.Close()
			if running.Err() != nil {
				return
			}
			if time.Since(began) > time.Minute {
				failed = 0
			}
			for {
				failed++
				wait := wire.Backoff(failed, time.Minute)
				link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("IRC connection lost")
				if !wire.Sleep(running, wait) {
					return
				}
				if conn, reader, err = c.dial(running); err == nil {
					break
				}
			}
		}
	}()
	return c, nil
}

// dial connects to the IRC server, negotiates capabilities, authenticates, and initiates channel joins.
func (c *client) dial(ctx context.Context) (net.Conn, *bufio.Reader, error) {
	cfg := c.link.Config
	host := strings.TrimSpace(cfg.GetString(ircconfig.Server))
	address := net.JoinHostPort(host, strconv.Itoa(cfg.GetInt(ircconfig.Port)))
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	var conn net.Conn
	var err error
	if cfg.GetBool(ircconfig.TLS) {
		conn, err = httpx.DialTLS(ctx, dialer, "tcp", address, &tls.Config{ServerName: host, RootCAs: httpx.Pool(c.link.Env()),
			MinVersion: tls.VersionTLS12})
	} else {
		conn, err = httpx.Dialing(dialer)(ctx, "tcp", address)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("Unable to connect to IRC server at %s: %w. Check Server and Port in /settings irc.", address, err)
	}
	asked := strings.TrimSpace(cfg.GetString(ircconfig.Nickname))
	nick := asked
	write := func(text string) error {
		conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		_, err := conn.Write([]byte(text + "\r\n"))
		return err
	}
	if password := cfg.GetString(ircconfig.ServerPassword); password != "" {
		write("PASS " + password)
	}
	// Request message-tags if supported; servers without CAP support still proceed with NICK/USER.
	write("CAP REQ :message-tags")
	write("NICK " + nick)
	if err := write("USER " + nick + " 0 * :icebath"); err != nil {
		conn.Close()
		return nil, nil, err
	}
	reader := bufio.NewReaderSize(conn, 8<<10)
	conn.SetReadDeadline(time.Now().Add(welcomeWait))
	tagged := false
	for {
		raw, err := reader.ReadString('\n')
		if err != nil {
			conn.Close()
			return nil, nil, fmt.Errorf("IRC server at %s closed during registration: %w.", address, err)
		}
		switch l := parse(raw); l.command {
		case "PING":
			write("PONG :" + strings.Join(l.params, " "))
		case "CAP":
			if len(l.params) >= 3 && (l.params[1] == "ACK" || l.params[1] == "NAK") {
				tagged = tagged || l.params[1] == "ACK" && slices.Contains(strings.Fields(l.params[2]), "message-tags")
				write("CAP END")
			}
		case "433", "436":
			nick = another(asked, nick)
			write("NICK " + nick)
		case "464", "465", "ERROR":
			conn.Close()
			return nil, nil, fmt.Errorf("IRC server at %s rejected registration: %s. Check Nick and Server password in /settings irc.",
				address, strings.Join(l.params, " "))
		case "001":
			if len(l.params) > 0 && l.params[0] != "" {
				nick = l.params[0]
			}
			c.mu.Lock()
			c.conn, c.nick, c.tagged, c.unjoined = conn, nick, tagged, conn
			c.mu.Unlock()
			if password := cfg.GetString(ircconfig.NickServPassword); password != "" {
				write("PRIVMSG NickServ :IDENTIFY " + password)
				time.AfterFunc(identifyWait, func() { c.join(conn) })
			} else {
				c.join(conn)
			}
			return conn, reader, nil
		}
	}
}

// join joins all configured channels once for the active connection.
func (c *client) join(conn net.Conn) {
	c.mu.Lock()
	if c.unjoined != conn || c.conn != conn {
		c.mu.Unlock()
		return
	}
	c.unjoined = nil
	c.mu.Unlock()
	for _, entry := range c.link.Config.GetStringSlice(ircconfig.Channels) {
		// Env-configured lists arrive as a single comma-separated entry.
		for _, name := range strings.Split(entry, ",") {
			if name = strings.TrimSpace(name); name == "" {
				continue
			}
			if !channel(name) {
				name = "#" + name
			}
			c.write("JOIN " + name)
		}
	}
}

// listen reads incoming IRC lines until the connection closes, answering pings and dispatching messages.
func (c *client) listen(ctx context.Context, conn net.Conn, reader *bufio.Reader) error {
	asking := time.NewTicker(pingGap)
	defer asking.Stop()
	go func() {
		for {
			select {
			case <-ctx.Done():
				conn.Close()
				return
			case <-asking.C:
				if c.write("PING :icebath") != nil {
					return
				}
			}
		}
	}()
	for {
		conn.SetReadDeadline(time.Now().Add(silence))
		raw, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		switch l := parse(raw); l.command {
		case "PING":
			c.write("PONG :" + strings.Join(l.params, " "))
		case "NICK":
			// Track server-initiated nickname changes.
			if nick, _ := l.who(); len(l.params) > 0 && nick == c.name() {
				c.mu.Lock()
				c.nick = l.params[0]
				c.mu.Unlock()
			}
		case "900":
			// NickServ login confirmed; join channels requiring registered nicks.
			c.join(conn)
		case "NOTICE":
			if nick, _ := l.who(); strings.EqualFold(nick, "NickServ") {
				c.join(conn)
			}
		case "PRIVMSG":
			c.arrived(l)
		case "TAGMSG":
			c.reacted(l)
		case "ERROR":
			return errors.New(strings.Join(l.params, " "))
		}
	}
}

// name returns the client's current nickname.
func (c *client) name() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nick
}

// write sends one raw IRC line to the server, returning ErrOffline when disconnected.
func (c *client) write(text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return gateway.ErrOffline
	}
	c.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	_, err := c.conn.Write([]byte(text + "\r\n"))
	return err
}

// arrived parses an incoming PRIVMSG and forwards it to the gateway link.
func (c *client) arrived(l line) {
	if len(l.params) < 2 {
		return
	}
	nick, mask := l.who()
	self := c.name()
	target, text := l.params[0], l.params[1]
	if nick == "" || strings.EqualFold(nick, self) {
		return
	}
	// Convert CTCP ACTION to "* nick action" and ignore other CTCP requests.
	if strings.HasPrefix(text, "\x01") {
		action, ok := strings.CutPrefix(strings.Trim(text, "\x01"), "ACTION ")
		if !ok {
			return
		}
		text = "* " + nick + " " + action
	}
	from := gateway.Person{ID: nick, Name: nick}
	if mask != "" {
		from.Aliases = []string{mask}
	}
	out := gateway.Message{ID: l.tags["msgid"], Chat: gateway.Chat{ID: nick, Kind: gateway.Direct}, From: from, Mentioned: true,
		Time: time.Now()}
	if channel(target) {
		out.Chat = gateway.Chat{ID: strings.ToLower(target), Kind: gateway.Channel, Title: target}
		out.Mentioned = false
		lead := strings.ToLower(text)
		if rest, ok := strings.CutPrefix(lead, strings.ToLower(self)); ok && (rest == "" || strings.ContainsAny(rest[:1], ":, ")) {
			out.Mentioned = true
			text = strings.TrimLeft(text[len(self):], ":, ")
		} else if strings.Contains(lead, strings.ToLower(self)) {
			out.Mentioned = true
		}
	}
	if out.Text = strings.TrimSpace(text); out.Text == "" {
		return
	}
	c.link.Receive(out)
}

// Identity returns the bot's network-scoped IRC identity.
func (c *client) Identity() gateway.Person {
	nick := c.name()
	return gateway.Person{ID: nick + "@" + strings.ToLower(strings.TrimSpace(c.link.Config.GetString(ircconfig.Server))), Name: nick, Bot: true}
}

// Describe builds a gateway.Chat for an IRC channel or direct-message nickname.
func (c *client) Describe(_ context.Context, id string) (gateway.Chat, error) {
	if channel(id) {
		return gateway.Chat{ID: strings.ToLower(id), Kind: gateway.Channel, Title: id}, nil
	}
	return gateway.Chat{ID: id, Kind: gateway.Direct, Title: id}, nil
}

// reacted forwards an IRCv3 draft reaction TAGMSG to the gateway link.
func (c *client) reacted(l line) {
	nick, mask := l.who()
	target := l.tags["+draft/reply"]
	if len(l.params) == 0 || nick == "" || strings.EqualFold(nick, c.name()) || target == "" {
		return
	}
	emoji, removed := l.tags["+draft/react"], false
	if emoji == "" {
		emoji, removed = l.tags["+draft/unreact"], true
	}
	if emoji == "" {
		return
	}
	chat := gateway.Chat{ID: nick, Kind: gateway.Direct}
	if channel(l.params[0]) {
		chat = gateway.Chat{ID: strings.ToLower(l.params[0]), Kind: gateway.Channel, Title: l.params[0]}
	}
	from := gateway.Person{ID: nick, Name: nick}
	if mask != "" {
		from.Aliases = []string{mask}
	}
	c.link.Receive(gateway.Message{Chat: chat, From: from, Reaction: &gateway.Reaction{Message: target, Emoji: emoji, Removed: removed}})
}

// React sends an IRCv3 +draft/react TAGMSG for a message.
func (c *client) React(_ context.Context, chat gateway.Chat, id, emoji string) error {
	return c.mark(chat, id, "+draft/react", emoji)
}

// Unreact sends an IRCv3 +draft/unreact TAGMSG for a message.
func (c *client) Unreact(_ context.Context, chat gateway.Chat, id, emoji string) error {
	return c.mark(chat, id, "+draft/unreact", emoji)
}

// mark sends an IRCv3 reaction TAGMSG if message-tags are supported.
func (c *client) mark(chat gateway.Chat, id, tag, emoji string) error {
	c.mu.Lock()
	tagged := c.tagged
	c.mu.Unlock()
	if !tagged || id == "" {
		return errors.New("This IRC server does not support message reactions (IRCv3 message-tags missing).")
	}
	return c.write("@+draft/reply=" + escaped(id) + ";" + tag + "=" + escaped(emoji) + " TAGMSG " + chat.ID)
}

// wrapped splits text into UTF-8-safe chunks of at most limit bytes, preferring word boundaries.
func wrapped(text string, limit int) []string {
	var out []string
	for len(text) > limit {
		cut := max(limit, 0)
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		if space := strings.LastIndexByte(text[:cut], ' '); space > limit/2 {
			cut = space
		}
		if cut == 0 {
			_, cut = utf8.DecodeRuneInString(text)
		}
		out = append(out, strings.TrimSpace(text[:cut]))
		text = strings.TrimSpace(text[cut:])
	}
	if text != "" {
		out = append(out, text)
	}
	return out
}

// Send wraps and transmits outgoing text line by line, applying flood-protection pacing after the initial burst.
func (c *client) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	if len(out.Files) > 0 && out.Text == "" {
		return gateway.Sent{}, gateway.Refuse(errors.New("IRC does not support file attachments."))
	}
	target := place.ID
	if strings.ContainsAny(target, " \r\n,") || target == "" {
		return gateway.Sent{}, gateway.Refuse(fmt.Errorf("Invalid IRC target %q.", target))
	}
	limit := c.link.Config.GetInt(ircconfig.LineLength)
	if limit <= 0 {
		limit = lineLimit
	}
	limit = min(limit, 510-len("PRIVMSG "+target+" :")-2)
	for _, text := range strings.Split(out.Text, "\n") {
		for _, part := range wrapped(strings.TrimRight(text, " \t\r"), limit) {
			c.mu.Lock()
			if time.Since(c.last) > 4*spacing {
				c.sent = 0
			}
			c.sent++
			wait := c.sent > burst
			c.last = time.Now()
			c.mu.Unlock()
			if wait && !wire.Sleep(ctx, spacing) {
				return gateway.Sent{}, ctx.Err()
			}
			if err := c.write("PRIVMSG " + target + " :" + part); err != nil {
				return gateway.Sent{}, err
			}
		}
	}
	return gateway.Sent{}, nil
}

// Close sends QUIT and shuts down the IRC connection.
func (c *client) Close() error {
	c.write("QUIT :icebath is leaving")
	c.stop()
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
	}
	return nil
}
