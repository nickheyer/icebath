package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/seats"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// What other icebaths reach the rooms of this one at: the seats its profiles take in their rooms, under the grants this icebath gives,
// and the syncs of the rooms they share with it
type reached struct {
	seats *seats.Seats
	verbs *server.Verbs
}

func (m reached) Routes() []api.Route {
	return []api.Route{
		{Name: "room_members_invitation", Method: http.MethodPost, Path: "/v1/room-members/invitations", Handle: m.keyed(m.inviting)},
		{Name: "room_members_capabilities", Method: http.MethodGet, Path: "/v1/room-members/capabilities", Handle: m.granted(m.offering),
			Open: true},
		{Name: "room_members_refresh", Method: http.MethodPost, Path: "/v1/room-members/grants/refresh", Handle: m.granted(m.renewing),
			Open: true},
		{Name: "room_members_revoke", Method: http.MethodPost, Path: "/v1/room-members/grants/revoke", Handle: m.granted(m.revoking),
			Open: true},
		{Name: "room_members_file", Method: http.MethodPost, Path: "/v1/room-members/files", Handle: m.granted(m.offered), Open: true},
		{Name: "room_members_file_chunk", Method: http.MethodPut, Path: "/v1/room-members/files/{file_id}", Handle: m.granted(m.chunked),
			Open: true},
		{Name: "room_members_file_read", Method: http.MethodGet, Path: "/v1/room-members/files/{file_id}", Handle: m.granted(m.reading),
			Open: true},
		{Name: "room_members_runs", Method: http.MethodPost, Path: "/v1/room-members/runs", Handle: m.granted(m.dispatching), Open: true},
		{Name: "room_members_run", Method: http.MethodGet, Path: "/v1/room-members/runs/{run_id}", Handle: m.granted(m.standing), Open: true},
		{Name: "room_members_try", Method: http.MethodGet, Path: "/v1/room-members/tries/{task_id}/{generation}", Handle: m.granted(m.trying),
			Open: true},
		{Name: "room_members_stop", Method: http.MethodPost, Path: "/v1/room-members/runs/{run_id}/stop", Handle: m.granted(m.stopping),
			Open: true},
		{Name: "room_members_approval", Method: http.MethodPost, Path: "/v1/room-members/runs/{run_id}/approval", Handle: m.granted(m.approving),
			Open: true},
		{Name: "rooms_sync", Method: http.MethodPost, Path: "/v1/rooms/sync", Handle: m.keyed(m.syncing)},
	}
}

// A refusal of a request of another icebath, with the code it reads it by
type coded struct {
	status        int
	code, message string
}

func (c *coded) Error() string { return c.message }

// A failure the API answers as it answers every route, such as a body that does not read
type passed struct{ error }

// The status and the code a failure of a request of another icebath is answered with, by what it is
func classified(err error) *coded {
	if already, ok := errors.AsType[*coded](err); ok {
		return already
	}
	if errors.Is(err, runner.ErrBusy) || errors.Is(err, runner.ErrStopping) {
		return &coded{status: http.StatusServiceUnavailable, code: "busy", message: err.Error()}
	}
	if refused, ok := errors.AsType[*seats.Refused](err); ok {
		status := http.StatusForbidden
		if refused.Code == link.CodeGrant {
			status = http.StatusUnauthorized
		}
		return &coded{status: status, code: refused.Code, message: refused.Error()}
	}
	switch {
	case errors.Is(err, room.ErrReauthorize):
		return &coded{status: http.StatusForbidden, code: link.CodeReauthorize, message: err.Error()}
	case errors.Is(err, room.ErrGrant):
		return &coded{status: http.StatusUnauthorized, code: link.CodeGrant, message: err.Error()}
	case errors.Is(err, room.ErrChanged):
		return &coded{status: http.StatusConflict, code: link.CodeOffset, message: err.Error()}
	case errors.Is(err, room.ErrQuota), errors.Is(err, room.ErrFull):
		return &coded{status: http.StatusInsufficientStorage, code: "attachment_quota", message: err.Error()}
	case errors.Is(err, room.ErrDamaged):
		return &coded{status: http.StatusUnprocessableEntity, code: "attachment_digest_mismatch", message: err.Error()}
	case errors.Is(err, room.ErrNoFile):
		return &coded{status: http.StatusNotFound, code: "attachment_not_found", message: err.Error()}
	case errors.Is(err, room.ErrFile):
		return &coded{status: http.StatusBadRequest, code: "invalid_attachment", message: err.Error()}
	case errors.Is(err, room.ErrNoTask), errors.Is(err, room.ErrNoAsk):
		return &coded{status: http.StatusNotFound, code: "not_found", message: err.Error()}
	case errors.Is(err, room.ErrTaskTaken):
		return &coded{status: http.StatusConflict, code: "idempotency_key_conflict", message: err.Error()}
	case errors.Is(err, room.ErrInvalid), errors.Is(err, room.ErrRoomTaken), errors.Is(err, room.ErrRegression):
		return &coded{status: http.StatusBadRequest, code: "invalid_room_request", message: err.Error()}
	case errors.Is(err, room.ErrNoShare), errors.Is(err, room.ErrNoRoom):
		return &coded{status: http.StatusNotFound, code: "not_found", message: err.Error()}
	case errors.Is(err, room.ErrGap), errors.Is(err, room.ErrReplica), errors.Is(err, room.ErrAuthority):
		return &coded{status: http.StatusConflict, code: "replica_conflict", message: err.Error()}
	case errors.Is(err, room.ErrClosed), errors.Is(err, room.ErrBusy):
		return &coded{status: http.StatusServiceUnavailable, code: "busy", message: err.Error()}
	}
	return nil
}

