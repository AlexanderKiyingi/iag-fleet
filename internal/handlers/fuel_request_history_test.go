package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

func TestFuelRequestSnapshotData(t *testing.T) {
	created := time.Date(2026, 3, 2, 8, 0, 0, 0, time.UTC)
	approved := time.Date(2026, 3, 3, 9, 30, 0, 0, time.UTC)
	fillDate := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	r := fuelRequestHistoryRow{
		ID: "req-1", RequestNo: "FR-2026-000001", Status: "fulfilled",
		RequesterName: "Ops", RequesterDept: "Distribution", VehicleID: "veh-1",
		Litres: 40, EstTotal: 200000, CreatedAt: created, ApprovedAt: &approved, ApprovedBy: "fleet.manager",
		FillID: "fill-1", FillNo: "FL-2026-000001", FillDate: &fillDate, FillTotal: 198500.5, FillLitres: 39.5,
	}
	d := fuelRequestSnapshotData(r, "UGX")
	// No submitted_at: raisedAt falls back to created_at.
	if d["raisedAt"] != "2026-03-02T08:00:00Z" || d["approvedAt"] != "2026-03-03T09:30:00Z" {
		t.Errorf("dates: raised %v approved %v", d["raisedAt"], d["approvedAt"])
	}
	if d["litres"] != "40.00" || d["estTotal"] != "200000.00" || d["currency"] != "UGX" || d["dept"] != "Distribution" {
		t.Errorf("fields: %+v", d)
	}
	fill, ok := d["fill"].(map[string]any)
	if !ok {
		t.Fatalf("fill missing: %+v", d)
	}
	if fill["documentRef"] != "fleet:fill-1" || fill["total"] != "198500.50" || fill["date"] != "2026-03-04T00:00:00Z" {
		t.Errorf("fill: %+v", fill)
	}

	// A cancelled request carries no fill, and no approval time.
	r2 := fuelRequestHistoryRow{ID: "req-2", Status: "cancelled", CreatedAt: created}
	d2 := fuelRequestSnapshotData(r2, "UGX")
	if _, has := d2["fill"]; has {
		t.Errorf("cancelled request got a fill: %+v", d2)
	}
	if d2["approvedAt"] != "" {
		t.Errorf("approvedAt: %v", d2["approvedAt"])
	}
}

func TestIntegration_FuelRequestHistory(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	repo := store.NewRepository(pool)
	ctx := context.Background()

	v, err := repo.Vehicles.Add(ctx, models.Vehicle{ID: uuid.NewString(), Plate: "UBB 777H", Make: "Isuzu", Model: "FVR"})
	if err != nil {
		t.Fatalf("seed vehicle: %v", err)
	}
	fill, err := repo.Fuel.Add(ctx, models.FuelRecord{ID: uuid.NewString(), VehicleID: v.ID, Date: "2026-03-04",
		Litres: 39.5, UnitPrice: 5025, Total: 198487.5, Station: "Shell Jinja Rd"})
	if err != nil {
		t.Fatalf("seed fill: %v", err)
	}
	add := func(status, fillID, approvedAt string) string {
		r := models.FuelRequest{ID: uuid.NewString(), VehicleID: v.ID, RequesterName: "Ops", RequesterDept: "Distribution",
			RequestedLitres: 40, EstTotal: 200000, Status: status, SubmittedAt: "2026-03-02T08:00:00Z",
			ApprovedAt: approvedAt, FuelRecordID: fillID}
		if _, err := repo.FuelRequests.Add(ctx, r); err != nil {
			t.Fatalf("seed %s request: %v", status, err)
		}
		return r.ID
	}
	fulfilled := add("fulfilled", fill.ID, "2026-03-03T09:30:00Z")
	cancelled := add("cancelled", "", "")
	add("submitted", "", "")

	f := &FuelRequests{Repo: repo}
	history, err := f.loadFuelRequestHistory(ctx)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("want 2 rows (submitted skipped), got %d: %+v", len(history), history)
	}
	byID := map[string]fuelRequestHistoryRow{}
	for _, r := range history {
		byID[r.ID] = r
	}
	got, ok := byID[fulfilled]
	if !ok {
		t.Fatalf("fulfilled request missing")
	}
	if got.FillID != fill.ID || got.FillTotal != 198487.5 || got.FillNo == "" || got.RequestNo == "" {
		t.Errorf("fulfilled row: %+v", got)
	}
	if got.FillDate == nil || got.FillDate.UTC().Format("2006-01-02") != "2026-03-04" {
		t.Errorf("fill date: %v", got.FillDate)
	}
	if got.SubmittedAt == nil || got.ApprovedAt == nil {
		t.Errorf("times: %+v", got)
	}
	if c, ok := byID[cancelled]; !ok || c.FillID != "" {
		t.Errorf("cancelled row: %+v", c)
	}
	d := fuelRequestSnapshotData(got, "UGX")
	if _, has := d["fill"]; !has {
		t.Errorf("snapshot lost the fill: %+v", d)
	}
}
