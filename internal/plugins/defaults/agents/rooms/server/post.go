package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What ends the text of a scheduled job that was cut to fit a message
const postCut = "\n\n[Output truncated to fit the room.]"

// Most characters of the id of the author of an event, as the rooms keep ids
const postAuthor = 128

// Every character an id of the rooms can't hold
var unkept = regexp.MustCompile(`[^A-Za-z0-9._:-]`)

// Posts what a run of a scheduled job gave to the room as one message, written by the job under the name given, the job's own when
// empty: its result, or with notice the word that it failed. The members the text names with @ answer a result, nobody answers a notice,
// and neither goes to the lead or the router. One run posts once: the key is the same for every delivery of it, so the message of a run
// delivered again comes back with true, also when it was rendered in other words the second time. A text too long for a message is cut
func (v *Verbs) Post(ctx context.Context, profile, id, job, name, key, text string, notice bool) (room.Event, bool, error) {
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.Event{}, false, err
	}
	job = cmp.Or(job, "job")
	prefix, flag := policy.PostPrefix, "False"
	if notice {
		prefix, flag = policy.NoticePrefix, "True"
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{found.ID, job, key, flag}, "\x00")))
	digest := hex.EncodeToString(sum[:])
	text = strings.ToValidUTF8(text, string(utf8.RuneError))
	if len(text) > policy.MaxTextBytes {
		text = strings.ToValidUTF8(text[:policy.MaxTextBytes-len(postCut)], "") + postCut
	}
	label := unkept.ReplaceAllString(job, "-")
	label = cmp.Or(label[:min(len(label), postAuthor-len(prefix))], "job")
	sender := room.Actor{Kind: room.ActorUser, ID: prefix + label, Name: strs.Head(strings.ToValidUTF8(cmp.Or(name, job), ""), room.MaxName),
		Profile: profile}
	draft, err := policy.Say(found, "cron-post:"+digest[:40], sender, "cron-"+digest[:24], text, nil)
	if err != nil {
		return room.Event{}, false, ruled(err)
	}
	event, replayed, err := v.store.Append(ctx, draft)
	if errors.Is(err, room.ErrEventTaken) {
		// The same run rendered another text: its first post is in the room, so that one is the answer
		stored, ok, read := v.store.Event(ctx, found.ID, draft.ID, false)
		switch {
		case read != nil:
			return room.Event{}, false, read
		case !ok:
			return room.Event{}, false, err
		}
		event, replayed, err = stored, true, nil
	}
	if err != nil {
		return room.Event{}, false, err
	}
	v.prepare(ctx, found.Binding(), "a scheduled job posted")
	return event, replayed, nil
}
