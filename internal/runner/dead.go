package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// deadFile is the registry of delivery destinations proven gone for good, kept in the profile's runs folder.
const deadFile = "dead_targets.json"

// deadFor is how long a gone mark holds. After it, the next delivery tries the destination once more and marks it again if it is
// still gone, so a chat that came back is found without anyone reviving it.
const deadFor = 14 * 24 * time.Hour

// deadWait bounds how long a change to the registry waits for another icebath process that is changing it too.
const deadWait = 5 * time.Second

// deadReasonCap caps the stored refusal text.
const deadReasonCap = 200

// gone wraps a delivery refusal that proves the destination itself is gone for good: the chat was deleted, or the bot was removed or
// blocked there. A refusal about one message or thread inside a live chat is not gone.
type gone struct{ error }

func (g gone) Unwrap() error { return g.error }

// Gone marks err as a refusal proving the destination itself is gone for good. The delivery fails without retry, and later deliveries
// to the same destination fail at once without a send until a send there succeeds again, the destination is revived, or the mark
// expires. Return it only for whole-chat refusals; a refusal of one thread, topic or message in a live chat is Permanent.
func Gone(err error) error {
	if err == nil {
		return nil
	}
	return gone{err}
}

func isGone(err error) bool {
	_, ok := errors.AsType[gone](err)
	return ok
}

// DeadTarget is a delivery destination proven gone for good.
type DeadTarget struct {
	// Key is the target kind and the chat the address resolves to, which names the destination under every address that reaches it.
	Key  string `json:"key"`
	Kind string `json:"kind"`
	Chat string `json:"chat,omitempty"`
	// Address is the delivery address that was refused, and Why is the refusal the target reported.
	Address string    `json:"address"`
	Why     string    `json:"why,omitempty"`
	Marked  time.Time `json:"marked"`
}

// Expires returns when deliveries try the destination again even if nobody revives it.
func (d DeadTarget) Expires() time.Time {
	return d.Marked.Add(deadFor)
}

// deadPath returns the profile's gone-destination registry file.
func (r *Runner) deadPath(profile string) string {
	return filepath.Join(r.folder(profile), deadFile)
}

// readDead reads the profile's gone-destination registry, keeping only well-formed entries. A missing or unreadable file reads as empty,
// so a damaged registry never blocks a delivery.
func (r *Runner) readDead(profile string) map[string]DeadTarget {
	data, err := os.ReadFile(r.deadPath(profile))
	if err != nil {
		return map[string]DeadTarget{}
	}
	var kept map[string]DeadTarget
	if err := json.Unmarshal(data, &kept); err != nil {
		log.Debug().Str("profile", profile).Err(err).Msg("Gone delivery destination registry is unreadable, so it reads as empty")
		return map[string]DeadTarget{}
	}
	out := make(map[string]DeadTarget, len(kept))
	for key, entry := range kept {
		if key != "" && entry.Key == key && !entry.Marked.IsZero() {
			out[key] = entry
		}
	}
	return out
}

// changeDead applies change to the profile's registry under the registry lock shared by every icebath process, and saves it when
// change reports a change. A registry that cannot be locked or saved keeps working from the file as it was, because a delivery must
// never fail for its bookkeeping.
func (r *Runner) changeDead(profile string, change func(dead map[string]DeadTarget) bool) {
	if !r.config.Exists(profile) {
		return
	}
	path := r.deadPath(profile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		log.Debug().Str("profile", profile).Err(err).Msg("Failed to create the runs folder for the gone delivery destination registry")
		return
	}
	release, err := fsx.Lock(context.Background(), path+lockExt, deadWait)
	if err != nil {
		log.Debug().Str("profile", profile).Err(err).Msg("Failed to lock the gone delivery destination registry")
		return
	}
	defer release()
	dead := r.readDead(profile)
	if !change(dead) {
		return
	}
	data, err := json.MarshalIndent(dead, "", "  ")
	if err == nil {
		err = fsx.Write(path, data, 0o600)
	}
	if err != nil {
		log.Debug().Str("profile", profile).Err(err).Msg("Failed to save the gone delivery destination registry")
	}
}

// deadKey returns the registry key and chat for an address of target: the kind and the chat its suffix resolves to.
func deadKey(cfg *config.Config, target *Target, rest string) (key, chat string) {
	chat = strings.TrimSpace(rest)
	if target.Chat != nil {
		if resolved := strings.TrimSpace(target.Chat(cfg, rest)); resolved != "" {
			chat = resolved
		}
	}
	return strings.ToLower(target.Kind) + ":" + chat, chat
}

