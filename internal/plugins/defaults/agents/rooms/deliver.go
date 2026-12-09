package rooms

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What comes after room: in an address: the id of the room, and after an @ the profile whose seat in it is meant
var seat = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._:-]*)(?:@([A-Za-z0-9_-]+))?$`)

// The rooms as a place results of runs are delivered to. A result becomes one message in the room, written by the job it is of. The
// members it names with @ answer it, and a notice that a run failed is answered by nobody
type deliverer struct {
	store *room.Store
	verbs *server.Verbs
}

// None: a delivery starts no run of its own
func (deliverer) Sources() []runner.Source {
	return nil
}

func (d deliverer) Targets(*config.Config) []runner.Target {
	return []runner.Target{{Kind: "room", Title: "Room", About: "A message in a room hosted by this icebath, answered by the members it " +
		"names with @", Rest: "room id", Deliver: d.deliver, Check: d.check, Keyed: true}}
}

// The room and the profile the rest of an address names, the profile empty when it names none. A refusal a person reads for a rest
// that is no room address and for a profile that is not there
func (d deliverer) parse(cfg *config.Config, rest string) (string, string, error) {
	match := seat.FindStringSubmatch(strings.TrimSpace(rest))
	if match == nil {
		return "", "", fmt.Errorf("%s is no room to deliver to. Name it as room:<room id>, or as room:<room id>@<profile> for a room in which "+
			"that profile holds a seat.", strconv.Quote("room:"+rest))
	}
	profile := strings.ToLower(match[2])
	if profile != "" && !cfg.Exists(profile) {
		return "", "", fmt.Errorf("There is no profile named %s on this computer, so room:%s reaches nothing. Your profiles are in /profiles.",
			profile, match[0])
	}
	return match[1], profile, nil
}

func (d deliverer) check(cfg *config.Config, rest string) error {
	_, _, err := d.parse(cfg, rest)
	return err
}

// Posts the result to the room this icebath serves: a live room with an owner here. The rooms file is only probed until one is found,
// so an address that reaches nothing never makes or changes the file. A probe that could not read it is tried again
func (d deliverer) deliver(ctx context.Context, cfg *config.Config, rest string, delivery runner.Delivery) error {
	id, profile, err := d.parse(cfg, rest)
	if err != nil {
		return runner.Permanent(err)
	}
	live, err := d.store.ProbeRoom(ctx, id)
	if err != nil {
		return err
	}
	if live {
		owned, err := d.store.ProbeOwner(ctx, id)
		switch {
		case err != nil:
			return err
		case !owned:
			return runner.Permanent(fmt.Errorf("The room %s has no owner on this computer, so nothing answers in it.", id))
		}
		// A delivery with no id of its own is posted under a new one, so two of them never pass for one run. What the members and the
		// user read of it is masked whatever the profile says, as for every place a result of a run leaves for
		title, text := delivery.Title, delivery.Text
		if !delivery.Masked {
			title, text = redact.Egress(cfg.Profile(), title, false, false), redact.Egress(cfg.Profile(), text, false, false)
		}
		job := cmp.Or(delivery.Origin, delivery.Source)
		event, replayed, err := d.verbs.Post(ctx, cfg.Profile(), id, job, title, cmp.Or(delivery.ID, strs.Random(16)), text, delivery.Failure)
		if errors.Is(err, room.ErrAuthority) {
			// The refusal names the remedy, as upstream adds it to a room another host took over (_profile_hint)
			return runner.Permanent(fmt.Errorf("%w Deliver the result from the icebath that hosts the room now.", err))
		}
		for _, kind := range []error{room.ErrInvalid, room.ErrNoRoom, room.ErrOwner} {
			if errors.Is(err, kind) {
				return runner.Permanent(err)
			}
		}
		if err != nil {
			return err
		}
		posted := "posted to"
		if replayed {
			posted = "already posted this run to"
		}
		log.Info().Msgf("Job '%s': %s room %s (seq %d)", cmp.Or(job, "job"), posted, id, event.Seq)
		return nil
	}
	guest := cmp.Or(profile, cfg.Profile())
	seated, err := d.store.ProbeGuest(ctx, id, guest)
	switch {
	case err != nil:
		return err
	case seated:
		return runner.Permanent(fmt.Errorf("The room %s is hosted by another icebath, where the profile %s holds a seat. Deliver the result "+
			"from that icebath.", id, guest))
	}
	return runner.Permanent(fmt.Errorf("No live room has the id %s on this computer. /rooms lists the rooms.", id))
}