// Answers a failure of a request of another icebath with its status, its code and its words, as the client of the seats reads them;
// anything else as every route of the API answers it
func told(w http.ResponseWriter, err error) error {
	if through, ok := errors.AsType[*passed](err); ok {
		return through.error
	}
	refused := classified(err)
	if refused == nil {
		return err
	}
	api.Write(w, refused.status, map[string]any{"error": map[string]any{"message": refused.message, "code": refused.code}})
	return nil
}

// A handler of a route the key of the profile guards, as every route of the API is
func (m reached) keyed(handle func(w http.ResponseWriter, r *http.Request, cfg *config.Config) error) api.Handler {
	return func(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
		if err := handle(w, r, cfg); err != nil {
			return told(w, err)
		}
		return nil
	}
}

// A handler of a route a grant of a seat guards rather than the key of the profile: the grant the request carries under the IcebathRoom
// scheme, refused when it carries none
func (m reached) granted(handle func(w http.ResponseWriter, r *http.Request, cfg *config.Config, grant string) error) api.Handler {
	return func(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
		scheme, grant, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, link.Scheme) || strings.TrimSpace(grant) == "" {
			return told(w, &seats.Refused{Code: link.CodeGrant, Err: errors.New("The request carries no grant of a seat.")})
		}
		if err := handle(w, r, cfg, strings.TrimSpace(grant)); err != nil {
			return told(w, err)
		}
		return nil
	}
}

// Seats the profile in the room of another icebath that asks, with the key of the profile
func (m reached) inviting(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var invitation link.Invitation
	if err := api.Decode(w, r, &invitation); err != nil {
		return &passed{err}
	}
	invited, err := m.seats.Invite(r.Context(), cfg, seats.Invitation{Room: invitation.Room, Home: invitation.Home,
		Authority: invitation.Authority, Epoch: invitation.Epoch, Member: invitation.Member})
	if err != nil {
		return err
	}
	api.Write(w, http.StatusCreated, invited)
	return nil
}

// What this icebath offers of the profile, for a grant that checks out
func (m reached) offering(w http.ResponseWriter, r *http.Request, cfg *config.Config, grant string) error {
	claims, catalog, err := m.seats.Capabilities(r.Context(), cfg, grant)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, map[string]any{"room": claims.Room, "member": claims.Member, "epoch": claims.Epoch, "profile": claims.Profile,
		"catalog": catalog})
	return nil
}

// A renewed grant of the seat
func (m reached) renewing(w http.ResponseWriter, r *http.Request, cfg *config.Config, grant string) error {
	renewed, err := m.seats.Refresh(r.Context(), cfg, grant)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, renewed)
	return nil
}

// Revokes the seat of the grant
func (m reached) revoking(w http.ResponseWriter, r *http.Request, cfg *config.Config, grant string) error {
	if err := m.seats.Revoke(r.Context(), cfg, grant); err != nil {
		return err
	}
	api.Write(w, http.StatusOK, map[string]any{"revoked": true})
	return nil
}

// Opens or takes up again a file of a reply the room hands the seat
func (m reached) offered(w http.ResponseWriter, r *http.Request, cfg *config.Config, grant string) error {
	var file link.Handed
	if err := api.Decode(w, r, &file); err != nil {
		return &passed{err}
	}
	held, err := m.seats.Offer(r.Context(), cfg, grant, file)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, held)
	return nil
}

