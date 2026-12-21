package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Finance's stock item events (topic iag.finance). Each carries the whole item;
// the key is the item code, so one item's events arrive in order.
const (
	FinanceItemCreated       = "finance.stock_item.created"
	FinanceItemUpdated       = "finance.stock_item.updated"
	FinanceItemStatusChanged = "finance.stock_item.status_changed"
)

// IsFinanceItemEvent reports whether eventType is one of finance's item events.
func IsFinanceItemEvent(eventType string) bool {
	switch eventType {
	case FinanceItemCreated, FinanceItemUpdated, FinanceItemStatusChanged:
		return true
	}
	return false
}

// ErrInvalidFinanceItem marks a finance item event that can never be applied.
var ErrInvalidFinanceItem = errors.New("invalid finance stock item event")

// FinanceItem is the part of a finance.stock_item.* payload fleet follows.
type FinanceItem struct {
	ID     string // finance's item id (UUID)
	Code   string // becomes the part's sku
	Name   string
	Status string // draft | active | retired
	Uom    string // finance's base unit ("uom" in the event); '' when the event carries none
}

// ParseFinanceItem reads a finance.stock_item.* payload. An event with no valid
// id or no code is malformed: the caller drops it rather than retrying forever.
func ParseFinanceItem(data map[string]any) (FinanceItem, error) {
	str := func(k string) string { s, _ := data[k].(string); return strings.TrimSpace(s) }
	id, err := uuid.Parse(str("id"))
	if err != nil {
		return FinanceItem{}, fmt.Errorf("%w: no valid id", ErrInvalidFinanceItem)
	}
	fi := FinanceItem{ID: id.String(), Code: str("code"), Name: str("name"), Status: strings.ToLower(str("status")), Uom: str("uom")}
	if fi.Code == "" {
		return FinanceItem{}, fmt.Errorf("%w: item %s has no code", ErrInvalidFinanceItem, fi.ID)
	}
	if fi.Name == "" {
		fi.Name = fi.Code
	}
	return fi, nil
}

// Outcomes of ApplyFinanceItem.
const (
	FinancePartUpdated   = "updated"     // already linked; name, sku and status refreshed
	FinancePartLinked    = "linked"      // one unlinked part had this SKU; now linked
	FinancePartNotHere   = "not_carried" // fleet has no part with this SKU; nothing to do
	FinancePartAmbiguous = "ambiguous"   // several unlinked parts share the SKU; nothing changed
)

// ApplyFinanceItem makes fleet's parts follow one finance stock item.
//
//  1. A part already linked to it takes its code (as sku), name and status.
//  2. Otherwise exactly one unlinked part with the same SKU (case and outer
//     spaces ignored) is linked and refreshed: the one-off backfill path.
//  3. Several unlinked parts with that SKU: nothing changes, since guessing
//     would hang one part's history on another. They show on ListUnlinkedParts
//     for a person to merge or rename.
//  4. No part: nothing. Fleet carries only the parts it uses; it never creates
//     one from finance's list.
//
// The sku is only changed when no other part already holds the new code (sku
// is unique); otherwise the part keeps its sku and the clash is logged for the
// stores desk. Category, reorder points, vendor, location, cost and stock are
// fleet's and never overwritten. Idempotent: a repeated event changes nothing.
func (r *Repository) ApplyFinanceItem(ctx context.Context, fi FinanceItem) (string, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var partID string
	outcome := FinancePartUpdated
	err = tx.QueryRow(ctx, `SELECT id::text FROM parts WHERE finance_item_id = $1::uuid FOR UPDATE`, fi.ID).Scan(&partID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		ids, err := unlinkedPartsWithSKU(ctx, tx, fi.Code)
		if err != nil {
			return "", err
		}
		switch len(ids) {
		case 0:
			return FinancePartNotHere, nil
		case 1:
			partID, outcome = ids[0], FinancePartLinked
		default:
			slog.Warn("finance item matches several fleet parts; left unlinked",
				"code", fi.Code, "parts", len(ids))
			return FinancePartAmbiguous, nil
		}
	case err != nil:
		return "", err
	}

	// Finance locks plain unit changes, so a different unit on a linked part
	// means a base_unit_changed event was missed. Stock is in the stored unit:
	// relabelling would misstate it, so the stored unit is kept. (An unset
	// unit, or the first link of a part by SKU, still adopts finance's.)
	if outcome == FinancePartUpdated && fi.Uom != "" {
		var stored string
		if err := tx.QueryRow(ctx, `SELECT uom FROM parts WHERE id = $1::uuid`, partID).Scan(&stored); err != nil {
			return "", err
		}
		if stored = strings.TrimSpace(stored); stored != "" && !strings.EqualFold(stored, fi.Uom) {
			slog.Warn("finance item base unit differs from the part's; kept — a base_unit_changed event was missed",
				"code", fi.Code, "finance_uom", fi.Uom, "part_uom", stored)
			fi.Uom = ""
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE parts
		   SET name = $2, finance_status = $3, finance_item_id = $4::uuid,
		       uom = CASE WHEN $5 <> '' THEN $5 ELSE uom END
		 WHERE id = $1::uuid
		   AND (name, finance_status, finance_item_id, uom)
		       IS DISTINCT FROM ($2, $3, $4::uuid, CASE WHEN $5 <> '' THEN $5 ELSE uom END)`,
		partID, fi.Name, fi.Status, fi.ID, fi.Uom); err != nil {
		return "", err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE parts SET sku = $2
		 WHERE id = $1::uuid AND sku <> $2
		   AND NOT EXISTS (SELECT 1 FROM parts o WHERE o.sku = $2 AND o.id <> $1::uuid)`,
		partID, fi.Code)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		var clash bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM parts WHERE id = $1::uuid AND sku <> $2)`,
			partID, fi.Code).Scan(&clash); err != nil {
			return "", err
		}
		if clash {
			slog.Warn("finance item code is another part's sku; part kept its sku",
				"code", fi.Code, "finance_item", fi.ID)
		}
	}
	return outcome, tx.Commit(ctx)
}

func unlinkedPartsWithSKU(ctx context.Context, tx pgx.Tx, code string) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT id::text FROM parts
		 WHERE finance_item_id IS NULL AND lower(btrim(sku)) = lower(btrim($1))
		 ORDER BY id FOR UPDATE`, code)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// UnlinkedPart is a part no finance item has claimed yet.
type UnlinkedPart struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	SKU      string `json:"sku"`
	Category string `json:"category"`
	// DuplicateSKU: another unlinked part has the same SKU (case and outer
	// spaces ignored), so neither can be linked until one is merged or renamed.
	DuplicateSKU bool `json:"duplicateSku"`
}

// ListUnlinkedParts lists the parts finance has not claimed: they need a finance
// item with the same code, or a merge/rename where SKUs collide.
func (r *Repository) ListUnlinkedParts(ctx context.Context) ([]UnlinkedPart, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id::text, name, sku, category,
		       count(*) OVER (PARTITION BY lower(btrim(sku))) > 1
		  FROM parts
		 WHERE finance_item_id IS NULL
		 ORDER BY lower(name), sku`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[UnlinkedPart])
}
