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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	ircconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/irc/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most bytes of text one line carries where the profile sets no other length, which leaves room in the 512 a line may be for who it
// is from and to
const lineLimit = 400

// How long the server may stay silent before the connection counts as fallen, and how often it is asked whether it is there
const (
	silence = 4 * time.Minute
	pingGap = 90 * time.Second
)

// Lines sent at once before the rest are spaced out, and the space between them, so the network does not drop the nick for flooding
const (
	burst   = 4
	spacing = 700 * time.Millisecond
)

// Longest the sign-in on the server may take, and the longest the channels wait for NickServ to say the nick is known, as a channel
// may let in only nicks that are
const (
	welcomeWait  = 45 * time.Second
	identifyWait = 3 * time.Second
)

const hint = "You are on IRC, in plain text: no Markdown, because its markup would show literally. Every line is sent as a separate " +
	"message, so answer in a few short lines, never in long paragraphs or lists. Files can't be sent, so share a link instead."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:      ircconfig.Name,
		Title:     "IRC",
		About:     "A nick on an IRC network",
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

// A profile's nick on an IRC network
type client struct {
	link *gateway.Link

	mu sync.Mutex
	// The connection lines are written to, nil while there is none, and the nick the network knows the profile by now
	conn net.Conn
	nick string
	// The server carries the tags of IRCv3 on the connection, which the ids of messages and reactions ride on
	tagged bool
	// The connection whose channels are yet to be joined, once NickServ knows the nick or has had long enough to say so
	unjoined net.Conn
	// Lines sent in a row lately, which spaces out the ones past a burst
	sent int
	last time.Time
	stop context.CancelFunc
	done chan struct{}
}

// One line of the protocol: the tags of IRCv3 it carries, who it is from, what it says to do and what with
type line struct {
	tags            map[string]string
	prefix, command string
	params          []string
}

// Reads a line of the protocol apart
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

// How the value of a tag is written on a line, and what each mark stands for
var tagMarks = strings.NewReplacer(`\`, `\\`, ";", `\:`, " ", `\s`, "\r", `\r`, "\n", `\n`)

// The value of a tag as a line carries it
func escaped(value string) string {
	return tagMarks.Replace(value)
}

// The value of a tag as it was before a line carried it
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

// The nick a line is from, and the rest of who sent it
func (l line) who() (nick, mask string) {
	nick, mask, _ = strings.Cut(l.prefix, "!")
	return nick, mask
}

// The nick tried once the network said the one tried before is taken: the nick asked for with an underscore after it, then with a
// number after that which grows with each try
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

// Whether a chat of IRC is a channel rather than a nick
func channel(id string) bool {
	return id != "" && strings.ContainsAny(id[:1], "#&!+")
}

// Signs the nick in on the server and joins its channels, then keeps the connection: opened again after a wait each time it falls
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
				link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("The connection to the IRC server fell")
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

// Opens a connection to the server and signs the nick in: the tags of IRCv3 asked for, its passwords given, a nick that is taken tried
// again as another, and once the server said welcome NickServ told who the nick is and the channels of the profile joined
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
		return nil, nil, fmt.Errorf("The IRC server at %s can't be reached: %w. Check Server and Port in /settings irc.", address, err)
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
	// A server that knows no tags says so, or says nothing, and signs the nick in all the same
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
			return nil, nil, fmt.Errorf("The IRC server at %s did not let the nick in: %w.", address, err)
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
			return nil, nil, fmt.Errorf("The IRC server at %s refused the nick: %s. Check Nick and Server password in /settings irc.",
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

// Joins the channels of the profile on the connection, once, while it is still the one in use
func (c *client) join(conn net.Conn) {
	c.mu.Lock()
	if c.unjoined != conn || c.conn != conn {
		c.mu.Unlock()
		return
	}
	c.unjoined = nil
	c.mu.Unlock()
	for _, entry := range c.link.Config.GetStringSlice(ircconfig.Channels) {
		// A list set by a variable comes as one item with commas in it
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

// Reads what the server says until the connection falls, answering its pings and asking it now and then whether it is there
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
			// The network may give the nick another name, which is the one people call from then on
			if nick, _ := l.who(); len(l.params) > 0 && nick == c.name() {
				c.mu.Lock()
				c.nick = l.params[0]
				c.mu.Unlock()
			}
		case "900":
			// NickServ knows the nick now, so a channel that lets in only known nicks lets it in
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

// The nick the network knows the profile by now
func (c *client) name() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nick
}

// Writes one line to the server, ErrOffline while no connection is open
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

// Hands something said in a channel or to the nick to the host, by the id the server gave it where it gives ids. A message that starts
// with the nick, or names it, calls the profile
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
	// What a user does rather than says comes wrapped as an action, and anything else wrapped so is no message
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

// The nick by the network it is on, as one nick is another user's on another network
func (c *client) Identity() gateway.Person {
	nick := c.name()
	return gateway.Person{ID: nick + "@" + strings.ToLower(strings.TrimSpace(c.link.Config.GetString(ircconfig.Server))), Name: nick, Bot: true}
}

// What IRC tells of a chat: a channel by its name, otherwise the user of the nick
func (c *client) Describe(_ context.Context, id string) (gateway.Chat, error) {
	if channel(id) {
		return gateway.Chat{ID: strings.ToLower(id), Kind: gateway.Channel, Title: id}, nil
	}
	return gateway.Chat{ID: id, Kind: gateway.Direct, Title: id}, nil
}

// Hands a reaction someone set on a message, or took off it, to the host: a tag message of IRCv3 that names the message by its id,
// in a channel or to the nick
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

// Marks a message with an emoji, as the clients that know the reactions of IRCv3 show it
func (c *client) React(_ context.Context, chat gateway.Chat, id, emoji string) error {
	return c.mark(chat, id, "+draft/react", emoji)
}

// Takes the mark of an emoji off a message, where the clients know how
func (c *client) Unreact(_ context.Context, chat gateway.Chat, id, emoji string) error {
	return c.mark(chat, id, "+draft/unreact", emoji)
}

// Sends the tag of a reaction to the message of the id, which rides on the tags of IRCv3 alone
func (c *client) mark(chat gateway.Chat, id, tag, emoji string) error {
	c.mu.Lock()
	tagged := c.tagged
	c.mu.Unlock()
	if !tagged || id == "" {
		return errors.New("The IRC server does not support reactions because its messages have no ids.")
	}
	return c.write("@+draft/reply=" + escaped(id) + ";" + tag + "=" + escaped(emoji) + " TAGMSG " + chat.ID)
}

// Parts of a line that each fit the bytes one message carries, cut at spaces where there are any and never inside a character, one
// character a part where the limit holds less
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

// Says the message in the channel or to the user, each line of it a message of its own within the length the profile sets and what
// a line to the chat leaves room for, the lines past the first few spaced out so the network does not take the nick for a flood
func (c *client) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	if len(out.Files) > 0 && out.Text == "" {
		return gateway.Sent{}, gateway.Refuse(errors.New("IRC does not support files."))
	}
	target := place.ID
	if strings.ContainsAny(target, " \r\n,") || target == "" {
		return gateway.Sent{}, gateway.Refuse(fmt.Errorf("%q is not an IRC channel or nick.", target))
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

// Leaves the network
func (c *client) Close() error {
	c.write("QUIT :icebath is leaving")
	c.stop()
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
	}
	return nil
}
