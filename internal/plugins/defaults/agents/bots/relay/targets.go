package relay

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kind of the address of a Bot Session among the places a result is delivered to
const Target = "bot-chat"

// The place a run's result goes that is a Bot Session: the one of the run's own profile, or of the bot of this icebath the address names
func (r *Relay) Targets(*config.Config) []runner.Target {
	// The message of a result has an id made of the result, which the Bot Session takes once, so a result sent again is one message
	return []runner.Target{{Kind: Target, Title: "Bot Session",
		About: "A message the bot of this profile, or the bot named, answers, costing it a reply", Deliver: r.deliver, Check: r.check, Keyed: true}}
}

// Profile whose Bot Session the rest of an address names: the profile of the settings for none, else the bot of this icebath of the handle or
// the title, else the profile of the name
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
	return "", fmt.Errorf("%s Deliver to bot-chat for the Bot Session of this profile, or to bot-chat:<bot> for that of a bot of this icebath.",
		strs.Full(err.Error()))
}

// Refusal of an address naming a Bot Session no profile of this icebath has
func (r *Relay) check(cfg *config.Config, rest string) error {
	_, err := r.addressed(cfg, rest)
	return err
}

// Has the bot of the Bot Session the address names read the result, as a message it answers: under an id made of the result, so the same
// result delivered again, as the runner host tries a failed delivery again, is one message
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
	text := fmt.Sprintf("[%s — from %s, not the person. Review it, act on anything that needs action, and sum it up for the person.]\n\n%s",
		heading, r.source(delivery.Source), strings.TrimSpace(delivery.Text))
	m := mail.Mail{ID: mail.Derived("result", cfg.Profile(), name, delivery.Source, delivery.Origin, delivery.Session, delivery.Title,
		delivery.Text, strconv.FormatBool(delivery.Failure)), Target: name, Category: category, Message: delivery.Text, Text: text,
		Author: mail.Author{Kind: mail.FromJob, Profile: cfg.Profile(), Name: heading}}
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

// What a person calls the source of a run, its name when no registrant names it
func (r *Relay) source(name string) string {
	for _, source := range r.host.Sources() {
		if source.Name == name {
			return strs.Filled(source.Title, name)
		}
	}
	return strs.Filled(name, "a run")
}
