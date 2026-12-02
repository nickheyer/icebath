package api

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/server"
)

// Most seconds a request waits for a message to end, in one request
const mostWait = 60

// Programs and other icebaths reach the bots over the HTTP API: they read the bots of this icebath, send one a message, under an id they
// give that makes a message sent twice one, read how a message stands, waiting a while for it to end, stop one, settle an id they could
// not tell they sent as never sent, list the messages, and run any words of /bots. A message whose sender names a bot of another icebath
// is taken from that icebath, the peer it is named as by the profile of the key
func Register(registry *api.Registry, verbs *server.Verbs) {
	registry.Register(served{verbs: verbs})
}

// The verbs of the bots as what answers their routes
type served struct {
	verbs *server.Verbs
}

func (s served) Routes() []api.Route {
	return []api.Route{
		{Name: "bots_list", Method: http.MethodGet, Path: "/api/bots", Handle: s.answer(s.rolling)},
		{Name: "bots_messages", Method: http.MethodGet, Path: "/api/bots/messages", Handle: s.answer(s.listing)},
		{Name: "bots_message", Method: http.MethodGet, Path: "/api/bots/messages/{id}", Handle: s.answer(s.reading)},
		{Name: "bots_stop", Method: http.MethodPost, Path: "/api/bots/messages/{id}/stop", Handle: s.answer(s.stopping)},
		{Name: "bots_send", Method: http.MethodPost, Path: "/api/bots/{bot}/messages", Handle: s.answer(s.sending)},
		{Name: "bots_settle", Method: http.MethodPost, Path: "/api/bots/{bot}/messages/{id}/settle", Handle: s.answer(s.settling)},
		{Name: "bots_command", Method: http.MethodPost, Path: "/api/bots/command", Handle: s.answer(s.commanding)},
	}
}

// Status each kind of refusal of the bots is answered with
var statuses = map[string]int{relay.CodeNoBot: http.StatusNotFound, relay.CodeNotFound: http.StatusNotFound,
	relay.CodeTaken: http.StatusConflict, relay.CodeInvalid: http.StatusBadRequest, relay.CodeRefused: http.StatusConflict,
	relay.CodeClosed: http.StatusServiceUnavailable, relay.CodeBusy: http.StatusServiceUnavailable}

// Runs a handler of the routes of the bots as the profile the request names, and answers what it was refused for in plain words and with
// the word of its kind, as programs and other icebaths read them; anything else it failed for is answered as every route of the API
// answers it
func (s served) answer(handle func(w http.ResponseWriter, r *http.Request, from server.From) error) api.Handler {
	return func(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
		err := handle(w, r, server.From{Profile: cfg.Profile(), Scoped: true})
		if code := server.Code(err); code != "" {
			api.Write(w, statuses[code], map[string]any{"error": map[string]any{"message": err.Error(), "code": code}})
			return nil
		}
		return err
	}
}

// A refusal of what the request asked, in words a program reads
func invalid(format string, args ...any) error {
	return &server.Refusal{Code: relay.CodeInvalid, Message: fmt.Sprintf(format, args...)}
}

// Seconds the query gives under the name as a wait, none when it gives none, a minute at most
func seconds(query url.Values, name string) (time.Duration, error) {
	text := strings.TrimSpace(query.Get(name))
	if text == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(text)
	if err != nil || n < 0 {
		return 0, invalid("The %s of the request is no whole number of seconds. Send it as one, such as %s=30.", name, name)
	}
	return time.Duration(min(n, mostWait)) * time.Second, nil
}

// Tells the bots of this icebath and the id of this icebath among the bots of others
func (s served) rolling(w http.ResponseWriter, r *http.Request, from server.From) error {
	roll, err := s.verbs.Roll(r.Context(), from)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, roll)
	return nil
}

