package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Suffix appended when scheduled job output is truncated to fit a room message.
const postCut = "\n\n[Output truncated to fit the room.]"

// postAuthor is the maximum length of a room event author ID.
const postAuthor = 128

// unkept matches characters not allowed in room event author IDs.
var unkept = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[^A-Za-z0-9._:-]`) })

// Post appends a scheduled job result or failure notice as a room message under name (defaults to job).
// Results trigger @mentioned members, notices notify without routing, and duplicate keys return replayed=true.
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
	label := unkept().ReplaceAllString(job, "-")
	label = cmp.Or(label[:min(len(label), postAuthor-len(prefix))], "job")
	sender := room.Actor{Kind: room.ActorUser, ID: prefix + label, Name: strs.Head(strings.ToValidUTF8(cmp.Or(name, job), ""), room.MaxName),
		Profile: profile}
	draft, err := policy.Say(found, "cron-post:"+digest[:40], sender, "cron-"+digest[:24], text, nil)
	if err != nil {
		return room.Event{}, false, ruled(err)
	}
	event, replayed, err := v.store.Append(ctx, draft)
	if errors.Is(err, room.ErrEventTaken) {
		// Return the original event if a retry rendered different text for the same key.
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
