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

	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Codes an icebath refuses a request of a seat with, which say what the icebath that asked does next
const (
	// The grant is not one this icebath signed, or past its time
	CodeGrant = "invalid_room_grant"
	// The grant was revoked, or a newer host of the room holds the seat: the member is seated again
	CodeReauthorize = "room_reauthorization_required"
	// What the profile may do changed since it was seated: the member is seated again
	CodePolicy = "room_policy_changed"
	// The offer of the profile changed in a way a dispatch can't follow, such as its address: the room takes the new offer
	CodeCatalog = "room_catalog_changed"
	// The icebath holds fewer bytes of a file than the chunk starts at
	CodeOffset = "attachment_offset"
)

// Times a file is offered again when the icebath of the member lost its place in it
const sendTries = 4

// The scheme of the Authorization header a request of a seat carries its grant under
const Scheme = "IcebathRoom"

// One seat as the icebath of the member reaches it for a room: the address of the profile there, the grant, and the environment of the
// profile here the requests are made in
type Seat struct {
	URL, Grant string
	Env        httpx.Env
}

// Makes the call with the grant of the seat
func (s Seat) call(ctx context.Context, call peers.Call, out any) error {
	call.Auth, call.Env, call.Name = Scheme+" "+s.Grant, s.Env, "The icebath of the member"
	return peers.Exchange(ctx, s.URL, call, out)
}

// Whether the failure says the member is to be seated again: its grant revoked or superseded, past its time, or what it may do changed
func Reauthorize(err error) bool {
	failure, ok := errors.AsType[*peers.Failure](err)
	return ok && (failure.Status == http.StatusUnauthorized || failure.Status == http.StatusForbidden) &&
		(failure.Code == CodeGrant || failure.Code == CodeReauthorize || failure.Code == CodePolicy)
}

// What a room asks of the icebath of a member it seats
type Invitation struct {
	Room, Home, Authority string
	Epoch                 int64
	Member                string
}

// What the icebath of a member answered an invitation: the grant of the seat and its times, the profile there that answers, and what it
// offers of that profile
type Invited struct {
	Grant   string    `json:"grant"`
	Profile string    `json:"profile"`
	Catalog Catalog   `json:"catalog"`
	Expires time.Time `json:"expires"`
	Horizon time.Time `json:"horizon"`
}

// Asks the bot of the peer to take the seat in the room, with the key of the peer: the grant and the catalog its icebath gives, checked
func Invite(ctx context.Context, target peers.Target, invitation Invitation) (Invited, error) {
	var invited Invited
	if err := target.Call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/room-members/invitations", Body: invitation}, &invited); err != nil {
		return Invited{}, err
	}
	if invited.Grant == "" {
		return Invited{}, fmt.Errorf("The peer %s gave no grant of the seat.", target)
	}
	if err := invited.Catalog.Check(); err != nil {
		return Invited{}, err
	}
	if invited.Catalog.Policy.Profile != invited.Profile {
		return Invited{}, fmt.Errorf("The peer %s gave the seat of one profile and told of another.", target)
	}
	return invited, nil
}

// The catalog the icebath of the member offers now, which the grant also proves it takes
func (s Seat) Probe(ctx context.Context) (Catalog, error) {
	var answer struct {
		Catalog Catalog `json:"catalog"`
	}
	if err := s.call(ctx, peers.Call{Path: "/v1/room-members/capabilities"}, &answer); err != nil {
		return Catalog{}, err
	}
	return answer.Catalog, answer.Catalog.Check()
}

// A grant renewed for starting replies for another while, within the time the grant serves, with the catalog offered now
func (s Seat) Refresh(ctx context.Context) (Invited, error) {
	var renewed Invited
	if err := s.call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/room-members/grants/refresh", Body: map[string]any{}},
		&renewed); err != nil {
		return Invited{}, err
	}
	if renewed.Grant == "" {
		return Invited{}, errors.New("The icebath of the member gave no renewed grant.")
	}
	return renewed, renewed.Catalog.Check()
}

// Revokes the grant of the seat at the icebath of the member, which takes nothing of the seat from then on
func (s Seat) Revoke(ctx context.Context) error {
	return s.call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/room-members/grants/revoke", Body: map[string]any{}}, nil)
}

// What the icebath of a member holds of a file it was offered
type held struct {
	ID       string `json:"id"`
	Received int64  `json:"received"`
	Complete bool   `json:"complete"`
}

