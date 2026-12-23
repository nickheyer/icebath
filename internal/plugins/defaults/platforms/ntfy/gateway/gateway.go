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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	ntfyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/ntfy/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// messageLimit stays under ntfy's 4,096-byte limit so replies are not converted to attachments; longer replies are split by the host.
const messageLimit = 4000

// Timeouts for publishing a notification and detecting a stalled topic stream.
const (
	callLimit = 60 * time.Second
	silence   = 3 * time.Minute
)

// ownKept is the number of recently published message IDs tracked to ignore echoed replies.
const ownKept = 256

// ownTag marks published notifications so topic subscribers ignore echoed replies.
const ownTag = "icebath"

// hint returns agent formatting instructions for ntfy.
func hint(markdown bool) string {
	shown := "Markdown renders in the ntfy app: bold, italic, lists, links and code."
	if !markdown {
		shown = "Notifications show plain text, so do not write Markdown."
	}
	return "You are on ntfy, where each reply arrives as a push notification on a phone. " + shown + " Keep replies short. To send a " +
		"file, put MEDIA:/absolute/path on its own line to attach it to a notification."
}

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:    ntfyconfig.Name,
		IDFree:  true,
		Title:   "ntfy",
		About:   "An ntfy server topic",
		Limit:   messageLimit,
		Measure: markup.Bytes,
		Hint:    hint(true),
		HintOf:  func(cfg *config.Config) string { return hint(cfg.GetBool(ntfyconfig.Markdown)) },
		Access:  ntfyconfig.Shape,
		Ready:   func(cfg *config.Config) bool { return strings.TrimSpace(cfg.GetString(ntfyconfig.Topic)) != "" },
		Connect: connect,
	})
}

// topic represents an ntfy server topic connection.
type topic struct {
	link                         *gateway.Link
	server, name, publish, token string
	client                       *http.Client
	// markdown enables Markdown rendering on published notifications.
	markdown bool

	// publishing serializes publishes with inbound handling so echoed IDs are recorded before arrival.
	publishing sync.Mutex
	mu         sync.Mutex
	// own stores IDs of notifications published by this connection, oldest first.
	own  []string
	stop context.CancelFunc
	done chan struct{}
}

// event represents a single JSON event from an ntfy topic stream.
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

// connect opens and reads the ntfy topic stream.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	t := &topic{link: link, server: strings.TrimRight(cfg.GetString(ntfyconfig.Server), "/"),
		name: strings.TrimSpace(cfg.GetString(ntfyconfig.Topic)), token: strings.TrimSpace(cfg.GetString(ntfyconfig.Token)),
		client: link.Client(0), markdown: cfg.GetBool(ntfyconfig.Markdown), done: make(chan struct{})}
	t.publish = strings.TrimSpace(cfg.GetString(ntfyconfig.Publish))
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

// authorize applies Basic auth (user:password) or a Bearer token to request.
func (t *topic) authorize(request *http.Request) {
	if user, password, ok := strings.Cut(t.token, ":"); ok {
		request.SetBasicAuth(user, password)
	} else if t.token != "" {
		request.Header.Set("Authorization", "Bearer "+t.token)
	}
}

// open starts streaming new messages from the ntfy topic.
func (t *topic) open(ctx context.Context) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, t.server+"/"+url.PathEscape(t.name)+"/json", nil)
	if err != nil {
		return nil, err
	}
	t.authorize(request)
	response, err := t.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("Cannot reach the ntfy server at %s: %w. Check the server address in /settings ntfy.", t.server, err)
	}
	if response.StatusCode/100 != 2 {
		response.Body.Close()
		switch response.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, &wire.Fatal{Err: fmt.Errorf("Access denied reading ntfy topic %s. Set an authorized token in "+
				"/settings ntfy.", t.name)}
		case http.StatusNotFound:
			return nil, &wire.Fatal{Err: fmt.Errorf("The ntfy server at %s returned 404 for topic %s. Check the server address and topic "+
				"in /settings ntfy.", t.server, t.name)}
		}
		return nil, fmt.Errorf("The ntfy server returned %s for topic %s; retrying shortly.", response.Status, t.name)
	}
	return response.Body, nil
}

// read consumes the topic stream until closed, reconnecting with backoff on failure.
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
			t.link.Log().Warn().Err(err).Msg("ntfy topic stream disconnected")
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

// lines reads topic events from stream until EOF or read silence timeout.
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

// arrived forwards an inbound topic message to the host, ignoring echoes tagged by icebath.
// Because ntfy topics have no sender identity, the topic name is used as the sender.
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
		// Ignore the placeholder message ntfy generates for bodyless attachments.
		if out.Text == "You received a file: "+a.Name {
			out.Text = ""
		}
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	t.link.Receive(out)
}

// published records an outgoing notification ID to ignore its stream echo.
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

// notify publishes a text or file notification to the target topic.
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
	}
	t.publishing.Lock()
	defer t.publishing.Unlock()
	var posted event
	if err := wire.Do(t.client, request, &posted); err != nil {
		if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusForbidden || failed.Status == http.StatusUnauthorized) {
			refused := fmt.Errorf("Access denied publishing to ntfy topic %s. Set an authorized token in /settings ntfy.", to)
			// A forbidden topic is out of reach as a whole, so later deliveries to it stop until it is revived or reached again.
			if failed.Status == http.StatusForbidden {
				return "", gateway.RefuseGone(refused)
			}
			return "", gateway.Refuse(refused)
		}
		return "", err
	}
	t.published(posted.ID)
	return posted.ID, nil
}

// Send publishes text (split as plain text when Markdown is disabled) followed by each file to the reply or target topic.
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

// Describe returns direct chat metadata using the topic name.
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
