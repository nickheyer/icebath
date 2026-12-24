package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
)

// Register mounts HTTP endpoints for joining, inspecting, transcribing, speaking in, and leaving Google Meet calls.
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

// refuse writes a structured JSON error response, mapping meet.Missing errors to 404.
func refuse(w http.ResponseWriter, status int, code string, err error) error {
	if _, missing := errors.AsType[*meet.Missing](err); missing {
		status, code = http.StatusNotFound, meet.CodeNoCall
	}
	api.Refuse(w, status, code, err.Error())
	return nil
}

// joining starts a bot join for the requested call and retains the summary for remote callers.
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

// standing returns status for the profile's current or most recent call.
func (s served) standing(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	told, err := s.calls.StatusAt(r.Context(), cfg, "")
	if err != nil {
		return refuse(w, http.StatusBadRequest, "invalid", err)
	}
	api.Write(w, http.StatusOK, meet.Answer{Status: told.Status, Said: told.Said})
	return nil
}

// listing returns stored calls for the profile, newest first.
func (s served) listing(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	calls := s.calls.Calls(cfg)
	if calls == nil {
		calls = []meet.Status{}
	}
	// The answer is the list of calls, also when it is empty, without the zero call status that meet.Answer would write. meet.Answer
	// also leaves out an empty list.
	api.Write(w, http.StatusOK, map[string]any{"calls": calls})
	return nil
}

// reading returns status and summary for the call matching id.
func (s served) reading(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	id := r.PathValue("id")
	for _, st := range s.calls.Calls(cfg) {
		if st.ID == id {
			api.Write(w, http.StatusOK, meet.Answer{Status: st, Summary: meet.Summary(cfg, id)})
			return nil
		}
	}
	return refuse(w, http.StatusNotFound, meet.CodeNoCall, errors.New("Call "+id+" not found."))
}

// transcribing returns transcript lines for the requested call (or current/latest call), optionally limited by last=N.
func (s served) transcribing(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	query := r.URL.Query()
	last := 0
	if text := strings.TrimSpace(query.Get("last")); text != "" {
		n, err := strconv.Atoi(text)
		if err != nil || n < 0 {
			return refuse(w, http.StatusBadRequest, "invalid", errors.New("Invalid 'last' parameter: expected a non-negative integer such as last=20."))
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

// saying plays spoken audio for text in the profile's active call.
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
	// The answer is the sentence SayAt returns, without the zero call status that meet.Answer would write.
	api.Write(w, http.StatusOK, map[string]any{"said": said})
	return nil
}

// leaving instructs the bot to leave the profile's active call.
func (s served) leaving(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var ignored map[string]any
	if err := api.Optional(w, r, &ignored); err != nil {
		return err
	}
	told, err := s.calls.LeaveAt(r.Context(), cfg, "")
	if err != nil {
		return refuse(w, http.StatusConflict, "refused", err)
	}
	api.Write(w, http.StatusOK, meet.Answer{Status: told.Status, Said: told.Said})
	return nil
}
