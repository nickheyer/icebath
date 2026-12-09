package sessions

import (
	"context"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// titleNumber is the room FitTitle leaves in a title for the number NextTitle puts after a title another session holds: a space, "#" and
// up to six digits
const titleNumber = 8

// labelTries caps the writes Label makes for one label. A title another session took first and an epoch another begin of this process
// retired first each cost one more write
const labelTries = 4

// Labels titles and hides the sessions a feature keeps for itself, such as the session a member of a room answers in. The feature finds
// such a session by the id it noted, never by its title, so a label names the session to a person who looks at it and never moves a
// reply to another session.
type Labels interface {
	// LabelHidden gives the session the title as SanitizeTitle gives it, as a user title so no automatic title replaces it, and hides
	// every session of its conversation from the session lists, in one write under the epoch fence. An empty title clears the title. A
	// session the store does not have takes nothing and gives no error. An epoch this process does not hold is refused with a *fault.Stale
	// of kind stale_epoch, also for a session the store does not have. A title another session of the profile holds is refused with a
	// *TitleConflict that names that session, a new title for a bot's hidden Bot Session with a *BotChatLocked, and a session of the
	// conversation that another live process runs with *Elsewhere. Each refusal writes nothing. An id that is not an identity text is
	// refused as invalid_params for session_id, and a title SanitizeTitle refuses comes back as SanitizeTitle words it, both before the
	// store is read.
	LabelHidden(ctx context.Context, epoch authority.Epoch, id, title string) error
}

// FitTitle returns the title in the form a session keeps it, short enough that a number after it still fits: control and invisible
// characters dropped and whitespace collapsed as SanitizeTitle does, and a title longer than MaxTitle less the room for the number cut,
// with "..." ending it. A run title made from a name of any length then always makes a session, also one numbered because another session
// of the profile has the title.
func FitTitle(title string) string {
	title = titleInvisible.ReplaceAllString(titleControl.ReplaceAllString(strings.ToValidUTF8(title, "�"), ""), "")
	return strs.Fit(strs.Line(title), MaxTitle-titleNumber, "...")
}

// Labeled reports whether the session carries the title, or the title with the number NextTitle gives it when another session of the
// profile holds the title.
func Labeled(session *sessionsv1.Session, title string) bool {
	held := session.GetTitle()
	if held == title {
		return true
	}
	base, _, numbered := NumberedTitle(held)
	return numbered && base == title
}

// Label gives the session the title as its label and returns the title the session carries afterwards. A session that is Labeled with
// the title already is left as it is, so a person who brought it back into the session lists keeps it there. Otherwise the label is a
// LabelHidden, which also hides the session's conversation, under the epoch this process holds on the store, begun under instance when the
// process holds none. A title another session of the profile holds is given the next free number, and a label refused because another
// begin of this process retired the epoch it read is made again under the live epoch.
func Label(ctx context.Context, store Store, session *sessionsv1.Session, title, instance string) (string, error) {
	title, err := SanitizeTitle(title)
	if err != nil {
		return "", err
	}
	if Labeled(session, title) {
		return session.GetTitle(), nil
	}
	next := title
	for tries := 1; ; tries++ {
		epoch, err := heldEpoch(ctx, store.Epochs(), instance)
		if err != nil {
			return "", err
		}
		err = store.LabelHidden(ctx, epoch, session.GetId(), next)
		_, taken := errors.AsType[*TitleConflict](err)
		switch {
		case err == nil:
			return next, nil
		case tries >= labelTries, !taken && !errors.Is(err, fault.ErrStaleEpoch):
			return "", err
		case taken:
			if next, err = store.NextTitle(ctx, session.GetProfile(), title); err != nil {
				return "", err
			}
		}
	}
}

// heldEpoch returns the live epoch of this process on the store, and begins one under instance when the process holds none
func heldEpoch(ctx context.Context, epochs authority.Epochs, instance string) (authority.Epoch, error) {
	epoch, ok, err := epochs.CurrentEpoch(ctx)
	if err != nil || ok {
		return epoch, err
	}
	return epochs.BeginEpoch(ctx, instance)
}
