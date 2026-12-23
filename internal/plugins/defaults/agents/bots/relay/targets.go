package relay

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	botsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Target is the delivery target kind for a bot's Bot Session.
const Target = "bot-chat"

// Targets registers the bot-chat runner delivery target for local Bot Sessions.
func (r *Relay) Targets(*config.Config) []runner.Target {
	// Keyed by a deterministic ID derived from the result so retries deduplicate cleanly
	return []runner.Target{{Kind: Target, Title: "Bot Session",
		About: "Delivers to this profile's bot or a named local bot", Deliver: r.deliver, Check: r.check, Keyed: true}}
}

// Resolves a bot-chat target suffix to a local profile name, defaulting to cfg.Profile() when empty.
func (r *Relay) addressed(cfg *config.Config, rest string) (string, error) {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return cfg.Profile(), nil
	}
	local, err := r.bots.Local()
	if err != nil {
		return "", err
	}
	found, err := roster.Find(local, rest)
	if err == nil {
		return found.Profile, nil
	}
	if name := mail.ProfileOf(strings.ToLower(strings.TrimPrefix(rest, "@"))); name == profile.Default || r.config.Exists(name) {
		return name, nil
	}
	return "", fmt.Errorf("%s Deliver to bot-chat for this profile's Bot Session, or to bot-chat:<bot> for another local bot's Bot Session.",
		strs.Full(err.Error()))
}

// Validates a bot-chat delivery target address.
func (r *Relay) check(cfg *config.Config, rest string) error {
	_, err := r.addressed(cfg, rest)
	return err
}

// Delivers a runner result into the target bot's Bot Session using a deterministic ID so retries are deduplicated.
func (r *Relay) deliver(ctx context.Context, cfg *config.Config, rest string, delivery runner.Delivery) error {
	name, err := r.addressed(cfg, rest)
	if err != nil {
		return runner.Permanent(err)
	}
	heading := strs.Filled(delivery.Heading(), delivery.Title, "A result")
	category := mail.Result
	if delivery.Failure {
		category = mail.Failure
	}
	text := fmt.Sprintf("[%s, from %s, not the user. Review it, act on anything that needs action, and summarize it for the user.]\n\n%s",
		heading, r.source(delivery.Source), strings.TrimSpace(delivery.Text))
	m := mail.Mail{ID: mail.Derived("result", cfg.Profile(), name, delivery.Source, delivery.Origin, delivery.Session, delivery.Title,
		delivery.Text, strconv.FormatBool(delivery.Failure)), Target: name, Category: category, Message: delivery.Text, Text: text,
		Author: mail.Author{Kind: mail.FromJob, Profile: cfg.Profile(), Name: heading}}
	if delivery.Failure && !r.config.In(name).GetBool(botsconfig.Failures) {
		// The target opted out of failure reports: keep the report as evidence without waking the bot.
		_, err := r.store.Withhold(ctx, m, mail.Suppressed, "Failure reports are off for this bot, so the report was recorded but not "+
			"delivered. Turn them on with /settings "+botsconfig.Failures+" to receive them.")
		if errors.Is(err, mail.ErrInvalid) || errors.Is(err, mail.ErrTaken) {
			return runner.Permanent(err)
		}
		return err
	}
	sent, _, err := r.Send(ctx, m)
	switch {
	case errors.Is(err, mail.ErrInvalid), errors.Is(err, mail.ErrTaken):
		return runner.Permanent(err)
	case err != nil:
		return err
	case sent.Status == mail.Refused:
		return runner.Permanent(errors.New(sent.Error))
	}
	return nil
}

// Returns the display title for a runner source, falling back to its name.
func (r *Relay) source(name string) string {
	for _, source := range r.host.Sources() {
		if source.Name == name {
			return strs.Filled(source.Title, name)
		}
	}
	return strs.Filled(name, "a run")
}
