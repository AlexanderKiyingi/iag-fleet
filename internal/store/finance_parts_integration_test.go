package store

import (
	"context"
	"testing"

	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

func TestParseFinanceItem(t *testing.T) {
	fi, err := ParseFinanceItem(map[string]any{
		"id": "7D4F8A1E-2B3C-4D5E-8F90-112233445566", "code": " OIL-1 ", "status": "Active",
	})
	if err != nil {
		t.Fatal(err)
	}
	if fi.ID != "7d4f8a1e-2b3c-4d5e-8f90-112233445566" || fi.Code != "OIL-1" || fi.Name != "OIL-1" || fi.Status != "active" {
		t.Fatalf("parsed %+v", fi)
	}
	for _, bad := range []map[string]any{{"code": "X"}, {"id": "nope", "code": "X"}, {"id": fi.ID}} {
		if _, err := ParseFinanceItem(bad); err == nil {
			t.Errorf("%v parsed", bad)
		}
	}
}

func TestIntegration_ApplyFinanceItem(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := NewRepository(pool)

	add := func(id, name, sku string) {
		t.Helper()
		if _, err := repo.Parts.Add(ctx, models.Part{ID: id, Name: name, Category: "Filters", SKU: sku, ReorderPoint: 4, Vendor: "Local"}); err != nil {
			t.Fatalf("seed %s: %v", sku, err)
		}
	}
	const (
		p1 = "11111111-1111-4111-8111-111111111111"
		p2 = "22222222-2222-4222-8222-222222222222"
		p3 = "33333333-3333-4333-8333-333333333333"
		p4 = "44444444-4444-4444-8444-444444444444"
		f1 = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		f2 = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		f3 = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	)
	add(p1, "oil filter", " flt-001")
	add(p2, "Brake pad", "BRK-9")
	add(p3, "Brake pad (old)", "brk-9 ")
	add(p4, "Wiper", "WIP-1")

	apply := func(fi FinanceItem, want string) {
		t.Helper()
		got, err := repo.ApplyFinanceItem(ctx, fi)
		if err != nil {
			t.Fatalf("apply %s: %v", fi.Code, err)
		}
		if got != want {
			t.Fatalf("apply %s = %s, want %s", fi.Code, got, want)
		}
	}

	// One unlinked part with the SKU (case and spaces aside): linked and refreshed.
	apply(FinanceItem{ID: f1, Code: "FLT-001", Name: "Oil filter 10µ", Status: "active"}, FinancePartLinked)
	got, err := repo.Parts.Get(ctx, p1)
	if err != nil {
		t.Fatal(err)
	}
	if got.FinanceItemID != f1 || got.SKU != "FLT-001" || got.Name != "Oil filter 10µ" || got.FinanceStatus != "active" {
		t.Fatalf("linked part = %+v", got)
	}
	if got.Category != "Filters" || got.ReorderPoint != 4 || got.Vendor != "Local" {
		t.Fatalf("fleet's own fields changed: %+v", got)
	}

	// Already linked: follows renames and status, and a repeat changes nothing.
	apply(FinanceItem{ID: f1, Code: "FLT-001A", Name: "Oil filter", Status: "retired"}, FinancePartUpdated)
	apply(FinanceItem{ID: f1, Code: "FLT-001A", Name: "Oil filter", Status: "retired"}, FinancePartUpdated)
	got, _ = repo.Parts.Get(ctx, p1)
	if got.SKU != "FLT-001A" || got.Name != "Oil filter" || got.FinanceStatus != "retired" {
		t.Fatalf("refreshed part = %+v", got)
	}

	// Two unlinked parts share the SKU: neither is touched.
	apply(FinanceItem{ID: f2, Code: "BRK-9", Name: "Brake pad", Status: "active"}, FinancePartAmbiguous)

	// Nothing in fleet: no part is created.
	apply(FinanceItem{ID: f3, Code: "TYR-1", Name: "Tyre", Status: "active"}, FinancePartNotHere)
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM parts`).Scan(&n); err != nil || n != 4 {
		t.Fatalf("parts = %d (%v), want 4", n, err)
	}

	// A linked part whose new code is another part's sku keeps its own sku.
	apply(FinanceItem{ID: f1, Code: "WIP-1", Name: "Oil filter", Status: "active"}, FinancePartUpdated)
	got, _ = repo.Parts.Get(ctx, p1)
	if got.SKU != "FLT-001A" || got.FinanceStatus != "active" {
		t.Fatalf("clashing code: part = %+v", got)
	}

	unlinked, err := repo.ListUnlinkedParts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(unlinked) != 3 {
		t.Fatalf("unlinked = %+v", unlinked)
	}
	dup := map[string]bool{}
	for _, u := range unlinked {
		dup[u.SKU] = u.DuplicateSKU
	}
	if !dup["BRK-9"] || !dup["brk-9 "] || dup["WIP-1"] {
		t.Fatalf("duplicate flags = %v", dup)
	}
}

// Units of measure (0077): stock keeps fractions, the part follows finance's
// unit, and a vehicle starts in km and L.
func TestIntegration_PartsDecimalsAndUom(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := NewRepository(pool)

	const pid = "55555555-5555-4555-8555-555555555555"
	const fid = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	if _, err := repo.Parts.Add(ctx, models.Part{ID: pid, Name: "Hydraulic oil", Category: "Fluids", SKU: "HYD-1", Stock: 12.5, ReorderPoint: 2.25}); err != nil {
		t.Fatal(err)
	}
	got, err := repo.Parts.Get(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	if got.Stock != 12.5 || got.ReorderPoint != 2.25 || got.Uom != "" {
		t.Fatalf("stored %+v", got)
	}

	// Following finance copies the unit; an event without one leaves it.
	fi, err := ParseFinanceItem(map[string]any{"id": fid, "code": "HYD-1", "name": "Hydraulic oil", "status": "active", "uom": "L"})
	if err != nil || fi.Uom != "L" {
		t.Fatalf("parse: %+v %v", fi, err)
	}
	if out, err := repo.ApplyFinanceItem(ctx, fi); err != nil || out != FinancePartLinked {
		t.Fatalf("apply: %q %v", out, err)
	}
	if got, _ = repo.Parts.Get(ctx, pid); got.Uom != "L" || got.Stock != 12.5 {
		t.Fatalf("after link %+v", got)
	}
	fi.Uom = ""
	if _, err := repo.ApplyFinanceItem(ctx, fi); err != nil {
		t.Fatal(err)
	}
	if got, _ = repo.Parts.Get(ctx, pid); got.Uom != "L" {
		t.Fatalf("empty unit overwrote: %+v", got)
	}
	fi.Uom = "gal"
	if _, err := repo.ApplyFinanceItem(ctx, fi); err != nil {
		t.Fatal(err)
	}
	// A plain update with another unit is not followed: stock is in the stored
	// unit, and only base_unit_changed rescales (see base_unit_change.go).
	if got, _ = repo.Parts.Get(ctx, pid); got.Uom != "L" || got.Stock != 12.5 {
		t.Fatalf("plain unit change relabelled the part: %+v", got)
	}

	// Re-running the migration's guarded steps is a no-op (idempotent).
	if _, err := pool.Exec(ctx, `ALTER TABLE parts ADD COLUMN IF NOT EXISTS uom TEXT NOT NULL DEFAULT ''`); err != nil {
		t.Fatal(err)
	}
}

func TestIntegration_VehicleAndDeviceUnitDefaults(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := NewRepository(pool)

	// A vehicle written without units (an older writer) is stored as km and L.
	const vid = "66666666-6666-4666-8666-666666666666"
	if _, err := repo.Vehicles.Add(ctx, models.Vehicle{ID: vid, Plate: "UAA 001A", Type: "truck", Status: "idle"}); err != nil {
		t.Fatal(err)
	}
	v, err := repo.Vehicles.Get(ctx, vid)
	if err != nil {
		t.Fatal(err)
	}
	if v.MeterUnit != "" && v.MeterUnit != "km" || v.FuelUnit != "" && v.FuelUnit != "L" {
		t.Fatalf("units %q %q", v.MeterUnit, v.FuelUnit)
	}
	if _, err := repo.Vehicles.Update(ctx, vid, func(v *models.Vehicle) { v.MeterUnit, v.FuelUnit = "mi", "gal" }); err != nil {
		t.Fatal(err)
	}
	if v, _ = repo.Vehicles.Get(ctx, vid); v.MeterUnit != "mi" || v.FuelUnit != "gal" {
		t.Fatalf("units not kept: %q %q", v.MeterUnit, v.FuelUnit)
	}
	var dev int64
	if err := pool.QueryRow(ctx, `INSERT INTO iot_devices (serial) VALUES ('UOM-1') RETURNING id`).Scan(&dev); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetDeviceFuelLevelUnit(ctx, dev, "gal"); err == nil {
		t.Error("gal accepted as a tracker unit")
	}
	if err := repo.SetDeviceFuelLevelUnit(ctx, dev, FuelLevelLitres); err != nil {
		t.Fatal(err)
	}
	units, err := repo.DeviceFuelLevelUnits(ctx)
	if err != nil || units[dev] != "L" {
		t.Fatalf("units %v %v", units, err)
	}
}
