package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	smsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/sms/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// messageLimit is Twilio's documented 1,600-character limit per message; longer replies are split by the host.
const messageLimit = 1600

// callLimit bounds the duration of a Twilio API request.
const callLimit = 30 * time.Second

// maxPost bounds the incoming Twilio webhook request body size.
const maxPost = 1 << 20

// final lists Twilio error codes that should not be retried (invalid number, opt-out, or unsupported region).
var final = map[int]bool{21211: true, 21610: true, 21614: true, 21408: true, 21612: true, 21606: true}

const hint = "You are answering by SMS in plain text: avoid Markdown, because its syntax will appear literally. Keep replies brief, " +
	"a few sentences at most, since long messages are split into multiple parts. Local files cannot be sent by SMS, so describe what you " +
	"found in text and share a public URL when available."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:      smsconfig.Name,
		Title:     "SMS",
		About:     "Text messages through a Twilio number",
		Limit:     messageLimit,
		Render:    func(markdown string) string { return markup.Render(markdown, markup.Plain) },
		Hint:      hint,
		Soundless: true,
		Access:    smsconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			for _, key := range []string{smsconfig.AccountSID, smsconfig.AuthToken, smsconfig.PhoneNumber} {
				if strings.TrimSpace(cfg.GetString(key)) == "" {
					return false
				}
			}
			return true
		},
		Connect: connect,
	})
}

// number represents a configured Twilio phone number connection.
type number struct {
	link                   *gateway.Link
	base, sid, token, from string
	// Public webhook URL for signature verification; empty to derive it from each request.
	public string
	client *http.Client
	// Local listen address for incoming webhook requests.
	address string
}

// connect verifies Twilio credentials and starts the webhook listener.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	n := &number{link: link, base: strings.TrimRight(cfg.GetString(smsconfig.BaseURL), "/"),
		sid: strings.TrimSpace(cfg.GetString(smsconfig.AccountSID)), token: strings.TrimSpace(cfg.GetString(smsconfig.AuthToken)),
		from: strings.TrimSpace(cfg.GetString(smsconfig.PhoneNumber)), public: strings.TrimSpace(cfg.GetString(smsconfig.WebhookURL)),
		client: link.Client(0)}
	if err := n.call(ctx, http.MethodGet, "/2010-04-01/Accounts/"+url.PathEscape(n.sid)+".json", nil, nil); err != nil {
		if failed, ok := errors.AsType[*refusal](err); ok && failed.Status == http.StatusUnauthorized {
			return nil, errors.New("Twilio rejected the account SID and auth token. Copy them again from the Twilio console into " +
				"/settings sms.")
		}
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc(cfg.GetString(smsconfig.WebhookPath), n.Posted)
	// Health endpoint for tunnels or reverse proxies.
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })
	var err error
	if n.address, err = link.Serve(cfg.GetString(smsconfig.WebhookListen), link.Written(smsconfig.WebhookListen), mux); err != nil {
		return nil, err
	}
	return n, nil
}

func (n *number) Identity() gateway.Person {
	return gateway.Person{ID: n.from, Name: n.from, Bot: true}
}

func (n *number) Close() error { return nil }

// Describe returns a direct chat descriptor for the given phone number.
func (n *number) Describe(_ context.Context, id string) (gateway.Chat, error) {
	return gateway.Chat{ID: id, Kind: gateway.Direct, Title: id}, nil
}

// refusal represents an API error returned by Twilio.
type refusal struct {
	Status  int
	Code    int
	Message string
}

func (r *refusal) Error() string {
	if r.Message == "" {
		return fmt.Sprintf("Twilio returned %d %s.", r.Status, http.StatusText(r.Status))
	}
	return "Twilio error: " + strs.Sentence(r.Message)
}

// call performs an authenticated Twilio REST API request and decodes the response into out.
func (n *number) call(ctx context.Context, method, path string, form url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	request, err := http.NewRequestWithContext(ctx, method, n.base+path, body)
	if err != nil {
		return err
	}
	request.SetBasicAuth(n.sid, n.token)
	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	err = wire.Do(n.client, request, out)
	if failed, ok := errors.AsType[*wire.Error](err); ok {
		var bodyErr struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		json.Unmarshal([]byte(failed.Body), &bodyErr)
		refused := &refusal{Status: failed.Status, Code: bodyErr.Code, Message: bodyErr.Message}
		if final[refused.Code] {
			return gateway.Refuse(refused)
		}
		return refused
	}
	return err
}

