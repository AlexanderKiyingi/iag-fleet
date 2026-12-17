package store

import (
	"context"
	"io/fs"
	"testing"

	"github.com/google/uuid"

	fleetdb "github.com/iag/fleet-tool/backend/db"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

// Trips carry a kind (0072). Empty is filled by a trigger: 'other' on insert,
// the stored kind on update. The backfill marks trips with a proof of delivery
// or a sales order as deliveries.

func kindTrip(vehicleID, driverID, kind string) models.Trip {
	return models.Trip{
		ID: uuid.NewString(), VehicleID: vehicleID, DriverID: driverID, Kind: kind,
		Date: "2026-12-17", StartLocation: "Kampala", EndLocation: "Mukono", Status: "planned",
	}
}

func seedKindRefs(t *testing.T, ctx context.Context, repo *Repository) (string, string) {
	t.Helper()
	v, err := repo.Vehicles.Add(ctx, models.Vehicle{ID: uuid.NewString(), Plate: "UBK 072K", Make: "Toyota", Model: "Hiace"})
	if err != nil {
		t.Fatalf("seed vehicle: %v", err)
	}
	d, err := repo.Drivers.Add(ctx, models.Driver{ID: uuid.NewString(), Name: "Kind Driver", PermitExpiry: "2030-01-01"})
	if err != nil {
		t.Fatalf("seed driver: %v", err)
	}
	return v.ID, d.ID
}

func TestIntegration_TripKindDefaultsAndKeeps(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := NewRepository(pool)
	vehicleID, driverID := seedKindRefs(t, ctx, repo)

	// No kind (the detector, the jobs, the import, an old client) → other.
	plain, err := repo.Trips.Add(ctx, kindTrip(vehicleID, driverID, ""))
	if err != nil {
		t.Fatalf("add trip without kind: %v", err)
	}
	if plain.Kind != "other" {
		t.Errorf("trip without kind = %q, want other", plain.Kind)
	}

	staff, err := repo.Trips.Add(ctx, kindTrip(vehicleID, driverID, "staff"))
	if err != nil {
		t.Fatalf("add staff trip: %v", err)
	}
	if staff.Kind != "staff" {
		t.Errorf("staff trip = %q", staff.Kind)
	}

	// A PUT from a client that does not send kind keeps the stored one.
	replaced, err := repo.Trips.Replace(ctx, staff.ID, kindTrip(vehicleID, driverID, ""))
	if err != nil {
		t.Fatalf("replace trip: %v", err)
	}
	if replaced.Kind != "staff" {
		t.Errorf("PUT without kind changed it: %q", replaced.Kind)
	}

	// An explicit change is kept.
	changed, err := repo.Trips.Update(ctx, staff.ID, func(tr *models.Trip) { tr.Kind = "equipment" })
	if err != nil {
		t.Fatalf("update kind: %v", err)
	}
	if changed.Kind != "equipment" {
		t.Errorf("update kind = %q, want equipment", changed.Kind)
	}

	// The column refuses anything else, even past the API.
	if _, err := repo.Trips.Add(ctx, kindTrip(vehicleID, driverID, "bus")); err == nil {
		t.Errorf("kind bus was stored; the CHECK should refuse it")
	}

	// Search filters on kind.
	found, total, err := repo.Trips.ListFiltered(ctx, ListFilter{Filters: map[string]string{"kind": "equipment"}})
	if err != nil {
		t.Fatalf("search by kind: %v", err)
	}
	if total != 1 || found[0].ID != staff.ID {
		t.Errorf("search kind=equipment found %d rows", total)
	}
}

func TestIntegration_TripKindBackfill(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := NewRepository(pool)
	vehicleID, driverID := seedKindRefs(t, ctx, repo)

	withPOD, err := repo.Trips.Add(ctx, kindTrip(vehicleID, driverID, ""))
	if err != nil {
		t.Fatalf("add trip: %v", err)
	}
	withOrder, err := repo.Trips.Add(ctx, kindTrip(vehicleID, driverID, ""))
	if err != nil {
		t.Fatalf("add trip: %v", err)
	}
	plain, err := repo.Trips.Add(ctx, kindTrip(vehicleID, driverID, ""))
	if err != nil {
		t.Fatalf("add trip: %v", err)
	}
	staff, err := repo.Trips.Add(ctx, kindTrip(vehicleID, driverID, "staff"))
	if err != nil {
		t.Fatalf("add trip: %v", err)
	}

	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	mustExec(`ALTER TABLE trips DISABLE TRIGGER USER`)
	mustExec(`UPDATE trips SET sales_order_ref = 'SO-2026-014' WHERE id = $1`, withOrder.ID)
	mustExec(`UPDATE trips SET sales_order_ref = 'SO-2026-015' WHERE id = $1`, staff.ID)
	mustExec(`ALTER TABLE trips ENABLE TRIGGER USER`)
	mustExec(`ALTER TABLE trip_pods DISABLE TRIGGER USER`)
	mustExec(`INSERT INTO trip_pods (id, trip_id, received_by) VALUES ($1, $2, 'Store keeper')`, uuid.NewString(), withPOD.ID)
	mustExec(`ALTER TABLE trip_pods ENABLE TRIGGER USER`)

	var before string
	if err := pool.QueryRow(ctx, `SELECT updated_at::text FROM trips WHERE id = $1`, plain.ID).Scan(&before); err != nil {
		t.Fatalf("read updated_at: %v", err)
	}

	// Run 0072 again, exactly as shipped.
	body, err := fs.ReadFile(fleetdb.Migrations(), "0072_trip_kinds.sql")
	if err != nil {
		t.Fatalf("read 0072: %v", err)
	}
	mustExec(string(body))

	want := map[string]string{
		withPOD.ID:   "delivery",
		withOrder.ID: "delivery",
		plain.ID:     "other",
		staff.ID:     "staff", // a person's choice is never overridden
	}
	for id, kind := range want {
		got, err := repo.Trips.Get(ctx, id)
		if err != nil {
			t.Fatalf("get trip: %v", err)
		}
		if got.Kind != kind {
			t.Errorf("trip kind = %q, want %q", got.Kind, kind)
		}
	}

	var after string
	if err := pool.QueryRow(ctx, `SELECT updated_at::text FROM trips WHERE id = $1`, plain.ID).Scan(&after); err != nil {
		t.Fatalf("read updated_at: %v", err)
	}
	if after != before {
		t.Errorf("backfill moved updated_at: %s -> %s", before, after)
	}
}
