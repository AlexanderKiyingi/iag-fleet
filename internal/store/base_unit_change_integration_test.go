package store

import (
	"context"
	"math"
	"testing"

	"github.com/google/uuid"

	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

func TestIntegration_ApplyBaseUnitChange(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := NewRepository(pool)

	pid, fid := uuid.NewString(), uuid.NewString()
	sku := "BU-" + pid[:8]
	if _, err := repo.Parts.Add(ctx, models.Part{ID: pid, Name: "Grease", Category: "Lubricants", SKU: sku, Stock: 600, ReorderPoint: 120, ReorderQty: 300, UnitCost: 10}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ApplyFinanceItem(ctx, FinanceItem{ID: fid, Code: sku, Name: "Grease", Status: "active", Uom: "kg"}); err != nil {
		t.Fatal(err)
	}
	ch := BaseUnitChange{Item: FinanceItem{ID: fid, Code: sku, Name: "Grease", Status: "active", Uom: "bag"},
		ChangeID: uuid.NewString(), OldUom: "kg", NewUom: "bag", OldPerNew: 60, QtyFactor: 1.0 / 60, ChangedBy: "tester", Reason: "buy by the bag"}

	out, err := repo.ApplyBaseUnitChange(ctx, ch)
	if err != nil || out != BaseUnitApplied {
		t.Fatalf("apply: %s %v", out, err)
	}
	near := func(a, b float64) bool { return math.Abs(a-b) < 0.0005 }
	got, err := repo.Parts.Get(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	if got.Uom != "bag" || !near(got.Stock, 10) || !near(got.ReorderPoint, 2) || got.ReorderQty != 5 || !near(got.UnitCost, 600) {
		t.Fatalf("part: %+v", got)
	}
	if len(got.Movements) != 1 || got.Movements[0].Type != "adjust" || got.Movements[0].Qty != 0 {
		t.Fatalf("ledger: %+v", got.Movements)
	}

	// Replay: no-op.
	if out, err = repo.ApplyBaseUnitChange(ctx, ch); err != nil || out != BaseUnitReplayed {
		t.Fatalf("replay: %s %v", out, err)
	}
	if got, _ = repo.Parts.Get(ctx, pid); !near(got.Stock, 10) || len(got.Movements) != 1 {
		t.Fatalf("replay rescaled again: %+v", got)
	}

	// A plain update still saying kg does not relabel the part.
	if _, err := repo.ApplyFinanceItem(ctx, FinanceItem{ID: fid, Code: sku, Name: "Grease", Status: "active", Uom: "kg"}); err != nil {
		t.Fatal(err)
	}
	if got, _ = repo.Parts.Get(ctx, pid); got.Uom != "bag" {
		t.Fatalf("plain update relabelled the part: %q", got.Uom)
	}

	// A finance item fleet does not carry: ignored.
	other := ch
	other.ChangeID, other.Item.ID = uuid.NewString(), uuid.NewString()
	if out, err = repo.ApplyBaseUnitChange(ctx, other); err != nil || out != BaseUnitNotHere {
		t.Fatalf("unknown: %s %v", out, err)
	}
}

func TestParseBaseUnitChange(t *testing.T) {
	const id = "7d4f8a1e-2b3c-4d5e-8f90-112233445566"
	ch, err := ParseBaseUnitChange(map[string]any{"id": id, "code": "C", "uom": "bag", "change_id": "c1", "old_uom": "kg", "old_per_new": 60.0})
	if err != nil || ch.QtyFactor != 1.0/60 || ch.NewUom != "bag" {
		t.Fatalf("%+v %v", ch, err)
	}
	if _, err := ParseBaseUnitChange(map[string]any{"id": id, "code": "C", "old_uom": "kg"}); err == nil {
		t.Fatal("incomplete change accepted")
	}
}
