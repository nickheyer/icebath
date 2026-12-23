package sessions

import (
	"context"
	"database/sql"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Local receipt lineage validation (root binding and hop rules). Completes lineageTip (guards.go); validTip enforces the shared rule.

// resetMarker is the model_config key identifying which ended session a reset continuation replaces.
const resetMarker = sessions.ResetFromKey

// lineageRoot validates the receipt lineage start session, verifying adoption binding metadata when Adopted is set.
func lineageRoot(ctx context.Context, q querier, receipt authority.Binding) error {
	if receipt.Adopted == "" {
		return nil
	}
	broken := func(detail string) error {
		return fault.Refuse(fault.ReasonStorageUnavailable, "lineage", detail)
	}
	if receipt.Adopted != receipt.Session {
		return broken("receipt adopted session does not match creation id")
	}
	stored, found, err := meta(ctx, q, adoptedPrefix+receipt.Adopted)
	if err != nil {
		return err
	}
	decoded, decodeErr := jsonx.DecodeLoose([]byte(stored))
	expected := map[string]any{"session_id": receipt.Session, "profile_id": receipt.Profile, "principal_id": string(receipt.Principal),
		"adopted_session_id": receipt.Adopted}
	if !found || decodeErr != nil || !jsonx.Equal(decoded, expected) {
		return broken("receipt adoption binding is missing or mismatched")
	}
	return nil
}

// validTip validates receipt against lineageRoot, lineageTip, and reset-continuation markers, returning the tip session ID.
func validTip(ctx context.Context, q querier, receipt authority.Binding) (string, error) {
	if err := lineageRoot(ctx, q, receipt); err != nil {
		return "", err
	}
	tip, err := lineageTip(ctx, q, receipt)
	if err != nil {
		return "", err
	}
	for i := 1; i < len(receipt.Lineage); i++ {
		parent, child := receipt.Lineage[i-1], receipt.Lineage[i]
		var reason string
		var config sql.NullString
		if err := q.QueryRowContext(ctx, `SELECT COALESCE(p.end_reason, ''), c.model_config FROM sessions p, sessions c WHERE p.id = ? AND c.id = ?`,
			parent, child).Scan(&reason, &config); err != nil {
			return "", err
		}
		if reason == sessions.EndReset && !resetFrom(config, parent) {
			return "", fault.Refuse(fault.ReasonStorageUnavailable, "lineage",
				"lineage child after reset is not a matching reset continuation")
		}
	}
	return tip, nil
}

// resetFrom reports whether model_config contains resetMarker pointing to parent.
func resetFrom(config sql.NullString, parent string) bool {
	if !config.Valid || config.String == "" {
		return false
	}
	decoded, err := jsonx.DecodeLoose([]byte(config.String))
	object, ok := decoded.(*jsonx.Object)
	if err != nil || !ok {
		return false
	}
	marker, _ := object.Get(resetMarker)
	return jsonx.Equal(marker, parent)
}