// Hands one file of a reply to the icebath of the member before the reply is asked for, in chunks from what it holds already, the whole
// checked against its digest there; a file whose chunks it lost the place of is offered again a few times
func (s Seat) Send(ctx context.Context, file Handed, data []byte) error {
	var got held
	for range sendTries {
		if err := s.call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/room-members/files", Body: file}, &got); err != nil {
			return err
		}
		if got.ID == "" || got.Received < 0 || got.Received > file.Size {
			return errors.New("The icebath of the member answered the offer of a file in a way that does not follow.")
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
	return fmt.Errorf("The icebath of the member kept losing its place in %s, which was not handed over.", file.Name)
}

// A file a reply shared at the icebath of the member, as its status lists it
type Shared struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Mime   string `json:"mime"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// The bytes of a file a reply shared, pulled in chunks and checked against its digest
func (s Seat) Pull(ctx context.Context, file Shared) ([]byte, error) {
	if file.Size <= 0 || file.Size > room.MaxFileBytes || !digest(file.SHA256) {
		return nil, fmt.Errorf("The icebath of the member listed %s in a way that does not follow.", file.Name)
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
			return nil, fmt.Errorf("The icebath of the member sent %s in pieces that do not follow.", file.Name)
		}
		data = append(data, piece...)
	}
	if PromptDigest(string(data)) != file.SHA256 {
		return nil, fmt.Errorf("%s came with another sha256 digest than it was listed with.", file.Name)
	}
	return data, nil
}

// What the icebath of a member answered a dispatch: the run that answers it, and whether it took the dispatch before
type Admitted struct {
	Run      string `json:"run"`
	Replayed bool   `json:"replayed"`
}

// Asks the icebath of the member for the reply, under the key of its try, so a second send of the same try is the same run
func (s Seat) Dispatch(ctx context.Context, dispatch Dispatch) (Admitted, error) {
	var admitted Admitted
	if err := s.call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/room-members/runs", Body: dispatch,
		Header: map[string]string{"Idempotency-Key": dispatch.Key()}}, &admitted); err != nil {
		return Admitted{}, err
	}
	if !identifier(admitted.Run) {
		return Admitted{}, errors.New("The icebath of the member took the reply but named no run of it.")
	}
	return admitted, nil
}

// How a reply stands at the icebath of its member
type Standing struct {
	Run string `json:"run"`
	// queued, running, waiting_for_approval, stopping, completed, failed or cancelled
	Status string `json:"status"`
	// What it answered once it ended, the files it shared, and why it failed
	Output string   `json:"output"`
	Error  string   `json:"error"`
	Files  []Shared `json:"files"`
	// Approvals it waits on, the oldest first
	Approvals []room.GuestAsk `json:"approvals"`
	// Kind of the failure of the provider that ended it, and why the host stopped it, as the run there has them
	Cause string `json:"cause,omitempty"`
	Halt  string `json:"halt,omitempty"`
}

// Whether the reply is over
func (s Standing) Over() bool {
	return room.GuestOver(s.Status)
}

// How the run stands
func (s Seat) Status(ctx context.Context, run string) (Standing, error) {
	var standing Standing
	err := s.call(ctx, peers.Call{Path: "/v1/room-members/runs/" + url.PathEscape(run)}, &standing)
	return standing, err
}

// The run the icebath of the member took for the try of the task, false when it took none, which a room that lost the answer of its
// dispatch asks before it sends the try again
func (s Seat) Try(ctx context.Context, task string, generation int64) (Standing, bool, error) {
	var standing Standing
	err := s.call(ctx, peers.Call{Path: "/v1/room-members/tries/" + url.PathEscape(task) + "/" + strconv.FormatInt(generation, 10)},
		&standing)
	if failure, ok := errors.AsType[*peers.Failure](err); ok && failure.Status == http.StatusNotFound {
		return Standing{}, false, nil
	}
	return standing, err == nil, err
}

// Stops the run, saying why, and how it stands after
func (s Seat) Stop(ctx context.Context, run, why string) (Standing, error) {
	var standing Standing
	err := s.call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/room-members/runs/" + url.PathEscape(run) + "/stop",
		Body: map[string]any{"reason": strs.Clip(why, 1000)}}, &standing)
	return standing, err
}

// Answers an approval the run waits on
func (s Seat) Approve(ctx context.Context, run, request, choice string) error {
	return s.call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/room-members/runs/" + url.PathEscape(run) + "/approval",
		Body: map[string]any{"request": request, "choice": choice}}, nil)
}
