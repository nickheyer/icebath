package sessions

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// runtimes is the runtime authority of the store, the facet that Runtime returns: the receipted mutation commands, the deferred and chat
// picks, the refresh of frozen launch settings, the viewer closes, the ends that wait for the input ledger, and the reads of retirement and
// of what a delete reaches. Each method runs the *store body of the same name, which is one transaction and returns its refusals in their
// authority class. The package imports the runtime package in other files, so the facet type takes the plural name
type runtimes struct{ s *store }

func (r runtimes) PrepareMutation(ctx context.Context, epoch authority.Epoch, request authority.MutationRequest) (*authority.LocalSnapshot,
	*authority.Mutated, error) {
	return r.s.PrepareMutation(ctx, epoch, request)
}

func (r runtimes) Mutate(ctx context.Context, epoch authority.Epoch, mutation authority.Mutation) (authority.Mutated, error) {
	return r.s.Mutate(ctx, epoch, mutation)
}

func (r runtimes) DeferPick(ctx context.Context, epoch authority.Epoch, key, digest, session string, pick authority.DeferredPick) (map[string]any,
	error) {
	return r.s.DeferPick(ctx, epoch, key, digest, session, pick)
}

func (r runtimes) ForgetDeferredPick(ctx context.Context, session, stored string) error {
	return r.s.ForgetDeferredPick(ctx, session, stored)
}

func (r runtimes) MarkDeferredPickAsked(ctx context.Context, session, stored, confirm string) error {
	return r.s.MarkDeferredPickAsked(ctx, session, stored, confirm)
}

func (r runtimes) ReplaceDeferredPick(ctx context.Context, session, stored string, pick map[string]any) (string, error) {
	return r.s.ReplaceDeferredPick(ctx, session, stored, pick)
}

func (r runtimes) PrepareChatPick(ctx context.Context, epoch authority.Epoch, key, digest, session string, pick authority.ChatPick) (map[string]any,
	*authority.Counters, error) {
	return r.s.PrepareChatPick(ctx, epoch, key, digest, session, pick)
}

func (r runtimes) CommitChatPick(ctx context.Context, epoch authority.Epoch, key, digest, session string, pick authority.ChatPick,
	result map[string]any) (map[string]any, error) {
	return r.s.CommitChatPick(ctx, epoch, key, digest, session, pick, result)
}

func (r runtimes) CommitRefreshedPolicy(ctx context.Context, epoch authority.Epoch, session string, old, renewed map[string]any,
	generation authority.Generation) (authority.Generation, error) {
	return r.s.CommitRefreshedPolicy(ctx, epoch, session, old, renewed, generation)
}

func (r runtimes) StoreViewerClose(ctx context.Context, epoch authority.Epoch, session, record string) error {
	return r.s.StoreViewerClose(ctx, epoch, session, record)
}

func (r runtimes) ForgetViewerClose(ctx context.Context, epoch authority.Epoch, session, record string) (bool, error) {
	return r.s.ForgetViewerClose(ctx, epoch, session, record)
}

func (r runtimes) ForgetFinishedViewerCloses(ctx context.Context, epoch authority.Epoch) (int, error) {
	return r.s.ForgetFinishedViewerCloses(ctx, epoch)
}

func (r runtimes) EndUnlessLedgerBusy(ctx context.Context, session, key, reason string) (bool, error) {
	return r.s.EndUnlessLedgerBusy(ctx, session, key, reason)
}

func (r runtimes) EndAfterSettlement(ctx context.Context, epoch authority.Epoch, session, admission string, settled authority.Fence,
	reason string) (bool, error) {
	return r.s.EndAfterSettlement(ctx, epoch, session, admission, settled, reason)
}

func (r runtimes) HasMutationReceipt(ctx context.Context, principal authority.Principal, session, request string) (bool, error) {
	return r.s.HasMutationReceipt(ctx, principal, session, request)
}

func (r runtimes) MutationReceipt(ctx context.Context, principal authority.Principal, session, request string) (map[string]any, bool,
	error) {
	return r.s.MutationReceipt(ctx, principal, session, request)
}

func (r runtimes) DeferredPick(ctx context.Context, session string) (*authority.StoredPick, error) {
	return r.s.DeferredPick(ctx, session)
}

func (r runtimes) PolicyPicks(ctx context.Context, session string) (map[string]bool, error) {
	return r.s.PolicyPicks(ctx, session)
}

func (r runtimes) RetiredSession(ctx context.Context, session string) (bool, error) {
	return r.s.RetiredSession(ctx, session)
}

func (r runtimes) FirstGeneration(ctx context.Context, chain authority.GenerationChain, pinned *authority.PinnedIdentity,
	start int) (authority.GenerationPick, error) {
	return r.s.FirstGeneration(ctx, chain, pinned, start)
}

func (r runtimes) ExpiringRetirements(ctx context.Context, ids []string) (map[string]bool, error) {
	return r.s.ExpiringRetirements(ctx, ids)
}

func (r runtimes) ViewerClose(ctx context.Context, session string) (string, bool, error) {
	return r.s.ViewerClose(ctx, session)
}

func (r runtimes) ViewerCloses(ctx context.Context) ([]authority.StoredClose, error) {
	return r.s.ViewerCloses(ctx)
}

func (r runtimes) PendingLedgerStatus(ctx context.Context, key string) (string, error) {
	return r.s.PendingLedgerStatus(ctx, key)
}

func (r runtimes) DeleteFootprint(ctx context.Context, session string, owner *authority.OwnerRule) (authority.Footprint, error) {
	return r.s.DeleteFootprint(ctx, session, owner)
}
