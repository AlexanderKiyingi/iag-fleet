package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/iag/fleet-tool/backend/internal/models"
)

// FinanceBaseUnitChanged is finance's "change base unit" event. It rescales; it
// is not a plain item update, so the consumer routes it before the others.
const FinanceBaseUnitChanged = "finance.stock_item.base_unit_changed"

// BaseUnitChange is a finance.stock_item.base_unit_changed payload.
type BaseUnitChange struct {
	Item      FinanceItem // the new base unit in Item.Uom
	ChangeID  string
	OldUom    string
	NewUom    string
	OldPerNew float64 // old base units in one new one: costs × this
	QtyFactor float64 // 1 / OldPerNew: quantities × this
	ChangedAt string
	ChangedBy string
	Reason    string
}

// ParseBaseUnitChange reads the payload. Like a plain item event it needs a
// valid id and a code; the change needs an id, both units and a factor above
// zero (either of old_per_new and qty_factor is enough).
func ParseBaseUnitChange(data map[string]any) (BaseUnitChange, error) {
	fi, err := ParseFinanceItem(data)
	if err != nil {
		return BaseUnitChange{}, err
	}
	str := func(k string) string { s, _ := data[k].(string); return strings.TrimSpace(s) }
	c := BaseUnitChange{Item: fi, ChangeID: str("change_id"), OldUom: str("old_uom"), NewUom: str("new_uom"),
		ChangedAt: str("changed_at"), ChangedBy: str("changed_by"), Reason: str("reason")}
	c.OldPerNew, _ = data["old_per_new"].(float64)
	c.QtyFactor, _ = data["qty_factor"].(float64)
	if c.QtyFactor <= 0 && c.OldPerNew > 0 {
		c.QtyFactor = 1 / c.OldPerNew
	}
	if c.OldPerNew <= 0 && c.QtyFactor > 0 {
		c.OldPerNew = 1 / c.QtyFactor
	}
	if c.NewUom == "" {
		c.NewUom = fi.Uom
	}
	if c.ChangeID == "" || c.OldUom == "" || c.NewUom == "" || c.OldPerNew <= 0 || c.QtyFactor <= 0 {
		return BaseUnitChange{}, fmt.Errorf("%w: base unit change %q is incomplete", ErrInvalidFinanceItem, c.ChangeID)
	}
	return c, nil
}

// Outcomes of ApplyBaseUnitChange.
const (
	BaseUnitApplied   = "applied"
	BaseUnitReplayed  = "replayed"      // this change_id was applied before
	BaseUnitNotHere   = "not_carried"   // no linked part for the finance item
	BaseUnitNoRescale = "unit_mismatch" // part not in the old unit: recorded, nothing rescaled
)

// ApplyBaseUnitChange follows finance's base unit change for one part, in one
// transaction (units of measure plan §5). Only a part already linked to the
// finance item is touched (an unlinked part is not guessed at by SKU here).
//
//   - stock and reorder_point × qty_factor (NUMERIC(18,3): rounded there);
//   - reorder_qty × qty_factor, rounded to a whole number and never below 1
//     while it was above 0 (the column is INTEGER);
//   - unit_cost × old_per_new (cost per base unit; DOUBLE PRECISION);
//   - uom = the new unit;
//   - parts.movements keeps its history and gets one "adjust" entry of
//     quantity 0 naming the change.
//
// With warehouse delegation on, stock is a projection of the warehouse's, which
// rescales itself; the next reconcile sets the absolute figure, so a rescale
// here never doubles up. A part whose stored unit is neither empty nor old_uom
// is recorded but not rescaled. Replays (same change_id) are no-ops.
func (r *Repository) ApplyBaseUnitChange(ctx context.Context, ch BaseUnitChange) (string, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var partID, uom string
	err = tx.QueryRow(ctx, `SELECT id, uom FROM parts WHERE finance_item_id = $1::uuid FOR UPDATE`, ch.Item.ID).Scan(&partID, &uom)
	if errors.Is(err, pgx.ErrNoRows) {
		slog.Info("base unit change for a part fleet does not carry; ignored", "code", ch.Item.Code, "change", ch.ChangeID)
		return BaseUnitNotHere, nil
	}
	if err != nil {
		return "", err
	}

	// An empty unit was never set: its numbers are in finance's old unit.
	uom = strings.TrimSpace(uom)
	rescale := uom == "" || strings.EqualFold(uom, ch.OldUom)
	outcome := BaseUnitApplied
	if !rescale {
		outcome = BaseUnitNoRescale
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO part_base_unit_changes (change_id, part_id, old_uom, new_uom, old_per_new, qty_factor, outcome, reason, changed_by, changed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10, '')::timestamptz)
		ON CONFLICT (change_id) DO NOTHING`,
		ch.ChangeID, partID, ch.OldUom, ch.NewUom, ch.OldPerNew, ch.QtyFactor, outcome, ch.Reason, ch.ChangedBy, ch.ChangedAt)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		return BaseUnitReplayed, nil
	}
	if !rescale {
		slog.Warn("base unit change: part is not in the old unit; nothing rescaled",
			"code", ch.Item.Code, "change", ch.ChangeID, "part_uom", uom, "old_uom", ch.OldUom)
	}
	if rescale {
		entryJSON, err := json.Marshal([]models.PartMovement{{
			ID: "buc-" + ch.ChangeID, Date: time.Now().UTC().Format("2006-01-02"), Type: "adjust", Qty: 0,
			Ref: "base_unit_change:" + ch.ChangeID, By: ch.ChangedBy,
			Note: fmt.Sprintf("Base unit %s -> %s (1 %s = %v %s). %s", ch.OldUom, ch.NewUom, ch.NewUom, ch.OldPerNew, ch.OldUom, ch.Reason),
		}})
		if err != nil {
			return "", err
		}
		entry := string(entryJSON)
		if _, err := tx.Exec(ctx, `
			UPDATE parts
			   SET stock = stock * $2::float8, reorder_point = reorder_point * $2::float8,
			       reorder_qty = CASE WHEN reorder_qty > 0 THEN GREATEST(1, ROUND(reorder_qty * $2::float8)) ELSE 0 END,
			       unit_cost = unit_cost * $3::float8, uom = $4,
			       movements = movements || $5::jsonb
			 WHERE id = $1`,
			partID, ch.QtyFactor, ch.OldPerNew, ch.NewUom, entry); err != nil {
			return "", fmt.Errorf("base unit change: %w", err)
		}
	}
	return outcome, tx.Commit(ctx)
}
