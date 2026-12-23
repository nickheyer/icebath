// Package approvals registers extension-provided approval transports, binding responses to request IDs, digests, choices, and deadlines.
package approvals

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// kind identifies the ApprovalTransport extension spec.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.ApprovalTransport{}) })

// Grant key and user-facing trust description for approval transport extensions.
const (
	grant = "approvals"
	trust = "Displays approval prompts and returns your responses. icebath cannot verify whether you or the extension responded, so it " +
		"may answer allowed approval types on your behalf."
)

// Timeouts for presenting prompts, long-polling for answers, RPC overhead, and settling prompts.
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
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "approval transport", Spec: &protocolv1.ApprovalTransport{},
		Grant: grant, Trust: trust, Private: true}}})
	registry.Register(&transports{host: kinds.Host()})
}

// Transports returns nil because extension transports are registered dynamically via Live.
func (*transports) Transports() []approvals.Transport { return nil }

// site identifies a registered extension approval transport.
type site struct {
	extension, key, from string
}

// Live returns approval transports registered by profile extensions in extension name order.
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
				About: cmp.Or(strings.TrimSpace(item.Spec.GetAbout()), "From "+at.from+" extension"),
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

// present sends an approval prompt to the extension (starting it if needed) and polls until answered, expired, or canceled.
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
	if err := guest.Call(ctx, kind(), at.key, asked, &answer, showFor); err != nil {
		return approvals.Decision{}, fmt.Errorf("extension %s failed to show prompt: %w", at.from, err)
	}
	for answer.GetChoice() == "" {
		if err := ctx.Err(); err != nil {
			return approvals.Decision{}, err
		}
		wait := min(pollWait, time.Until(request.Deadline))
		if wait <= 0 {
			return approvals.Decision{}, fmt.Errorf("approval prompt timed out waiting for extension %s", at.from)
		}
		answer.Reset()
		// Do not restart the extension if it stopped after showing the prompt.
		if err := guest.Ask(ctx, kind(), at.key, &protocolv1.ApprovalPoll{Id: request.ID, Wait: wait.Milliseconds()}, &answer,
			wait+slack); err != nil {
			return approvals.Decision{}, fmt.Errorf("extension %s failed to return an answer: %w", at.from, err)
		}
	}
	return approvals.Decision{ID: answer.GetId(), Digest: answer.GetDigest(), Choice: answer.GetChoice(), By: strings.TrimSpace(answer.GetBy()),
		Reason: strings.TrimSpace(answer.GetReason())}, nil
}

// settled notifies a running extension of the final prompt outcome so it can dismiss the UI.
func (t *transports) settled(ctx context.Context, at site, request approvals.Request, settlement approvals.Settlement) {
	guest, ok := t.host.Runs(request.Profile, at.extension)
	if !ok {
		return
	}
	told := &protocolv1.ApprovalSettled{Id: request.ID, How: settlement.How, Choice: settlement.Choice, Where: settlement.Where}
	if err := guest.Ask(ctx, kind(), at.key, told, nil, settleFor); err != nil {
		log.Warn().Str("extension", at.extension).Str("transport", at.key).Str("settled", settlement.How).Err(err).
			Msg("Failed to notify approval transport of settled prompt, so the prompt may remain visible")
	}
}
