package store

import (
	"context"
	"fmt"
	"io/fs"
	"regexp"
	"testing"
	"time"

	"github.com/google/uuid"

	fleetdb "github.com/iag/fleet-tool/backend/db"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

// Trips, fuel requests, vehicle work orders and fuel fills carry readable
// numbers (0071), minted by a trigger
// so every create path gets one: the generic POST and /bulk, the telemetry
// trip detector, the fleet-jobs detect-trips job and the admin import.

var (
	tripNoRE      = regexp.MustCompile(`^TRP-\d{4}-\d{6}$`)
	requestNoRE   = regexp.MustCompile(`^FR-\d{4}-\d{6}$`)
	documentYear  = time.Now().UTC().Year()
	migration0071 = "0071_document_numbers.sql"
)

func seedVehicleAndDriver(t *testing.T, ctx context.Context, repo *Repository) (vehicleID, driverID string) {
	t.Helper()
	v, err := repo.Vehicles.Add(ctx, models.Vehicle{ID: uuid.NewString(), Plate: "UAA 001N", Make: "Isuzu", Model: "FVR"})
	if err != nil {
		t.Fatalf("seed vehicle: %v", err)
	}
	d, err := repo.Drivers.Add(ctx, models.Driver{ID: uuid.NewString(), Name: "Numbering Driver", PermitExpiry: "2030-01-01"})
	if err != nil {
		t.Fatalf("seed driver: %v", err)
	}
	return v.ID, d.ID
}

func newTrip(vehicleID, driverID string) models.Trip {
	return models.Trip{
		ID: uuid.NewString(), VehicleID: vehicleID, DriverID: driverID,
		Date: "2026-12-15", StartLocation: "Kampala", EndLocation: "Jinja", Status: "planned",
	}
}

func newFuelRequest(vehicleID string) models.FuelRequest {
	return models.FuelRequest{
		ID: uuid.NewString(), VehicleID: vehicleID, RequesterName: "Ops",
		RequestedLitres: 40, Status: "submitted",
	}
}

func TestIntegration_DocumentNumbersMintedInSequence(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := NewRepository(pool)
	vehicleID, driverID := seedVehicleAndDriver(t, ctx, repo)

	// A number the client sends is ignored.
	spoofed := newTrip(vehicleID, driverID)
	spoofed.TripNo = "TRP-1999-999999"
	first, err := repo.Trips.Add(ctx, spoofed)
	if err != nil {
		t.Fatalf("add trip: %v", err)
	}
	second, err := repo.Trips.Add(ctx, newTrip(vehicleID, driverID))
	if err != nil {
		t.Fatalf("add trip: %v", err)
	}
	// /bulk and the admin import go through BulkAdd / SetAll-style inserts.
	bulk, err := repo.Trips.BulkAdd(ctx, []models.Trip{newTrip(vehicleID, driverID), newTrip(vehicleID, driverID)})
	if err != nil {
		t.Fatalf("bulk add trips: %v", err)
	}

	got := []string{first.TripNo, second.TripNo, bulk[0].TripNo, bulk[1].TripNo}
	for i, no := range got {
		want := fmt.Sprintf("TRP-%d-%06d", documentYear, i+1)
		if no != want {
			t.Errorf("trip %d number = %q, want %q", i, no, want)
		}
		if !tripNoRE.MatchString(no) {
			t.Errorf("trip number %q is not TRP-YEAR-000001", no)
		}
	}

	fr1, err := repo.FuelRequests.Add(ctx, newFuelRequest(vehicleID))
	if err != nil {
		t.Fatalf("add fuel request: %v", err)
	}
	fr2, err := repo.FuelRequests.Add(ctx, newFuelRequest(vehicleID))
	if err != nil {
		t.Fatalf("add fuel request: %v", err)
	}
	if want := fmt.Sprintf("FR-%d-000001", documentYear); fr1.RequestNo != want {
		t.Errorf("first fuel request = %q, want %q", fr1.RequestNo, want)
	}
	if want := fmt.Sprintf("FR-%d-000002", documentYear); fr2.RequestNo != want {
		t.Errorf("second fuel request = %q, want %q", fr2.RequestNo, want)
	}
	if !requestNoRE.MatchString(fr1.RequestNo) {
		t.Errorf("fuel request number %q is not FR-YEAR-000001", fr1.RequestNo)
	}

	// The number survives every kind of update: PUT rewrites every column
	// (here with an empty number), PATCH echoes a stale one.
	replaced, err := repo.Trips.Replace(ctx, first.ID, newTrip(vehicleID, driverID))
	if err != nil {
		t.Fatalf("replace trip: %v", err)
	}
	if replaced.TripNo != first.TripNo {
		t.Errorf("PUT changed the trip number: %q -> %q", first.TripNo, replaced.TripNo)
	}
	patched, err := repo.FuelRequests.Update(ctx, fr1.ID, func(f *models.FuelRequest) {
		f.RequestNo = "FR-2000-000042"
		f.Notes = "edited"
	})
	if err != nil {
		t.Fatalf("update fuel request: %v", err)
	}
	if patched.RequestNo != fr1.RequestNo || patched.Notes != "edited" {
		t.Errorf("update: number %q notes %q, want %q and the edit applied", patched.RequestNo, patched.Notes, fr1.RequestNo)
	}

	// Search can find a record by its number.
	found, total, err := repo.Trips.ListFiltered(ctx, ListFilter{Filters: map[string]string{"trip_no": second.TripNo}})
	if err != nil {
		t.Fatalf("search by trip_no: %v", err)
	}
	if total != 1 || found[0].ID != second.ID {
		t.Errorf("search by %s found %d rows", second.TripNo, total)
	}
}

// Two creates racing each other get different numbers: the counter row lock
// serializes them rather than letting both read the same value.
func TestIntegration_DocumentNumbersConcurrentCreatesDiffer(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := NewRepository(pool)
	vehicleID, driverID := seedVehicleAndDriver(t, ctx, repo)

	const n = 8
	type result struct {
		no  string
		err error
	}
	results := make(chan result, n)
	for i := 0; i < n; i++ {
		go func() {
			trip, err := repo.Trips.Add(ctx, newTrip(vehicleID, driverID))
			results <- result{trip.TripNo, err}
		}()
	}
	seen := map[string]bool{}
	for i := 0; i < n; i++ {
		r := <-results
		if r.err != nil {
			t.Fatalf("concurrent add: %v", r.err)
		}
		if seen[r.no] {
			t.Fatalf("number %q issued twice", r.no)
		}
		seen[r.no] = true
	}
	// Gap-free: exactly 1..n were issued.
	for i := 1; i <= n; i++ {
		if want := fmt.Sprintf("TRP-%d-%06d", documentYear, i); !seen[want] {
			t.Errorf("missing %s; got %v", want, seen)
		}
	}
}

// Rows that existed before 0071 are numbered in creation order within their
// own year, and the counters continue after the backfill.
func TestIntegration_DocumentNumbersBackfill(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := NewRepository(pool)
	vehicleID, driverID := seedVehicleAndDriver(t, ctx, repo)

	// Three trips and two fuel requests, then wind them back to the state
	// before 0071: no number, and created_at spread across two years.
	stamps := []string{"2025-03-01T08:00:00Z", "2025-01-10T08:00:00Z", "2026-02-01T08:00:00Z"}
	trips := make([]models.Trip, len(stamps))
	for i := range stamps {
		tr, err := repo.Trips.Add(ctx, newTrip(vehicleID, driverID))
		if err != nil {
			t.Fatalf("add trip: %v", err)
		}
		trips[i] = tr
	}
	frs := make([]models.FuelRequest, 2)
	for i := range frs {
		fr, err := repo.FuelRequests.Add(ctx, newFuelRequest(vehicleID))
		if err != nil {
			t.Fatalf("add fuel request: %v", err)
		}
		frs[i] = fr
	}

	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	mustExec(`ALTER TABLE trips DISABLE TRIGGER USER`)
	mustExec(`ALTER TABLE fuel_requests DISABLE TRIGGER USER`)
	for i, ts := range stamps {
		mustExec(`UPDATE trips SET trip_no = NULL, created_at = $2::timestamptz WHERE id = $1`, trips[i].ID, ts)
	}
	mustExec(`UPDATE fuel_requests SET request_no = NULL, created_at = '2026-05-01T00:00:00Z' WHERE id = $1`, frs[0].ID)
	mustExec(`UPDATE fuel_requests SET request_no = NULL, created_at = '2026-04-01T00:00:00Z' WHERE id = $1`, frs[1].ID)
	mustExec(`ALTER TABLE trips ENABLE TRIGGER USER`)
	mustExec(`ALTER TABLE fuel_requests ENABLE TRIGGER USER`)
	mustExec(`DELETE FROM fleet_document_counters`)

	// Run 0071 again, exactly as shipped; it is written to be re-runnable.
	body, err := fs.ReadFile(fleetdb.Migrations(), migration0071)
	if err != nil {
		t.Fatalf("read %s: %v", migration0071, err)
	}
	mustExec(string(body))

	wantTrips := []string{"TRP-2025-000002", "TRP-2025-000001", "TRP-2026-000001"}
	for i, tr := range trips {
		got, err := repo.Trips.Get(ctx, tr.ID)
		if err != nil {
			t.Fatalf("get trip: %v", err)
		}
		if got.TripNo != wantTrips[i] {
			t.Errorf("backfilled trip %d = %q, want %q", i, got.TripNo, wantTrips[i])
		}
	}
	wantFRs := []string{"FR-2026-000002", "FR-2026-000001"}
	for i, fr := range frs {
		got, err := repo.FuelRequests.Get(ctx, fr.ID)
		if err != nil {
			t.Fatalf("get fuel request: %v", err)
		}
		if got.RequestNo != wantFRs[i] {
			t.Errorf("backfilled fuel request %d = %q, want %q", i, got.RequestNo, wantFRs[i])
		}
	}

	// The backfill must not have touched updated_at's trigger behaviour or
	// left the counters behind: the next 2026 create continues the series.
	if documentYear == 2026 {
		next, err := repo.Trips.Add(ctx, newTrip(vehicleID, driverID))
		if err != nil {
			t.Fatalf("add after backfill: %v", err)
		}
		if next.TripNo != "TRP-2026-000002" {
			t.Errorf("first trip after backfill = %q, want TRP-2026-000002", next.TripNo)
		}
		nextFR, err := repo.FuelRequests.Add(ctx, newFuelRequest(vehicleID))
		if err != nil {
			t.Fatalf("add fuel request after backfill: %v", err)
		}
		if nextFR.RequestNo != "FR-2026-000003" {
			t.Errorf("first fuel request after backfill = %q, want FR-2026-000003", nextFR.RequestNo)
		}
	}
	var counter int64
	if err := pool.QueryRow(ctx, `SELECT next_value FROM fleet_document_counters WHERE scope = 'trip:2025'`).Scan(&counter); err != nil {
		t.Fatalf("read trip:2025 counter: %v", err)
	}
	if counter != 3 {
		t.Errorf("trip:2025 counter next_value = %d, want 3", counter)
	}
}

// Vehicle work orders (maintenance_items) and fuel fills (fuel_records) get
// VWO- and FL- numbers the same way, and the backfill numbers older rows.
func TestIntegration_DocumentNumbersWorkOrdersAndFuelFills(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := NewRepository(pool)
	vehicleID, driverID := seedVehicleAndDriver(t, ctx, repo)

	newWorkOrder := func() models.MaintenanceItem {
		return models.MaintenanceItem{
			ID: uuid.NewString(), VehicleID: vehicleID, Date: "2026-12-15",
			Type: "service", Service: "Oil change", Status: "open", Priority: "normal",
			WorkOrderNo: "VWO-1999-999999", // ignored
		}
	}
	newFill := func() models.FuelRecord {
		return models.FuelRecord{
			ID: uuid.NewString(), VehicleID: vehicleID, DriverID: driverID, Date: "2026-12-15",
			Litres: 40, UnitPrice: 5000, Total: 200000, Station: "Total Jinja Rd",
		}
	}

	wo1, err := repo.Maintenance.Add(ctx, newWorkOrder())
	if err != nil {
		t.Fatalf("add work order: %v", err)
	}
	wo2, err := repo.Maintenance.Add(ctx, newWorkOrder())
	if err != nil {
		t.Fatalf("add work order: %v", err)
	}
	if want := fmt.Sprintf("VWO-%d-000001", documentYear); wo1.WorkOrderNo != want {
		t.Errorf("first work order = %q, want %q", wo1.WorkOrderNo, want)
	}
	if want := fmt.Sprintf("VWO-%d-000002", documentYear); wo2.WorkOrderNo != want {
		t.Errorf("second work order = %q, want %q", wo2.WorkOrderNo, want)
	}
	fills, err := repo.Fuel.BulkAdd(ctx, []models.FuelRecord{newFill(), newFill()})
	if err != nil {
		t.Fatalf("bulk add fills: %v", err)
	}
	for i, f := range fills {
		if want := fmt.Sprintf("FL-%d-%06d", documentYear, i+1); f.FillNo != want {
			t.Errorf("fill %d = %q, want %q", i, f.FillNo, want)
		}
	}

	// PUT with no number keeps it.
	replaced, err := repo.Maintenance.Replace(ctx, wo1.ID, models.MaintenanceItem{
		ID: wo1.ID, VehicleID: vehicleID, Date: "2026-12-16", Type: "service", Service: "Brakes", Status: "done", Priority: "normal",
	})
	if err != nil {
		t.Fatalf("replace work order: %v", err)
	}
	if replaced.WorkOrderNo != wo1.WorkOrderNo || replaced.Service != "Brakes" {
		t.Errorf("PUT: number %q service %q, want %q and the edit applied", replaced.WorkOrderNo, replaced.Service, wo1.WorkOrderNo)
	}

	// Wind the fills back to before 0071 and re-run it.
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	mustExec(`ALTER TABLE fuel_records DISABLE TRIGGER USER`)
	mustExec(`UPDATE fuel_records SET fill_no = NULL, created_at = '2025-06-01T00:00:00Z' WHERE id = $1`, fills[0].ID)
	mustExec(`UPDATE fuel_records SET fill_no = NULL, created_at = '2025-05-01T00:00:00Z' WHERE id = $1`, fills[1].ID)
	mustExec(`ALTER TABLE fuel_records ENABLE TRIGGER USER`)
	body, err := fs.ReadFile(fleetdb.Migrations(), migration0071)
	if err != nil {
		t.Fatalf("read %s: %v", migration0071, err)
	}
	mustExec(string(body))

	want := []string{"FL-2025-000002", "FL-2025-000001"}
	for i, f := range fills {
		got, err := repo.Fuel.Get(ctx, f.ID)
		if err != nil {
			t.Fatalf("get fill: %v", err)
		}
		if got.FillNo != want[i] {
			t.Errorf("backfilled fill %d = %q, want %q", i, got.FillNo, want[i])
		}
	}
	// Work orders were already numbered: the re-run leaves them alone.
	got, err := repo.Maintenance.Get(ctx, wo2.ID)
	if err != nil {
		t.Fatalf("get work order: %v", err)
	}
	if got.WorkOrderNo != wo2.WorkOrderNo {
		t.Errorf("re-run renumbered work order %q -> %q", wo2.WorkOrderNo, got.WorkOrderNo)
	}
}