// Lists the messages of the profile, newest first, or those to and from the bot the query names: as many as its limit names, of the
// statuses it names
func (s served) listing(w http.ResponseWriter, r *http.Request, from server.From) error {
	query := r.URL.Query()
	limit := 0
	if text := strings.TrimSpace(query.Get("limit")); text != "" {
		n, err := strconv.Atoi(text)
		if err != nil || n < 0 {
			return invalid("The limit of the request is no whole number. Send it as one, such as limit=50.")
		}
		limit = n
	}
	var before time.Time
	if text := strings.TrimSpace(query.Get("before")); text != "" {
		at, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return invalid("The before of the request is no time in seconds since 1970. Send the created_at of the last message read.")
		}
		before = time.UnixMilli(int64(at * 1000))
	}
	var wanted []string
	for _, status := range query["status"] {
		for _, one := range strings.Split(status, ",") {
			if one = strings.TrimSpace(one); one != "" {
				wanted = append(wanted, one)
			}
		}
	}
	found, err := s.verbs.Messages(r.Context(), from, strings.TrimSpace(query.Get("bot")), wanted, limit, before)
	if err != nil {
		return err
	}
	receipts := make([]mail.Receipt, len(found))
	for i, d := range found {
		receipts[i] = d.Receipt()
	}
	api.Write(w, http.StatusOK, map[string]any{"messages": receipts})
	return nil
}

// Tells how the message of the id stands, once it ended or the wait the query names passed
func (s served) reading(w http.ResponseWriter, r *http.Request, from server.From) error {
	wait, err := seconds(r.URL.Query(), "wait")
	if err != nil {
		return err
	}
	found, err := s.verbs.Message(r.Context(), from, r.PathValue("id"), wait)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, found.Receipt())
	return nil
}

// Stops the message of the id, saying why when the request does
func (s served) stopping(w http.ResponseWriter, r *http.Request, from server.From) error {
	var body struct {
		Why string `json:"why"`
	}
	if r.ContentLength != 0 {
		if err := api.Decode(w, r, &body); err != nil {
			return err
		}
	}
	stopped, err := s.verbs.Stop(r.Context(), from, r.PathValue("id"), strings.TrimSpace(body.Why))
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, stopped.Receipt())
	return nil
}

// Sends the bot the message: as the bot of another icebath that names itself in from, or as the person of the profile of the key; under
// the id the request gives, one made when it gives none, waiting for its end as long as it asks, a minute at most. Answered with how the
// message stands, 201 when it is new and 200 when the id was sent before
func (s served) sending(w http.ResponseWriter, r *http.Request, from server.From) error {
	var body mail.Letter
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	body.Wait = min(max(body.Wait, 0), mostWait)
	var d mail.Delivery
	var replayed bool
	var err error
	if strings.TrimSpace(body.From.Handle) != "" {
		d, replayed, err = s.verbs.Receive(r.Context(), from, r.PathValue("bot"), body)
	} else {
		d, replayed, err = s.verbs.Send(r.Context(), from, r.PathValue("bot"), body.Text, strings.TrimSpace(body.ID),
			time.Duration(body.Wait)*time.Second)
	}
	if err != nil {
		return err
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	api.Write(w, status, d.Receipt())
	return nil
}

// Settles the id of a message the bot of another icebath could not tell it sent as never sent, so the same id sent later is refused;
// answered with how the message of the id stands when it was taken after all
func (s served) settling(w http.ResponseWriter, r *http.Request, from server.From) error {
	var body mail.Letter
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	if body.ID != r.PathValue("id") {
		return invalid("The id in the body of the request is not the one of its address.")
	}
	d, err := s.verbs.Unsent(r.Context(), from, r.PathValue("bot"), body)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, d.Receipt())
	return nil
}

// Runs the words of /bots the request carries as the profile of the key, answered with what they said, or with why they did not run
func (s served) commanding(w http.ResponseWriter, r *http.Request, from server.From) error {
	var body struct {
		Words string `json:"words"`
	}
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	said, ok, err := s.verbs.Run(r.Context(), server.From{Profile: from.Profile}, body.Words)
	if err != nil {
		said, ok = err.Error(), false
	}
	api.Write(w, http.StatusOK, map[string]any{"ok": ok, "output": said})
	return nil
}
