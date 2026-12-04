package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
)

// Programs and other icebaths reach the calls of a profile over the HTTP API: they have the bot join a call here, read how it stands and
// what was said, have it speak and leave, and list the calls kept. Another icebath that asked for a call fetches its summary here
func Register(registry *api.Registry, calls *meet.Meet) {
	registry.Register(served{calls: calls})
}

type served struct {
	calls *meet.Meet
}

func (s served) Routes() []api.Route {
	return []api.Route{
		{Name: meet.JoinRoute, Method: http.MethodPost, Path: "/api/meet/join", Handle: s.joining},
		{Name: "meet_status", Method: http.MethodGet, Path: "/api/meet", Handle: s.standing},
		{Name: "meet_calls", Method: http.MethodGet, Path: "/api/meet/calls", Handle: s.listing},
		{Name: "meet_call", Method: http.MethodGet, Path: "/api/meet/calls/{id}", Handle: s.reading},
		{Name: "meet_transcript", Method: http.MethodGet, Path: "/api/meet/transcript", Handle: s.transcribing},
		{Name: "meet_say", Method: http.MethodPost, Path: "/api/meet/say", Handle: s.saying},
		{Name: "meet_leave", Method: http.MethodPost, Path: "/api/meet/leave", Handle: s.leaving},
	}
}

// Answers a refusal in words a program reads, with the code of its kind: a call that is not there as not found
func refuse(w http.ResponseWriter, status int, code string, err error) error {
	if _, missing := errors.AsType[*meet.Missing](err); missing {
		status, code = http.StatusNotFound, meet.CodeNoCall
	}
	api.Write(w, status, map[string]any{"error": map[string]any{"message": err.Error(), "code": code}})
	return nil
}

// Has the bot join the call the request names, its summary kept here for the icebath that asked
func (s served) joining(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var asked meet.Asked
	if err := api.Decode(w, r, &asked); err != nil {
		return err
	}
	joining := meet.Invite{URL: asked.URL, Mode: asked.Mode, Name: asked.Name, Headed: asked.Headed, Summary: asked.Summary, Kept: true}
	switch {
	case asked.Seconds < 0:
		joining.Duration = -1
	case asked.Seconds > 0:
		joining.Duration = time.Duration(asked.Seconds) * time.Second
	}
	told, err := s.calls.JoinAt(r.Context(), cfg, "", joining)
	if err != nil {
		return refuse(w, http.StatusBadRequest, "invalid", err)
	}
	api.Write(w, http.StatusCreated, meet.Answer{Status: told.Status, Said: told.Said})
	return nil
}

// Tells how the profile's call stands, its current one else its last
func (s served) standing(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	told, err := s.calls.StatusAt(r.Context(), cfg, "")
	if err != nil {
		return refuse(w, http.StatusBadRequest, "invalid", err)
	}
	api.Write(w, http.StatusOK, meet.Answer{Status: told.Status, Said: told.Said})
	return nil
}

// Lists the calls the profile keeps, newest first
func (s served) listing(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	calls := s.calls.Calls(cfg)
	if calls == nil {
		calls = []meet.Status{}
	}
	api.Write(w, http.StatusOK, meet.Answer{Calls: calls})
	return nil
}

// Tells how the call of the id stands, with its summary once it was made
func (s served) reading(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	id := r.PathValue("id")
	for _, st := range s.calls.Calls(cfg) {
		if st.ID == id {
			api.Write(w, http.StatusOK, meet.Answer{Status: st, Summary: meet.Summary(cfg, id)})
			return nil
		}
	}
	return refuse(w, http.StatusNotFound, meet.CodeNoCall, errors.New("There is no call "+id+"."))
}

// Tells what was said in the call the query names, the current or last one when it names none, its last lines alone when it asks
func (s served) transcribing(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	query := r.URL.Query()
	last := 0
	if text := strings.TrimSpace(query.Get("last")); text != "" {
		n, err := strconv.Atoi(text)
		if err != nil || n < 0 {
			return refuse(w, http.StatusBadRequest, "invalid", errors.New("The request's last value is not a whole number. Send one, such as last=20."))
		}
		last = n
	}
	out, _, err := s.calls.TranscriptAt(r.Context(), cfg, "", strings.TrimSpace(query.Get("id")), last)
	if err != nil {
		return refuse(w, http.StatusInternalServerError, "failed", err)
	}
	api.Write(w, http.StatusOK, out)
	return nil
}

// Has the bot say the text of the request in the profile's call
func (s served) saying(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var body struct {
		Text string `json:"text"`
	}
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	said, err := s.calls.SayAt(r.Context(), cfg, "", body.Text)
	if err != nil {
		return refuse(w, http.StatusConflict, "refused", err)
	}
	api.Write(w, http.StatusOK, meet.Answer{Said: said})
	return nil
}

// Has the bot leave the profile's call
func (s served) leaving(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	if r.ContentLength > 0 {
		var ignored map[string]any
		if err := api.Decode(w, r, &ignored); err != nil {
			return err
		}
	}
	told, err := s.calls.LeaveAt(r.Context(), cfg, "")
	if err != nil {
		return refuse(w, http.StatusConflict, "refused", err)
	}
	api.Write(w, http.StatusOK, meet.Answer{Status: told.Status, Said: told.Said})
	return nil
}