// signed verifies the X-Twilio-Signature HMAC-SHA1 header against the webhook URL (with and without its default port) and sorted form fields.
func (n *number) signed(r *http.Request, form url.Values) bool {
	given := r.Header.Get("X-Twilio-Signature")
	if given == "" {
		return false
	}
	names := make([]string, 0, len(form))
	for name := range form {
		names = append(names, name)
	}
	slices.Sort(names)
	var fields strings.Builder
	for _, name := range names {
		for _, value := range form[name] {
			fields.WriteString(name + value)
		}
	}
	// Use the configured public URL if set; otherwise reconstruct candidates from the request host.
	addresses := []string{n.public}
	if n.public == "" {
		host := strs.Filled(r.Header.Get("X-Forwarded-Host"), r.Host)
		addresses = []string{"https://" + host + r.URL.RequestURI(), "http://" + host + r.URL.RequestURI()}
	}
	for _, address := range addresses {
		for _, signed := range []string{address, toggled(address)} {
			if signed == "" {
				continue
			}
			mac := hmac.New(sha1.New, []byte(n.token))
			mac.Write([]byte(signed + fields.String()))
			if subtle.ConstantTimeCompare([]byte(given), []byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))) == 1 {
				return true
			}
		}
	}
	return false
}

// toggled adds or removes the default port (:443 for https, :80 for http) on address; returns empty for non-standard ports or schemes.
func toggled(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return ""
	}
	head := parsed.Scheme + "://" + parsed.Host
	standard := map[string]string{"https": "443", "http": "80"}[parsed.Scheme]
	if standard == "" || !strings.HasPrefix(address, head) {
		return ""
	}
	var host string
	switch parsed.Port() {
	case standard:
		host = strings.TrimSuffix(parsed.Host, ":"+standard)
	case "":
		host = net.JoinHostPort(parsed.Hostname(), standard)
	default:
		return ""
	}
	return parsed.Scheme + "://" + host + address[len(head):]
}

// Posted handles an incoming Twilio SMS/MMS webhook request.
func (n *number) Posted(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxPost)
	if r.Method != http.MethodPost || r.ParseForm() != nil {
		http.Error(w, "Invalid Twilio webhook request.", http.StatusBadRequest)
		return
	}
	form := r.PostForm
	if !n.signed(r, form) {
		http.Error(w, "Invalid Twilio signature.", http.StatusForbidden)
		return
	}
	// An empty TwiML response instructs Twilio not to send an automatic reply.
	w.Header().Set("Content-Type", "text/xml")
	io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Response></Response>`)
	from := form.Get("From")
	if from == "" || from == n.from {
		return
	}
	out := gateway.Message{ID: form.Get("MessageSid"), Chat: gateway.Chat{ID: from, Kind: gateway.Direct},
		From: gateway.Person{ID: from, Name: from}, Text: strings.TrimSpace(form.Get("Body")), Mentioned: true}
	count, _ := strconv.Atoi(form.Get("NumMedia"))
	for i := range count {
		address, kind := form.Get("MediaUrl"+strconv.Itoa(i)), form.Get("MediaContentType"+strconv.Itoa(i))
		if address == "" {
			continue
		}
		file := gateway.File{Kind: gateway.Document, ID: address, MIME: kind}
		switch family, _, _ := strings.Cut(kind, "/"); family {
		case "image":
			file.Kind = gateway.Image
		case "audio":
			file.Kind = gateway.Audio
		case "video":
			file.Kind = gateway.Video
		}
		out.Files = append(out.Files, file)
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	n.link.Receive(out)
}

// Fetch downloads an incoming Twilio media attachment using Basic Auth.
func (n *number) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, file.ID, nil)
	if err != nil {
		return nil, err
	}
	request.SetBasicAuth(n.sid, n.token)
	response, err := n.client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode/100 != 2 {
		response.Body.Close()
		return nil, &refusal{Status: response.StatusCode, Message: "failed to download media"}
	}
	return response.Body, nil
}

// Send transmits an SMS/MMS message through Twilio. Local files without a public URL are rejected permanently because Twilio fetches media by URL.
func (n *number) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	form := url.Values{"From": {n.from}, "To": {place.ID}}
	if out.Text != "" {
		form.Set("Body", out.Text)
	}
	for _, file := range out.Files {
		if file.URL == "" {
			return gateway.Sent{}, gateway.Refuse(fmt.Errorf("SMS attachments require a public URL; %s cannot be sent.",
				strs.Filled(file.Name, "the file")))
		}
		form.Add("MediaUrl", file.URL)
	}
	var sent struct {
		SID string `json:"sid"`
	}
	if err := n.call(ctx, http.MethodPost, "/2010-04-01/Accounts/"+url.PathEscape(n.sid)+"/Messages.json", form, &sent); err != nil {
		return gateway.Sent{}, err
	}
	return gateway.Sent{IDs: []string{sent.SID}}, nil
}
