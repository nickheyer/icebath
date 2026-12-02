package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	ntfyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/ntfy/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most a message holds, in bytes, before the server turns it into a file
const messageLimit = 4000

// Longest a publish may take, and how long the stream may stay silent before it counts as fallen: the server says it is alive well
// within that
const (
	callLimit = 60 * time.Second
	silence   = 3 * time.Minute
)

// Ids of the messages the topic published itself that are remembered, so its own answers are not read as messages
const ownKept = 256

// Tag every answer is published with, so no connection that reads the topic, of this profile or another, takes an answer for a message
const ownTag = "icebath"

// What the agent is told of writing on ntfy, by whether answers are published as Markdown
func hint(markdown bool) string {
	shown := "Markdown renders in the ntfy app: bold, italic, lists, links and code."
	if !markdown {
		shown = "Notifications show plain text, so write no Markdown."
	}
	return "You are on ntfy, where each reply arrives as a push notification on a phone. " + shown + " Keep replies short. To send a " +
		"file, put MEDIA:/absolute/path on a line of its own, and it is attached to a notification."
}

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:    ntfyconfig.Name,
		Title:   "ntfy",
		About:   "A topic of an ntfy server",
		Limit:   messageLimit,
		Measure: markup.Bytes,
		Hint:    hint(true),
		HintOf:  func(cfg *config.Config) string { return hint(cfg.GetBool(ntfyconfig.Markdown)) },
		Access:  ntfyconfig.Shape,
		Ready:   func(cfg *config.Config) bool { return strings.TrimSpace(cfg.GetString(ntfyconfig.Topic)) != "" },
		Connect: connect,
	})
}

// A profile's topic on an ntfy server
type topic struct {
	link                         *gateway.Link
	server, name, publish, token string
	client                       *http.Client
	// Answers are published as Markdown, and as plain text otherwise
	markdown bool

	// Held while the topic publishes, so a message that streams back before the server named it is not read as someone else's
	publishing sync.Mutex
	mu         sync.Mutex
	// Ids of the messages the topic published itself, oldest first
	own  []string
	stop context.CancelFunc
	done chan struct{}
}

// One line of the stream of a topic
type event struct {
	ID         string   `json:"id"`
	Time       int64    `json:"time"`
	Event      string   `json:"event"`
	Topic      string   `json:"topic"`
	Title      string   `json:"title"`
	Message    string   `json:"message"`
	Tags       []string `json:"tags"`
	Attachment *struct {
		Name string `json:"name"`
		URL  string `json:"url"`
		Type string `json:"type"`
		Size int64  `json:"size"`
	} `json:"attachment"`
}

// Opens the stream of the topic, which says whether the server lets the profile read it, and keeps reading it
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	t := &topic{link: link, server: strings.TrimRight(strs.Filled(cfg.GetString(ntfyconfig.Server), ntfyconfig.DefaultServer), "/"),
		name: strings.TrimSpace(cfg.GetString(ntfyconfig.Topic)), token: strings.TrimSpace(cfg.GetString(ntfyconfig.Token)),
		client: link.Client(0), markdown: cfg.GetBool(ntfyconfig.Markdown), done: make(chan struct{})}
	t.publish = strs.Filled(cfg.GetString(ntfyconfig.Publish), t.name)
	reading, stop := context.WithCancel(link.Context())
	t.stop = stop
	stream, err := t.open(reading)
	if err != nil {
		stop()
		return nil, err
	}
	go t.read(reading, stream)
	return t, nil
}

// Signs the request in as the account of the profile: a user name and a password with a colon between them, or an access token
func (t *topic) authorize(request *http.Request) {
	if user, password, ok := strings.Cut(t.token, ":"); ok {
		request.SetBasicAuth(user, password)
	} else if t.token != "" {
		request.Header.Set("Authorization", "Bearer "+t.token)
	}
}

// Opens the stream of what is published to the topic from now on
func (t *topic) open(ctx context.Context) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, t.server+"/"+url.PathEscape(t.name)+"/json", nil)
	if err != nil {
		return nil, err
	}
	t.authorize(request)
	response, err := t.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("The ntfy server at %s can't be reached: %w. Check its address in /settings ntfy.", t.server, err)
	}
	if response.StatusCode/100 != 2 {
		response.Body.Close()
		switch response.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, &wire.Fatal{Err: fmt.Errorf("The ntfy server does not let you read the topic %s. Put the token of an account that "+
				"may into Token in /settings ntfy.", t.name)}
		case http.StatusNotFound:
			return nil, &wire.Fatal{Err: fmt.Errorf("The ntfy server at %s has no topic %s. Check the address of the server and the topic "+
				"in /settings ntfy.", t.server, t.name)}
		}
		return nil, fmt.Errorf("The ntfy server answered %s for the topic %s, so it is read again after a wait.", response.Status, t.name)
	}
	return response.Body, nil
}

// Reads the stream until the connection ends, opening it again after a wait each time it falls
func (t *topic) read(ctx context.Context, stream io.ReadCloser) {
	defer close(t.done)
	failed := 0
	for {
		began := time.Now()
		err := t.lines(ctx, stream)
		stream.Close()
		if ctx.Err() != nil {
			return
		}
		if time.Since(began) > time.Minute {
			failed = 0
		}
		for {
			failed++
			t.link.Log().Warn().Err(err).Msg("The stream of the ntfy topic fell")
			if !wire.Sleep(ctx, wire.Backoff(failed, time.Minute)) {
				return
			}
			if stream, err = t.open(ctx); err == nil {
				break
			}
			if fatal, ok := errors.AsType[*wire.Fatal](err); ok {
				t.link.Lost(fatal.Err)
				return
			}
		}
	}
}

