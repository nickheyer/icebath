package icebath

import (
	"context"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	petv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/pet/v1/petv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/pet"
)

// HatchPause is how long a HatchFollower waits before it opens PetService.Follow again after the stream broke while the hatch had not
// ended, as the pet protocol gives it. The wait neither grows nor varies unless FollowOptions say otherwise.
const HatchPause = 2 * time.Second

// HatchFollower follows one hatch (PetService.Follow) across every break until the hatch ended or the server no longer knows it, and
// holds its last state. It is safe for use by several goroutines, and the states it holds and hands over are shared with the program,
// which reads them and never changes them.
type HatchFollower struct {
	*Follower
	changed func(*petv1.Hatching)
	mu      sync.Mutex
	hatch   *petv1.Hatching
	gone    bool
}

// FollowHatch follows the hatch request names (PetService.Follow) on its own goroutine until ctx ends, and returns at once. request names
// the profile the hatch belongs to, the window's profile when empty, and the hatch's ID. changed gets the hatch's state as the follow
// starts and each state that differs from the last one it got, so the state a stream opened again sends first is not told twice. A
// stream that broke before the hatch ended opens again after HatchPause. The follow completes, and the follower ends with no error, once
// the hatch ended (Hatching.ended) or the server answers NotFound, which means the hatch is gone (Gone). changed is called on the
// follower's goroutine, one call at a time, and must return quickly. A nil changed hands nothing, and the program reads the follower
// instead.
func (c *Client) FollowHatch(ctx context.Context, request *petv1.HatchIdRequest, changed func(*petv1.Hatching),
	opts FollowOptions) *HatchFollower {
	asked := proto.CloneOf(orNew(request))
	if opts.Pause <= 0 {
		opts.Pause = HatchPause
	}
	if opts.PauseMost <= 0 {
		opts.PauseMost = opts.Pause
	}
	if opts.Jitter == nil {
		opts.Jitter = unjittered
	}
	if opts.Final == nil {
		// NotFound says the hatch is gone, which completes the follow rather than failing it.
		opts.Final = slices.DeleteFunc(FinalCodes(), func(code connect.Code) bool { return code == connect.CodeNotFound })
	}
	f := &HatchFollower{changed: changed}
	f.Follower = Follow(ctx, Course[petv1.HatchIdRequest, petv1.HatchResponse]{
		Open:    Opens[petv1.HatchIdRequest, petv1.HatchResponse](petv1connect.NewPetServiceClient(c.conn).Follow),
		Request: func(Opening) *petv1.HatchIdRequest { return asked },
		Take:    f.take,
		Ended:   f.ended,
	}, c.tracking(asked.GetProfile(), opts))
	return f
}

// Hatch returns the last state of the hatch the follower got, nil before the first.
func (f *HatchFollower) Hatch() *petv1.Hatching {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hatch
}

// Gone reports whether the server answered that it does not know the hatch, which ended the follow.
func (f *HatchFollower) Gone() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gone
}

// take keeps the hatch msg carries and hands it to the program when it differs from the last one, and reports whether it did.
func (f *HatchFollower) take(msg *petv1.HatchResponse) bool {
	it := msg.GetHatch()
	f.mu.Lock()
	if it == nil || proto.Equal(it, f.hatch) {
		f.mu.Unlock()
		return false
	}
	f.hatch = it
	f.mu.Unlock()
	if f.changed != nil {
		f.changed(it)
	}
	return true
}

// ended completes the follow once the hatch ended or the server no longer knows it, and otherwise opens it again after the pause.
func (f *HatchFollower) ended(err error) After {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.hatch.GetEnded():
		return AfterDone
	case connect.CodeOf(err) == connect.CodeNotFound:
		f.gone = true
		return AfterDone
	}
	return AfterPause
}

// InstallPet installs the pet text names in profile, the window's profile when empty (PetService.Install), and returns the installed pet.
// text is an http or https address the server downloads, a pet zip or a sprite sheet on this computer, which is read here and sent whole,
// at most pet.FileMost bytes, or else the name of an entry of the pet index. A leading ~ names the home folder, and a relative path is
// read from folder, or from this process's working folder when folder is empty. A text with a path separator that names no readable file
// is refused before anything is sent, so a mistyped path never installs the index entry of that name.
func (c *Client) InstallPet(ctx context.Context, profile, text, folder string) (*petv1.PetResponse, error) {
	request, err := pet.InstallFrom(text, folder)
	if err != nil {
		return nil, err
	}
	request.Profile = profile
	return petv1connect.NewPetServiceClient(c.conn).Install(ctx, request)
}
