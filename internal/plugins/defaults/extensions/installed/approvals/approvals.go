// Ways approval prompts reach a person that the extensions of a profile bring, such as a push notification, a pager or a company's
// approval system, each picked as the channel of approvals in /approvals as icebath's own would be. An answer counts only bound to the
// prompt it answers, one of its choices and before its deadline, for the kinds of approval and with the lasting the user lets through the
// channel, as the approvals host checks it
package approvals

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Kind of the approval transports of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.ApprovalTransport{})

// Word of the grants of a manifest whose extension brings a way of asking approvals, and what one may do, as the user is told
const (
	grant = "approvals"
	trust = "Shows your approval prompts and brings your answers back: icebath can't tell whether you or the extension gave an answer, so it " +
		"may answer in your name the kinds of approval you let go through it."
)

// What a call that shows a prompt may take, the longest one poll waits for the answer and what it may take beyond that, and what a call
// that tells what became of a prompt may take
const (
	showFor   = 30 * time.Second
	pollWait  = 20 * time.Second
	slack     = 10 * time.Second
	settleFor = 30 * time.Second
)

type transports struct {
	host *extensions.Extensions
}

func Register(registry *approvals.Registry, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "way approvals are asked", Spec: &protocolv1.ApprovalTransport{},
		Grant: grant, Trust: trust, Private: true}}})
	registry.Register(&transports{host: kinds.Host()})
}

// No transport is fixed, every one comes and goes with its extension
func (*transports) Transports() []approvals.Transport { return nil }

// One registration of a transport: the extension that brought it, its key among those it registered, and what a user calls the
// extension
type site struct {
	extension, key, from string
}

// Transports of the profile from what its extensions registered, the extensions in the order of their names: a name once, only a name a
// setting can hold
func (t *transports) Live(profile string) []approvals.Transport {
	guests := t.host.Known(profile)
	slices.SortFunc(guests, func(a, b *extensions.Guest) int { return strings.Compare(a.Extension().Name, b.Extension().Name) })
	var out []approvals.Transport
	taken := map[string]bool{}
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.ApprovalTransport](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			if !config.Named(name) || taken[name] {
				continue
			}
			taken[name] = true
			e := guest.Extension()
			at := site{extension: e.Name, key: item.Key, from: e.Title()}
			out = append(out, approvals.Transport{Name: name, Title: cmp.Or(strings.TrimSpace(item.Spec.GetTitle()), name),
				About: cmp.Or(strings.TrimSpace(item.Spec.GetAbout()), "From the extension "+at.from),
				Present: func(ctx context.Context, request approvals.Request) (approvals.Decision, error) {
					return t.present(ctx, at, request)
				},
				Settled: func(ctx context.Context, request approvals.Request, settlement approvals.Settlement) {
					t.settled(ctx, at, request, settlement)
				}})
		}
	}
	return out
}

// Shows the prompt through the extension, the extension started first when it does not run, then asks it for the user's answer until one
// came, the prompt's deadline passed or the approvals stop waiting, which ends ctx. The answer goes back as the extension gave it, which the
// approvals host binds to the request and its choices
func (t *transports) present(ctx context.Context, at site, request approvals.Request) (approvals.Decision, error) {
	guest, err := t.host.Up(t.host.Config(request.Profile), at.extension)
	if err != nil {
		return approvals.Decision{}, err
	}
	asked := &protocolv1.ApprovalPresent{Id: request.ID, Digest: request.Digest, Title: request.Title, Command: request.Command,
		Description: request.Description, Keys: request.Keys, Kind: request.Kind, Deadline: request.Deadline.UnixMilli(),
		SmartDenied: request.SmartDenied, Session: request.Session, Profile: request.Profile, Source: request.Source}
	for i, choice := range request.Choices {
		label := choice
		if i < len(request.Labels) {
			label = request.Labels[i]
		}
		asked.Choices = append(asked.Choices, &protocolv1.ApprovalChoice{Value: choice, Label: label})
	}
	for _, edit := range request.Edits {
		asked.Edits = append(asked.Edits, &protocolv1.ApprovalEdit{Path: edit.Path, Before: edit.Before, After: edit.After})
	}
	var answer protocolv1.ApprovalAnswer
	if err := guest.Call(ctx, kind, at.key, asked, &answer, showFor); err != nil {
		return approvals.Decision{}, fmt.Errorf("extension %s could not show the prompt: %w", at.from, err)
	}
	for answer.GetChoice() == "" {
		if err := ctx.Err(); err != nil {
			return approvals.Decision{}, err
		}
		wait := min(pollWait, time.Until(request.Deadline))
		if wait <= 0 {
			return approvals.Decision{}, fmt.Errorf("nobody answered through extension %s before the prompt's deadline", at.from)
		}
		answer.Reset()
		// The prompt lives in the extension that showed it, so one that stopped since is not started again to be asked
		if err := guest.Ask(ctx, kind, at.key, &protocolv1.ApprovalPoll{Id: request.ID, Wait: wait.Milliseconds()}, &answer,
			wait+slack); err != nil {
			return approvals.Decision{}, fmt.Errorf("extension %s brought no answer: %w", at.from, err)
		}
	}
	return approvals.Decision{ID: answer.GetId(), Digest: answer.GetDigest(), Choice: answer.GetChoice(), By: strings.TrimSpace(answer.GetBy()),
		Reason: strings.TrimSpace(answer.GetReason())}, nil
}

// Tells the extension what became of a prompt it showed and did not answer, asked only of an extension that runs, since one that does not
// shows nothing any more
func (t *transports) settled(ctx context.Context, at site, request approvals.Request, settlement approvals.Settlement) {
	guest, ok := t.host.Runs(request.Profile, at.extension)
	if !ok {
		return
	}
	told := &protocolv1.ApprovalSettled{Id: request.ID, How: settlement.How, Choice: settlement.Choice, Where: settlement.Where}
	if err := guest.Ask(ctx, kind, at.key, told, nil, settleFor); err != nil {
		log.Warn().Str("extension", at.extension).Str("transport", at.key).Str("settled", settlement.How).Err(err).
			Msg("An approval transport was not told what became of a prompt it showed, so it may still show it")
	}
}
