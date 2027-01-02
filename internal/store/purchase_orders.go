package store

import (
	"context"

	"github.com/iag/fleet-tool/backend/internal/models"
)

// PurchaseOrdersWithProcurement is every Fleet order Procurement has still to
// decide on.
func (r *Repository) PurchaseOrdersWithProcurement(ctx context.Context) ([]models.DeskRecord, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id::text FROM desk_records
		WHERE kind = 'purchase-order' AND lower(trim(data->>'status')) = 'with procurement'
		ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return nil, err
	}
	byID, err := r.DeskRecords.GetMany(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]models.DeskRecord, 0, len(ids))
	for _, id := range ids {
		if rec, ok := byID[id]; ok {
			out = append(out, rec)
		}
	}
	return out, nil
}
