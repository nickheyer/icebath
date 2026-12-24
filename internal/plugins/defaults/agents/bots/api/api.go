package api

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/server"
)

// Maximum wait duration in seconds for a single message request.
const mostWait = 60

// Register exposes the HTTP API routes for listing bots, sending or stopping messages, settling unconfirmed sends, and running /bots commands.
func Register(registry *api.Registry, verbs *server.Verbs) {
	registry.Register(served{verbs: verbs})
}

// served adapts server.Verbs to HTTP route handlers.
type served struct {
	verbs *server.Verbs
}

func (s served) Routes() []api.Route {
	return []api.Route{
		{Name: "bots_list", Method: http.MethodGet, Path: "/api/bots", Handle: s.answer(s.rolling)},
		{Name: "bots_messages", Method: http.MethodGet, Path: "/api/bots/messages", Handle: s.answer(s.listing)},
		{Name: "bots_deliveries", Method: http.MethodGet, Path: "/api/bots/deliveries", Handle: s.answer(s.delivering)},
		{Name: "bots_message", Method: http.MethodGet, Path: "/api/bots/messages/{id}", Handle: s.answer(s.reading)},
		{Name: "bots_stop", Method: http.MethodPost, Path: "/api/bots/messages/{id}/stop", Handle: s.answer(s.stopping)},
		{Name: "bots_send", Method: http.MethodPost, Path: "/api/bots/{bot}/messages", Handle: s.answer(s.sending)},
		{Name: "bots_settle", Method: http.MethodPost, Path: "/api/bots/{bot}/messages/{id}/settle", Handle: s.answer(s.settling)},
		{Name: "bots_command", Method: http.MethodPost, Path: "/api/bots/command", Handle: s.answer(s.commanding)},
	}
}

// refusalStatus returns the HTTP status code for a relay refusal code, and 500 for a code it does not know.
func refusalStatus(code string) int {
	switch code {
	case relay.CodeNoBot, relay.CodeNotFound:
		return http.StatusNotFound
	case relay.CodeTaken, relay.CodeRefused:
		return http.StatusConflict
	case relay.CodeInvalid:
		return http.StatusBadRequest
	case relay.CodeClosed, relay.CodeBusy:
		return http.StatusServiceUnavailable
	case relay.CodeDenied:
		return http.StatusForbidden
	}
	return http.StatusInternalServerError
}

// answer wraps a handler with profile scoping and JSON formatting for relay refusals.
func (s served) answer(handle func(w http.ResponseWriter, r *http.Request, from server.From) error) api.Handler {
	return func(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
		err := handle(w, r, server.From{Profile: cfg.Profile(), Scoped: true})
		if code := server.Code(err); code != "" {
			api.Refuse(w, refusalStatus(code), code, err.Error())
			return nil
		}
		return err
	}
}

// invalid returns a CodeInvalid refusal with a formatted message.
func invalid(format string, args ...any) error {
	return &server.Refusal{Code: relay.CodeInvalid, Message: fmt.Sprintf(format, args...)}
}

// seconds parses a non-negative integer wait parameter in seconds, capped at mostWait.
func seconds(query url.Values, name string) (time.Duration, error) {
	text := strings.TrimSpace(query.Get(name))
	if text == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(text)
	if err != nil || n < 0 {
		return 0, invalid("Invalid %s value: expected a non-negative integer in seconds (for example, %s=30).", name, name)
	}
	return time.Duration(min(n, mostWait)) * time.Second, nil
}

// rolling returns the bot roster for the profile.
func (s served) rolling(w http.ResponseWriter, r *http.Request, from server.From) error {
	roll, err := s.verbs.Roll(r.Context(), from)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, roll)
	return nil
}

