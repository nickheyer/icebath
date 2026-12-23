package rooms

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Matches room:<room_id> or room:<room_id>@<profile>
var seat = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._:-]*)(?:@([A-Za-z0-9_-]+))?$`)
})

// Delivers runner job results as messages to locally hosted rooms; @mentions trigger member replies, while failure notices trigger none.
type deliverer struct {
	store *room.Store
	verbs *server.Verbs
}

// Sources returns nil because room delivery does not start independent runs.
func (deliverer) Sources() []runner.Source {
	return nil
}

func (d deliverer) Targets(*config.Config) []runner.Target {
	return []runner.Target{{Kind: "room", Title: "Room", About: "Delivers to a local room; @mentioned members reply", Rest: "room id",
		Deliver: d.deliver, Check: d.check, Keyed: true}}
}

// Parses a room delivery target into room ID and optional profile name.
func (d deliverer) parse(cfg *config.Config, rest string) (string, string, error) {
	match := seat().FindStringSubmatch(strings.TrimSpace(rest))
	if match == nil {
		return "", "", fmt.Errorf("%s is not a valid room target. Use room:<room id>, or room:<room id>@<profile> for a room "+
			"where that profile is a member.", strconv.Quote("room:"+rest))
	}
	profile := strings.ToLower(match[2])
	if profile != "" && !cfg.Exists(profile) {
		return "", "", fmt.Errorf("Profile %s does not exist on this computer, so room:%s cannot be delivered. Check /profiles.",
			profile, match[0])
	}
	return match[1], profile, nil
}

func (d deliverer) check(cfg *config.Config, rest string) error {
	_, _, err := d.parse(cfg, rest)
	return err
}

// Posts a job delivery into a live locally hosted room, probing read-only first so invalid targets do not create or modify the database.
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
			return runner.Permanent(fmt.Errorf("Room %s has no owner on this computer, so it cannot process replies.", id))
		}
		// Generate a fallback ID if missing so distinct runs never collide; redact sensitive content before posting
		title, text := delivery.Title, delivery.Text
		if !delivery.Masked {
			title, text = redact.Egress(cfg.Profile(), title, false, false), redact.Egress(cfg.Profile(), text, false, false)
		}
		job := cmp.Or(delivery.Origin, delivery.Source)
		event, replayed, err := d.verbs.Post(ctx, cfg.Profile(), id, job, title, cmp.Or(delivery.ID, strs.Random(16)), text, delivery.Failure)
		if errors.Is(err, room.ErrAuthority) {
			// Include the remediation hint when another host has taken over the room
			return runner.Permanent(fmt.Errorf("%w Deliver the result from the icebath hosting the room now.", err))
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
		return runner.Permanent(fmt.Errorf("Room %s is hosted on another icebath where profile %s is a guest member. Deliver the result "+
			"from that icebath.", id, guest))
	}
	return runner.Permanent(fmt.Errorf("No live room with ID %s exists on this computer. Use /rooms to list rooms.", id))
}
