package link

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Error codes returned for seat requests.
const (
	// CodeGrant indicates the grant signature is invalid or expired.
	CodeGrant = "invalid_room_grant"
	// CodeReauthorize indicates the grant was revoked or superseded by a newer room host.
	CodeReauthorize = "room_reauthorization_required"
	// CodePolicy indicates the profile policy changed since seating.
	CodePolicy = "room_policy_changed"
	// CodeCatalog indicates the profile catalog changed incompatibly, such as its URL.
	CodeCatalog = "room_catalog_changed"
	// CodeOffset indicates the server has fewer bytes than the uploaded chunk offset.
	CodeOffset = "attachment_offset"
)

// Maximum file upload retries when the server loses chunk position.
const sendTries = 4

// Scheme is the Authorization header scheme carrying a room seat grant.
const Scheme = "IcebathRoom"

// Seat identifies a remote room member endpoint, grant token, and outbound HTTP environment.
type Seat struct {
	URL, Grant string
	Env        httpx.Env
}

// call sends an authenticated peer request for the seat.
func (s Seat) call(ctx context.Context, call peers.Call, out any) error {
	call.Auth, call.Env, call.Name = Scheme+" "+s.Grant, s.Env, "Member icebath"
	return peers.Exchange(ctx, s.URL, call, out)
}

// Reauthorize reports whether err requires re-seating the member due to an expired, revoked, or outdated grant or policy.
func Reauthorize(err error) bool {
	failure, ok := errors.AsType[*peers.Failure](err)
	return ok && (failure.Status == http.StatusUnauthorized || failure.Status == http.StatusForbidden) &&
		(failure.Code == CodeGrant || failure.Code == CodeReauthorize || failure.Code == CodePolicy)
}

// Invitation requests a remote profile to join a room.
type Invitation struct {
	Room, Home, Authority string
	Epoch                 int64
	Member                string
}

// Invited contains the grant token, profile catalog, and validity windows returned for an Invitation.
type Invited struct {
	Grant   string    `json:"grant"`
	Profile string    `json:"profile"`
	Catalog Catalog   `json:"catalog"`
	Expires time.Time `json:"expires"`
	Horizon time.Time `json:"horizon"`
}

// Invite requests a remote peer to seat a member in the room and validates the returned grant and catalog.
func Invite(ctx context.Context, target peers.Target, invitation Invitation) (Invited, error) {
	var invited Invited
	if err := target.Call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/room-members/invitations", Body: invitation}, &invited); err != nil {
		return Invited{}, err
	}
	if invited.Grant == "" {
		return Invited{}, fmt.Errorf("Peer %s did not return a seat grant.", target)
	}
	if err := invited.Catalog.Check(); err != nil {
		return Invited{}, err
	}
	if invited.Catalog.Policy.Profile != invited.Profile {
		return Invited{}, fmt.Errorf("Peer %s granted a seat for one profile but described another.", target)
	}
	return invited, nil
}

// Probe fetches and validates the remote profile current catalog.
func (s Seat) Probe(ctx context.Context) (Catalog, error) {
	var answer struct {
		Catalog Catalog `json:"catalog"`
	}
	if err := s.call(ctx, peers.Call{Path: "/v1/room-members/capabilities"}, &answer); err != nil {
		return Catalog{}, err
	}
	return answer.Catalog, answer.Catalog.Check()
}

// Refresh renews the seat grant within its status horizon and returns the updated catalog.
func (s Seat) Refresh(ctx context.Context) (Invited, error) {
	var renewed Invited
	if err := s.call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/room-members/grants/refresh", Body: map[string]any{}},
		&renewed); err != nil {
		return Invited{}, err
	}
	if renewed.Grant == "" {
		return Invited{}, errors.New("Member icebath did not return a renewed grant.")
	}
	return renewed, renewed.Catalog.Check()
}

// Revoke invalidates the seat grant on the remote instance.
func (s Seat) Revoke(ctx context.Context) error {
	return s.call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/room-members/grants/revoke", Body: map[string]any{}}, nil)
}

// held tracks upload progress for a file offered to a remote instance.
type held struct {
	ID       string `json:"id"`
	Received int64  `json:"received"`
	Complete bool   `json:"complete"`
}

// Send uploads a dispatch attachment in chunks before dispatching the reply, retrying if chunk offsets drift.
func (s Seat) Send(ctx context.Context, file Handed, data []byte) error {
	var got held
	for range sendTries {
		if err := s.call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/room-members/files", Body: file}, &got); err != nil {
			return err
		}
		if got.ID == "" || got.Received < 0 || got.Received > file.Size {
			return errors.New("Member icebath returned an invalid file upload response.")
		}
		lost := false
		for !got.Complete && !lost {
			end := min(file.Size, got.Received+room.GuestChunk)
			err := s.call(ctx, peers.Call{Method: http.MethodPut, Path: "/v1/room-members/files/" + url.PathEscape(got.ID),
				Body: map[string]any{"offset": got.Received, "data": base64.StdEncoding.EncodeToString(data[got.Received:end])}}, &got)
			if failure, ok := errors.AsType[*peers.Failure](err); ok && failure.Code == CodeOffset {
				lost = true
				continue
			}
			if err != nil {
				return err
			}
		}
		if got.Complete {
			return nil
		}
	}
	return fmt.Errorf("Member icebath repeatedly lost its upload offset for %s, so the transfer failed.", file.Name)
}