// deadAt returns the live gone mark for key, if any. An expired mark is ignored, so the next delivery tries the destination again.
func (r *Runner) deadAt(cfg *config.Config, key string) (DeadTarget, bool) {
	entry, ok := r.readDead(cfg.Profile())[key]
	if !ok || time.Now().After(entry.Expires()) {
		return DeadTarget{}, false
	}
	return entry, true
}

// buried records that the destination behind key is gone for good after target refused address with err.
func (r *Runner) buried(cfg *config.Config, key, kind, chat, address string, err error) {
	why := strs.Head(strs.Line(err.Error()), deadReasonCap)
	fresh := false
	r.changeDead(cfg.Profile(), func(dead map[string]DeadTarget) bool {
		_, known := dead[key]
		fresh = !known
		dead[key] = DeadTarget{Key: key, Kind: strings.ToLower(kind), Chat: chat, Address: address, Why: why, Marked: time.Now()}
		return true
	})
	if fresh {
		log.Info().Str("profile", cfg.Profile()).Str("target", key).Str("why", why).
			Msg("Delivery destination is gone for good, so later deliveries to it are skipped until a send there succeeds")
	}
}

// unbury clears the gone mark for key and reports whether one was set.
func (r *Runner) unbury(cfg *config.Config, key string) bool {
	if _, ok := r.readDead(cfg.Profile())[key]; !ok {
		return false
	}
	cleared := false
	r.changeDead(cfg.Profile(), func(dead map[string]DeadTarget) bool {
		_, cleared = dead[key]
		delete(dead, key)
		return cleared
	})
	if cleared {
		log.Info().Str("profile", cfg.Profile()).Str("target", key).Msg("Delivery destination is reachable again, so its gone mark was cleared")
	}
	return cleared
}

// DeadTargets returns the profile's delivery destinations proven gone for good whose marks have not expired, newest first.
func (r *Runner) DeadTargets(cfg *config.Config) []DeadTarget {
	now := time.Now()
	var out []DeadTarget
	for _, entry := range r.readDead(cfg.Profile()) {
		if !now.After(entry.Expires()) {
			out = append(out, entry)
		}
	}
	slices.SortFunc(out, func(a, b DeadTarget) int {
		if c := b.Marked.Compare(a.Marked); c != 0 {
			return c
		}
		return strings.Compare(a.Key, b.Key)
	})
	return out
}

// Revive clears the gone mark of a delivery destination, named by its registry key or by a delivery address that reaches it, so the
// next delivery tries it again.
func (r *Runner) Revive(cfg *config.Config, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("Name the destination to revive, as listed with the gone delivery destinations.")
	}
	dead := r.readDead(cfg.Profile())
	key := name
	if _, ok := dead[key]; !ok {
		kind, rest, _ := strings.Cut(name, ":")
		if target := r.target(cfg, kind); target != nil {
			key, _ = deadKey(cfg, target, rest)
		}
	}
	if _, ok := dead[key]; !ok {
		names := slices.Sorted(maps.Keys(dead))
		if len(names) == 0 {
			return "", fmt.Errorf("No delivery destination is marked gone, so there is nothing to revive.")
		}
		return "", fmt.Errorf("No gone delivery destination matches %s. Marked destinations: %s.", name, strings.Join(names, ", "))
	}
	r.unbury(cfg, key)
	r.nudge()
	return "Deliveries to " + key + " will try it again.", nil
}

// Reached clears the gone mark of the destination a target of kind reaches as chat, for a feature that just sent there or heard from
// it, so a chat that came back gets deliveries again at once.
func (r *Runner) Reached(cfg *config.Config, kind, chat string) {
	if chat = strings.TrimSpace(chat); chat == "" {
		return
	}
	r.unbury(cfg, strings.ToLower(kind)+":"+chat)
}

// deadRefusal explains why a delivery to a destination proven gone was not sent.
func deadRefusal(entry DeadTarget) error {
	what := entry.Key
	if entry.Why != "" {
		what += " (" + strings.TrimSuffix(entry.Why, ".") + ")"
	}
	return Permanent(fmt.Errorf("Nothing was sent, because %s refused a delivery on %s as gone for good. Deliveries try it again after %s, "+
		"when a send there succeeds, or once it is revived.", what, entry.Marked.Local().Format("Mon 2 Jan 15:04"),
		entry.Expires().Local().Format("Mon 2 Jan 15:04")))
}
