package sessions

import (
	"context"
	"database/sql"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The lineage rule of a local receipt: where its lineage starts, and what makes each hop of it the continuation of the session before.
// lineageTip (guards.go) checks the creation id, the shape of the lineage, each hop's parent link and end, and the tip; the checks here
// complete it, and validTip is the one rule every reader and writer of a receipt applies

// resetMarker is the model setting a reset continuation carries, naming the session the reset ended, so the lineage check tells a reset
// continuation from any other child of that session
const resetMarker = "_reset_from"

// lineageRoot validates the root of the receipt's lineage, the session the lineage must start at. A receipt the reservation made a row
// for starts at its creation id. An adopted receipt starts at the row the adoption arm bound, which must be its creation id, and the
// adoption binding stored for that row must name exactly the receipt's creation id, profile, sender and adopted row, so a receipt never
// claims a row that was bound to another. Anything else is storage_unavailable
func lineageRoot(ctx context.Context, q querier, receipt authority.Binding) error {
	if receipt.Adopted == "" {
		return nil
	}
	broken := func(detail string) error {
		return fault.Refuse(fault.ReasonStorageUnavailable, "lineage", detail)
	}
	if receipt.Adopted != receipt.Session {
		return broken("the adopted session of a receipt is not its creation id")
	}
	stored, found, err := meta(ctx, q, adoptedPrefix+receipt.Adopted)
	if err != nil {
		return err
	}
	decoded, decodeErr := jsonx.DecodeLoose([]byte(stored))
	expected := map[string]any{"session_id": receipt.Session, "profile_id": receipt.Profile, "principal_id": string(receipt.Principal),
		"adopted_session_id": receipt.Adopted}
	if !found || decodeErr != nil || !jsonx.Equal(decoded, expected) {
		return broken("the adoption binding of a receipt is missing or names another receipt")
	}
	return nil
}

// validTip validates the receipt against the rows and returns its tip, as ValidateLineage gives the rule: the root by lineageRoot, then
// the creation id, the shape of the lineage, each hop and the tip by lineageTip, and last each hop after a reset, which must be the
// continuation that reset made and so carries resetMarker naming the session the reset ended. Anything else is storage_unavailable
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
				"a session in the lineage of a receipt is not the continuation of the reset before it")
		}
	}
	return tip, nil
}

// resetFrom reports whether the stored model settings carry resetMarker naming the parent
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