// Shared describes a file produced by a remote member reply.
type Shared struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Mime   string `json:"mime"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Pull downloads a shared reply file in chunks and verifies its SHA-256 digest.
func (s Seat) Pull(ctx context.Context, file Shared) ([]byte, error) {
	if file.Size <= 0 || file.Size > room.MaxFileBytes || !digest(file.SHA256) {
		return nil, fmt.Errorf("Member icebath sent invalid metadata for %s.", file.Name)
	}
	data := make([]byte, 0, file.Size)
	for int64(len(data)) < file.Size {
		var chunk struct {
			Data string `json:"data"`
		}
		if err := s.call(ctx, peers.Call{Path: "/v1/room-members/files/" + url.PathEscape(file.ID) + "?offset=" +
			strconv.Itoa(len(data))}, &chunk); err != nil {
			return nil, err
		}
		piece, err := base64.StdEncoding.DecodeString(chunk.Data)
		if err != nil || len(piece) == 0 || int64(len(data)+len(piece)) > file.Size {
			return nil, fmt.Errorf("Member icebath sent invalid or oversized chunks for %s.", file.Name)
		}
		data = append(data, piece...)
	}
	if PromptDigest(string(data)) != file.SHA256 {
		return nil, fmt.Errorf("%s does not match its listed SHA-256 digest.", file.Name)
	}
	return data, nil
}

// Admitted is the response from dispatching a run for a member reply.
type Admitted struct {
	Run      string `json:"run"`
	Replayed bool   `json:"replayed"`
}

// Dispatch starts a reply run on the remote member using an idempotency key for the attempt.
func (s Seat) Dispatch(ctx context.Context, dispatch Dispatch) (Admitted, error) {
	var admitted Admitted
	if err := s.call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/room-members/runs", Body: dispatch,
		Header: map[string]string{"Idempotency-Key": dispatch.Key()}}, &admitted); err != nil {
		return Admitted{}, err
	}
	if !identifier(admitted.Run) {
		return Admitted{}, errors.New("Member icebath accepted the dispatch but did not return a run ID.")
	}
	return admitted, nil
}

// Standing describes the current state of a remote reply run.
type Standing struct {
	Run string `json:"run"`
	// Status is one of queued, running, waiting_for_approval, stopping, completed, failed, or cancelled.
	Status string `json:"status"`
	// Final output text, shared files, and error message.
	Output string   `json:"output"`
	Error  string   `json:"error"`
	Files  []Shared `json:"files"`
	// Pending approval requests, oldest first.
	Approvals []room.GuestAsk `json:"approvals"`
	// Provider failure cause and host stop reason.
	Cause string `json:"cause,omitempty"`
	Halt  string `json:"halt,omitempty"`
	// Tool calls of a completed run for its room tool record, and the number of calls past them.
	Tools   []room.ToolUse `json:"tools,omitempty"`
	Omitted int            `json:"omitted,omitempty"`
	// Tool the live run is in now and the time of its latest step.
	Tool       string    `json:"tool,omitempty"`
	Progressed time.Time `json:"progressed,omitzero"`
}

// Over reports whether the run has reached a terminal status.
func (s Standing) Over() bool {
	return room.GuestOver(s.Status)
}

// Status fetches the current state of run.
func (s Seat) Status(ctx context.Context, run string) (Standing, error) {
	var standing Standing
	err := s.call(ctx, peers.Call{Path: "/v1/room-members/runs/" + url.PathEscape(run)}, &standing)
	return standing, err
}

// Try looks up an existing run for a task attempt, returning false if the remote instance has no matching record.
func (s Seat) Try(ctx context.Context, task string, generation int64) (Standing, bool, error) {
	var standing Standing
	err := s.call(ctx, peers.Call{Path: "/v1/room-members/tries/" + url.PathEscape(task) + "/" + strconv.FormatInt(generation, 10)},
		&standing)
	if failure, ok := errors.AsType[*peers.Failure](err); ok && failure.Status == http.StatusNotFound {
		return Standing{}, false, nil
	}
	return standing, err == nil, err
}

// Stop cancels a running task with reason and returns its updated state.
func (s Seat) Stop(ctx context.Context, run, why string) (Standing, error) {
	var standing Standing
	err := s.call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/room-members/runs/" + url.PathEscape(run) + "/stop",
		Body: map[string]any{"reason": why}}, &standing)
	return standing, err
}

// Approve submits a decision for a pending approval request on run.
func (s Seat) Approve(ctx context.Context, run, request, choice string) error {
	return s.call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/room-members/runs/" + url.PathEscape(run) + "/approval",
		Body: map[string]any{"request": request, "choice": choice}}, nil)
}
