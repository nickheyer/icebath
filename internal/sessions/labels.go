package sessions

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// titleNumber reserves 8 runes (" #" + up to 6 digits) so numbered titles stay within MaxTitle.
const titleNumber = 8

// labelTries bounds retries on title conflicts or stale epochs in Label.
const labelTries = 4

// Labels assigns human-readable titles to hidden internal sessions.
type Labels interface {
	// LabelHidden sets a sanitized user title and hides the session's conversation under epoch.
	// Returns *TitleConflict, *BotChatLocked, *Elsewhere, or *fault.Stale on conflict, and invalid_params on malformed input.
	LabelHidden(ctx context.Context, epoch authority.Epoch, id, title string) error
}

// FitTitle sanitizes and truncates title so appending a disambiguation number stays within MaxTitle runes.
func FitTitle(title string) string {
	title = titleInvisible().ReplaceAllString(titleControl().ReplaceAllString(strings.ToValidUTF8(title, "\ufffd"), ""), "")
	return strs.Fit(strs.Line(title), MaxTitle-titleNumber, "...")
}

// Labeled reports whether session already has title or its numbered form ("<title> #<n>").
func Labeled(session *sessionsv1.Session, title string) bool {
	held := session.GetTitle()
	if held == title {
		return true
	}
	base, _, numbered := NumberedTitle(held)
	return numbered && base == title
}

// Label ensures session is labeled with title (preserving existing matching labels) and retries with NextTitle on *TitleConflict or a fresh epoch on fault.ErrStaleEpoch.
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

// heldEpoch returns the current process epoch or begins a new one under instance.
func heldEpoch(ctx context.Context, epochs authority.Epochs, instance string) (authority.Epoch, error) {
	epoch, ok, err := epochs.CurrentEpoch(ctx)
	if err != nil || ok {
		return epoch, err
	}
	return epochs.BeginEpoch(ctx, instance)
}