// Takes one chunk of a file at the offset given
func (m reached) chunked(w http.ResponseWriter, r *http.Request, cfg *config.Config, grant string) error {
	var piece struct {
		Offset int64  `json:"offset"`
		Data   string `json:"data"`
	}
	if err := api.Decode(w, r, &piece); err != nil {
		return &passed{err}
	}
	data, err := base64.StdEncoding.DecodeString(piece.Data)
	if err != nil {
		return &coded{status: http.StatusBadRequest, code: "invalid_attachment", message: "The chunk is not base64."}
	}
	held, err := m.seats.Chunk(r.Context(), cfg, grant, r.PathValue("file_id"), piece.Offset, data)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, held)
	return nil
}

// One chunk of a file a reply shared, from the offset the query names
func (m reached) reading(w http.ResponseWriter, r *http.Request, cfg *config.Config, grant string) error {
	offset, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("offset")), 10, 64)
	if err != nil && r.URL.Query().Get("offset") != "" {
		return &coded{status: http.StatusBadRequest, code: "invalid_attachment", message: "The offset is no whole number."}
	}
	data, err := m.seats.Read(r.Context(), cfg, grant, r.PathValue("file_id"), offset)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, map[string]any{"offset": offset, "data": base64.StdEncoding.EncodeToString(data)})
	return nil
}

// Starts the reply the dispatch asks for, under its Idempotency-Key
func (m reached) dispatching(w http.ResponseWriter, r *http.Request, cfg *config.Config, grant string) error {
	var dispatch link.Dispatch
	if err := api.Decode(w, r, &dispatch); err != nil {
		return &passed{err}
	}
	run, replayed, err := m.seats.Dispatch(r.Context(), cfg, grant, strings.TrimSpace(r.Header.Get("Idempotency-Key")), dispatch)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusAccepted, link.Admitted{Run: run.Run, Replayed: replayed})
	return nil
}

// How a run of a reply stands, as the client of the seats reads it
func standing(run room.GuestRun) link.Standing {
	out := link.Standing{Run: run.Run, Status: run.Status, Output: run.Output, Error: run.Error, Approvals: run.Approvals, Cause: run.Cause,
		Halt: run.Halt, Files: []link.Shared{}}
	for _, file := range run.Files {
		out.Files = append(out.Files, link.Shared{ID: file.ID, Name: file.Name, Kind: file.Kind, Mime: file.Mime, Size: file.Size,
			SHA256: file.SHA256})
	}
	if out.Approvals == nil {
		out.Approvals = []room.GuestAsk{}
	}
	return out
}

// How the run of the path stands
func (m reached) standing(w http.ResponseWriter, r *http.Request, cfg *config.Config, grant string) error {
	run, err := m.seats.Status(r.Context(), cfg, grant, r.PathValue("run_id"))
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, standing(run))
	return nil
}

// The run of the try of the task the path names
func (m reached) trying(w http.ResponseWriter, r *http.Request, cfg *config.Config, grant string) error {
	generation, err := strconv.ParseInt(r.PathValue("generation"), 10, 64)
	if err != nil {
		return &coded{status: http.StatusBadRequest, code: "invalid_room_request", message: "The try is no whole number."}
	}
	run, err := m.seats.Try(r.Context(), cfg, grant, r.PathValue("task_id"), generation)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, standing(run))
	return nil
}

// Stops the run of the path
func (m reached) stopping(w http.ResponseWriter, r *http.Request, cfg *config.Config, grant string) error {
	var asked struct {
		Reason string `json:"reason"`
	}
	if err := api.Decode(w, r, &asked); err != nil {
		return &passed{err}
	}
	run, err := m.seats.Stop(r.Context(), cfg, grant, r.PathValue("run_id"), asked.Reason)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, standing(run))
	return nil
}

// Answers an approval the run of the path waits on
func (m reached) approving(w http.ResponseWriter, r *http.Request, cfg *config.Config, grant string) error {
	var answer struct {
		Request string `json:"request"`
		Choice  string `json:"choice"`
	}
	if err := api.Decode(w, r, &answer); err != nil {
		return &passed{err}
	}
	if err := m.seats.Approve(r.Context(), cfg, grant, r.PathValue("run_id"), answer.Request, answer.Choice); err != nil {
		return err
	}
	api.Write(w, http.StatusOK, map[string]any{"answered": true})
	return nil
}

// Takes one sync of a home that shares rooms with the profile
func (m reached) syncing(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var raw json.RawMessage
	if err := api.Decode(w, r, &raw); err != nil {
		return &passed{err}
	}
	answer, err := m.verbs.Sync(r.Context(), cfg, raw)
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, answer)
	return nil
}
