package tools

import (
	"context"
	"testing"
)

// TestGuardsStayWithTheCommandsTheyCover verifies that a guard rides in the context, that an empty guard adds nothing, and that a
// command run from inside a guarded one keeps the outer guard.
func TestGuardsStayWithTheCommandsTheyCover(t *testing.T) {
	ctx := context.Background()
	if why := GuardOf(ctx); why != "" {
		t.Fatalf("GuardOf(background) = %q, want empty", why)
	}
	if got := WithGuard(ctx, "  "); got != ctx {
		t.Error("WithGuard with a blank reason returned a new context, want ctx unchanged")
	}
	guarded := WithGuard(ctx, "This session answers everyone in this chat.")
	if why := GuardOf(guarded); why != "This session answers everyone in this chat." {
		t.Fatalf("GuardOf(guarded) = %q, want the reason given", why)
	}
	if why := GuardOf(WithGuard(guarded, "")); why != "This session answers everyone in this chat." {
		t.Errorf("an inner command without a guard of its own read %q, want the outer guard", why)
	}
	if author := AuthorOf(guarded); author != (Author{}) {
		t.Errorf("a guard alone set the author to %+v, want none", author)
	}
}