// listing returns filtered bot messages ordered newest first.
func (s served) listing(w http.ResponseWriter, r *http.Request, from server.From) error {
	query := r.URL.Query()
	limit := 0
	if text := strings.TrimSpace(query.Get("limit")); text != "" {
		n, err := strconv.Atoi(text)
		if err != nil || n < 0 {
			return invalid("Invalid limit value: expected a non-negative integer (for example, limit=50).")
		}
		limit = n
	}
	var before time.Time
	if text := strings.TrimSpace(query.Get("before")); text != "" {
		at, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return invalid("Invalid before value: expected a Unix timestamp in seconds (use created_at from the last message).")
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
	states := s.verbs.States(r.Context(), found...)
	receipts := make([]mail.Receipt, len(found))
	for i, d := range found {
		receipts[i] = d.Receipt()
		receipts[i].State, receipts[i].ReasonWords = states[d.ID], server.ReasonWords(r.Context(), d.Reason)
	}
	api.Write(w, http.StatusOK, map[string]any{"messages": receipts})
	return nil
}

// delivering returns the unsettled messages a bot sent to its local teammates and what each teammate is doing with them.
func (s served) delivering(w http.ResponseWriter, r *http.Request, from server.From) error {
	bot, rows, err := s.verbs.Deliveries(r.Context(), from, strings.TrimSpace(r.URL.Query().Get("bot")))
	if err != nil {
		return err
	}
	type row struct {
		ID           string  `json:"delivery_id"`
		Target       string  `json:"target"`
		TargetHandle string  `json:"target_handle"`
		State        string  `json:"state"`
		Since        float64 `json:"since"`
		Preview      string  `json:"preview"`
		WaitingOn    string  `json:"waiting_on,omitempty"`
		Reason       string  `json:"reason,omitempty"`
		ReasonWords  string  `json:"reason_words,omitempty"`
		Error        string  `json:"error,omitempty"`
	}
	out := make([]row, len(rows))
	for i, waiting := range rows {
		d := waiting.Delivery
		out[i] = row{ID: d.ID, Target: d.Target, TargetHandle: mail.HandleOf(d.Target), State: waiting.State,
			Since: float64(d.Updated.UnixMilli()) / 1000, Preview: waiting.Preview, WaitingOn: waiting.WaitingOn, Reason: waiting.Reason,
			ReasonWords: server.ReasonWords(r.Context(), waiting.Reason), Error: waiting.Error}
	}
	api.Write(w, http.StatusOK, map[string]any{"sender": bot.Profile, "deliveries": out})
	return nil
}

// reading returns a message status, optionally waiting up to the requested duration for completion.
func (s served) reading(w http.ResponseWriter, r *http.Request, from server.From) error {
	wait, err := seconds(r.URL.Query(), "wait")
	if err != nil {
		return err
	}
	// A client waiting for the message to end counts as attached, as the API counts its own delivery waits.
	if wait > 0 {
		defer api.Attend(r)()
	}
	found, err := s.verbs.Message(r.Context(), from, r.PathValue("id"), wait)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, s.verbs.Receipt(r.Context(), found))
	return nil
}

// stopping cancels an active or queued message.
func (s served) stopping(w http.ResponseWriter, r *http.Request, from server.From) error {
	var body struct {
		Why string `json:"why"`
	}
	if err := api.Optional(w, r, &body); err != nil {
		return err
	}
	stopped, err := s.verbs.Stop(r.Context(), from, r.PathValue("id"), strings.TrimSpace(body.Why))
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, s.verbs.Receipt(r.Context(), stopped))
	return nil
}

// sending delivers a message to a bot from a peer or local profile, returning 201 for new deliveries and 200 for idempotent replays.
func (s served) sending(w http.ResponseWriter, r *http.Request, from server.From) error {
	var body mail.Letter
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	body.Wait = min(max(body.Wait, 0), mostWait)
	// A sender waiting for the message to end counts as attached, as the API counts its own delivery waits.
	if body.Wait > 0 {
		defer api.Attend(r)()
	}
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
	api.Write(w, status, s.verbs.Receipt(r.Context(), d))
	return nil
}

// settling marks an unconfirmed message ID as not sent so future retries with that ID are rejected.
func (s served) settling(w http.ResponseWriter, r *http.Request, from server.From) error {
	var body mail.Letter
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	if body.ID != r.PathValue("id") {
		return invalid("The ID in the request body does not match the ID in the URL.")
	}
	d, err := s.verbs.Unsent(r.Context(), from, r.PathValue("bot"), body)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, s.verbs.Receipt(r.Context(), d))
	return nil
}

// commanding executes a /bots command string for the request profile.
func (s served) commanding(w http.ResponseWriter, r *http.Request, from server.From) error {
	var body struct {
		Words string `json:"words"`
	}
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	said, ok, err := s.verbs.Run(r.Context(), from, body.Words)
	if err != nil {
		said, ok = err.Error(), false
	}
	api.Write(w, http.StatusOK, map[string]any{"ok": ok, "output": said})
	return nil
}