// Reads the lines of one stream, each an event of the topic, until it ends or stays silent too long
func (t *topic) lines(ctx context.Context, stream io.ReadCloser) error {
	alive := time.AfterFunc(silence, func() { stream.Close() })
	defer alive.Stop()
	scanner := bufio.NewScanner(stream)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for scanner.Scan() {
		alive.Reset(silence)
		var e event
		if json.Unmarshal(scanner.Bytes(), &e) == nil && e.Event == "message" {
			t.arrived(e)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return io.EOF
}

// Hands a message published to the topic to the host, unless it is an answer, of this connection or of another that reads the topic. A
// topic tells nothing of who publishes, so the topic stands for the sender
func (t *topic) arrived(e event) {
	t.publishing.Lock()
	t.publishing.Unlock()
	t.mu.Lock()
	own := slices.Contains(t.own, e.ID)
	t.mu.Unlock()
	if own || slices.Contains(e.Tags, ownTag) {
		return
	}
	out := gateway.Message{ID: e.ID, Chat: gateway.Chat{ID: e.Topic, Kind: gateway.Direct, Title: e.Topic},
		From: gateway.Person{ID: e.Topic, Name: e.Topic}, Text: strings.TrimSpace(e.Message), Mentioned: true, Time: time.Unix(e.Time, 0)}
	if title := strings.TrimSpace(e.Title); title != "" {
		out.Text = strings.TrimSpace(title + "\n\n" + out.Text)
	}
	if a := e.Attachment; a != nil && a.URL != "" {
		kind := gateway.KindOf(a.Name)
		if family, _, _ := strings.Cut(a.Type, "/"); kind == gateway.Document && family == "image" {
			kind = gateway.Image
		}
		out.Files = append(out.Files, gateway.File{Kind: kind, Name: a.Name, MIME: a.Type, Size: a.Size, URL: a.URL})
		// The server writes a line of its own for a file published with no message
		if out.Text == "You received a file: "+a.Name {
			out.Text = ""
		}
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	t.link.Receive(out)
}

// Remembers a message as published by the topic itself
func (t *topic) published(id string) {
	if id == "" {
		return
	}
	t.mu.Lock()
	if t.own = append(t.own, id); len(t.own) > ownKept {
		t.own = t.own[len(t.own)-ownKept:]
	}
	t.mu.Unlock()
}

// Publishes one notification on the topic answers go to: text as its body, or a file as its body with the text as its message
func (t *topic) notify(ctx context.Context, to, text string, silent bool, file *gateway.File) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	var body io.Reader = strings.NewReader(text)
	method := http.MethodPost
	if file != nil {
		opened, _, err := t.link.Open(ctx, *file)
		if err != nil {
			return "", err
		}
		defer opened.Close()
		body, method = opened, http.MethodPut
	}
	request, err := http.NewRequestWithContext(ctx, method, t.server+"/"+url.PathEscape(to), body)
	if err != nil {
		return "", err
	}
	t.authorize(request)
	request.Header.Set("Tags", ownTag)
	if t.markdown {
		request.Header.Set("Markdown", "yes")
	}
	if silent {
		request.Header.Set("Priority", "low")
	}
	if file != nil {
		request.Header.Set("Filename", strs.Filled(file.Name, filepath.Base(file.Path), "file"))
		if text != "" {
			request.Header.Set("Message", strings.ReplaceAll(strs.Head(text, 1000), "\n", "\\n"))
		}
	}
	t.publishing.Lock()
	defer t.publishing.Unlock()
	var posted event
	if err := wire.Do(t.client, request, &posted); err != nil {
		if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusForbidden || failed.Status == http.StatusUnauthorized) {
			return "", gateway.Refuse(fmt.Errorf("The ntfy server does not let you publish to the topic %s. Put the token of an account "+
				"that may into Token in /settings ntfy.", to))
		}
		return "", err
	}
	t.published(posted.ID)
	return posted.ID, nil
}

// Publishes the message: an answer to the topic it was read from goes to the topic answers go to, which is the same unless the profile
// names another, and a message for another topic, such as a result delivered there, goes to that topic. Its text goes first, as plain
// text in parts within the limit where answers are no Markdown, then each file as a notification of its own
func (t *topic) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	to := t.publish
	if name := strings.TrimSpace(chat.ID); name != "" && name != t.name {
		to = name
	}
	texts := []string{out.Text}
	if !t.markdown {
		texts = gateway.Split(markup.Render(out.Text, markup.Plain), messageLimit, markup.Same, markup.Bytes)
	}
	var sent gateway.Sent
	for _, text := range texts {
		if strings.TrimSpace(text) == "" {
			continue
		}
		id, err := t.notify(ctx, to, text, out.Silent, nil)
		if err != nil {
			return sent, err
		}
		sent.IDs = append(sent.IDs, id)
	}
	for _, file := range out.Files {
		id, err := t.notify(ctx, to, "", out.Silent, &file)
		if err != nil {
			return sent, err
		}
		sent.IDs = append(sent.IDs, id)
	}
	return sent, nil
}

// What ntfy knows of a topic: its name, which stands for the one person who publishes to it
func (t *topic) Describe(_ context.Context, id string) (gateway.Chat, error) {
	return gateway.Chat{ID: id, Kind: gateway.Direct, Title: id}, nil
}

func (t *topic) Close() error {
	t.stop()
	select {
	case <-t.done:
	case <-time.After(5 * time.Second):
	}
	return nil
}
