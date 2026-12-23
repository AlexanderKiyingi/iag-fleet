package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/iag/fleet-tool/backend/internal/config"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

func entryCtx(method, path string, body any, id string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	raw, _ := json.Marshal(body)
	c.Request = httptest.NewRequest(method, path, bytes.NewReader(raw))
	c.Request.Header.Set("Content-Type", "application/json")
	if id != "" {
		c.Params = gin.Params{{Key: "id", Value: id}}
	}
	return c, w
}

// Service odometer and trip readings typed in miles are stored in km; an
// unknown unit is a 400 and writes nothing.
func TestIntegration_EntryUnitsOnServiceAndTrip(t *testing.T) {
	pool, cleanup := testdb.Pool(t)
	defer cleanup()
	repo := store.NewRepository(pool)
	ctx := context.Background()

	v, err := repo.Vehicles.Add(ctx, remediationVehicle("ZZ UNITS 1"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := repo.Drivers.Add(ctx, models.Driver{ID: uuid.NewString(), Name: "Units Driver", PermitExpiry: "2030-01-01"})
	if err != nil {
		t.Fatal(err)
	}

	mx := &Resource[models.MaintenanceItem, *models.MaintenanceItem]{
		Repo: repo, Collection: repo.Maintenance, Entity: "maintenance_item", IDPrefix: "MX",
		EntryUnits:   []EntryUnitSpec{OdoEntryUnits("odo")}, // as router.go
		BeforeCreate: MaintenanceUnitsHook(repo), BeforeUpdate: MaintenanceUnitsHook(repo),
	}
	body := map[string]any{"vehicleId": v.ID, "date": "2026-12-01", "type": "Routine", "service": "Oil",
		"status": "Scheduled", "priority": "Normal", "workshop": "Yard", "odo": 100, "odoUnit": "mi"}
	c, w := entryCtx(http.MethodPost, "/api/maintenance", body, "")
	mx.create(c)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var made models.MaintenanceItem
	_ = json.Unmarshal(w.Body.Bytes(), &made)
	if !near(made.Odo, 160.9, 0.06) {
		t.Errorf("stored odo = %v km, want 160.9", made.Odo)
	}
	c, w = entryCtx(http.MethodPatch, "/api/maintenance/"+made.ID, map[string]any{"odo": 200, "odoUnit": "mi"}, made.ID)
	mx.patch(c)
	got, _ := repo.Maintenance.Get(ctx, made.ID)
	if w.Code != http.StatusOK || !near(got.Odo, 321.9, 0.06) {
		t.Errorf("patch: %d odo %v want 321.9 (%s)", w.Code, got.Odo, w.Body.String())
	}
	c, w = entryCtx(http.MethodPatch, "/api/maintenance/"+made.ID, map[string]any{"odo": 5, "odoUnit": "L"}, made.ID)
	mx.patch(c)
	if w.Code != http.StatusBadRequest {
		t.Errorf("bad unit: %d, want 400", w.Code)
	}
	if again, _ := repo.Maintenance.Get(ctx, made.ID); !near(again.Odo, 321.9, 0.06) {
		t.Errorf("a refused unit still wrote: %v", again.Odo)
	}
	// A PATCH naming a unit but no reading must not rescale the stored km.
	c, w = entryCtx(http.MethodPatch, "/api/maintenance/"+made.ID, map[string]any{"workshop": "Bay 2", "odoUnit": "mi"}, made.ID)
	mx.patch(c)
	if again, _ := repo.Maintenance.Get(ctx, made.ID); w.Code != http.StatusOK || !near(again.Odo, 321.9, 0.06) {
		t.Errorf("unit-only patch: %d odo %v, want 321.9 unchanged (%s)", w.Code, again.Odo, w.Body.String())
	}

	tr := &Resource[models.Trip, *models.Trip]{
		Repo: repo, Collection: repo.Trips, Entity: "trip", IDPrefix: "TRP",
		EntryUnits:   []EntryUnitSpec{OdoEntryUnits("odometerStart", "odometerEnd")}, // as router.go
		BeforeCreate: TripBeforeCreate(repo), BeforeUpdate: TripBeforeUpdate(repo),
	}
	c, w = entryCtx(http.MethodPost, "/api/trips", map[string]any{"vehicleId": v.ID, "driverId": d.ID,
		"date": "2026-12-02", "status": "completed", "odometerStart": 1000, "odometerEnd": 1010, "odoUnit": "mi"}, "")
	tr.create(c)
	if w.Code != http.StatusCreated {
		t.Fatalf("trip create: %d %s", w.Code, w.Body.String())
	}
	var trip models.Trip
	_ = json.Unmarshal(w.Body.Bytes(), &trip)
	if trip.OdometerStart == nil || trip.OdometerEnd == nil || !near(*trip.OdometerStart, 1609.3, 0.06) || !near(*trip.OdometerEnd, 1625.4, 0.06) {
		t.Errorf("trip odometers = %v %v km", trip.OdometerStart, trip.OdometerEnd)
	}
	// Correcting only the end reading, in miles, converts that reading alone;
	// the stored start (already km) must not be converted a second time.
	c, w = entryCtx(http.MethodPatch, "/api/trips/"+trip.ID, map[string]any{"odometerEnd": 1020, "odoUnit": "mi"}, trip.ID)
	tr.patch(c)
	if got, _ := repo.Trips.Get(ctx, trip.ID); w.Code != http.StatusOK || got.OdometerStart == nil || got.OdometerEnd == nil ||
		!near(*got.OdometerStart, 1609.3, 0.06) || !near(*got.OdometerEnd, 1641.5, 0.06) {
		t.Errorf("end-only patch: %d start %v end %v, want 1609.3 / 1641.5 (%s)", w.Code, got.OdometerStart, got.OdometerEnd, w.Body.String())
	}

	// PM last-service reading typed in miles: stored km, next due computed in km.
	pmh := &PMSchedules{Repo: repo}
	pm := &Resource[models.PMSchedule, *models.PMSchedule]{
		Repo: repo, Collection: repo.PMSchedules, Entity: "pm_schedule", IDPrefix: "PM",
		EntryUnits:   []EntryUnitSpec{OdoEntryUnits("lastServiceOdo")}, // as pm.go
		BeforeCreate: pmh.validateAndRecompute, BeforeUpdate: pmh.validateAndRecompute,
	}
	c, w = entryCtx(http.MethodPost, "/api/pm-schedules", map[string]any{"vehicleId": v.ID, "name": "Oil 5000",
		"serviceType": models.PMServiceTypes[0], "intervalKm": 5000, "lastServiceOdo": 100, "odoUnit": "mi", "active": true}, "")
	pm.create(c)
	if w.Code != http.StatusCreated {
		t.Fatalf("pm create: %d %s", w.Code, w.Body.String())
	}
	var sched models.PMSchedule
	_ = json.Unmarshal(w.Body.Bytes(), &sched)
	if sched.LastServiceOdo == nil || !near(*sched.LastServiceOdo, 160.9, 0.06) || sched.NextDueKm == nil || !near(*sched.NextDueKm, 5160.9, 0.06) {
		t.Errorf("pm last/next = %v / %v, want 160.9 / 5160.9 km", sched.LastServiceOdo, sched.NextDueKm)
	}
	c, w = entryCtx(http.MethodPatch, "/api/pm-schedules/"+sched.ID, map[string]any{"notes": "x", "odoUnit": "mi"}, sched.ID)
	pm.patch(c)
	if got, _ := repo.PMSchedules.Get(ctx, sched.ID); w.Code != http.StatusOK || got.LastServiceOdo == nil || !near(*got.LastServiceOdo, 160.9, 0.06) {
		t.Errorf("pm unit-only patch: %d last %v, want 160.9 unchanged (%s)", w.Code, got.LastServiceOdo, w.Body.String())
	}

	fr := NewFuelRequests(repo, nil, nil, nil, config.Config{})
	c, w = entryCtx(http.MethodPost, "/api/fuel-requests", map[string]any{"vehicleId": v.ID, "requesterName": "T",
		"requestedLitres": 10, "unit": "gal", "odo": 30000, "odoUnit": "mi"}, "")
	fr.inner.create(c)
	if w.Code != http.StatusCreated {
		t.Fatalf("fuel request create: %d %s", w.Code, w.Body.String())
	}
	var req models.FuelRequest
	_ = json.Unmarshal(w.Body.Bytes(), &req)
	if !near(req.RequestedLitres, 37.854, 0.0006) {
		t.Errorf("requested litres = %v, want 37.854", req.RequestedLitres)
	}
	if !near(req.Odo, 48280.3, 0.1) {
		t.Errorf("odo = %v km, want 48280.3 (30000 mi)", req.Odo)
	}
	c, w = entryCtx(http.MethodPost, "/api/fuel-requests", map[string]any{"vehicleId": v.ID, "requesterName": "T",
		"requestedLitres": 10, "unit": "kg", "odo": 50000}, "")
	fr.inner.create(c)
	if w.Code != http.StatusBadRequest {
		t.Errorf("fuel request bad unit: %d, want 400", w.Code)
	}

	// A new request must carry the vehicle's current reading.
	c, w = entryCtx(http.MethodPost, "/api/fuel-requests", map[string]any{"vehicleId": v.ID, "requesterName": "T",
		"requestedLitres": 10}, "")
	fr.inner.create(c)
	if w.Code != http.StatusBadRequest {
		t.Errorf("fuel request without odo: %d, want 400", w.Code)
	}

	// Odometers only go up: below an earlier day's fill-up is refused, at or
	// above it is fine.
	if _, err := repo.Fuel.Add(ctx, models.FuelRecord{ID: uuid.NewString(), VehicleID: v.ID, Date: "2026-01-05",
		Litres: 20, UnitPrice: 5000, Total: 100000, Station: "Yard", Odo: 60000}); err != nil {
		t.Fatal(err)
	}
	c, w = entryCtx(http.MethodPost, "/api/fuel-requests", map[string]any{"vehicleId": v.ID, "requesterName": "T",
		"requestedLitres": 10, "odo": 59000}, "")
	fr.inner.create(c)
	if w.Code != http.StatusBadRequest {
		t.Errorf("fuel request below an earlier fill-up: %d, want 400 (%s)", w.Code, w.Body.String())
	}
	c, w = entryCtx(http.MethodPost, "/api/fuel-requests", map[string]any{"vehicleId": v.ID, "requesterName": "T",
		"requestedLitres": 10, "odo": 60500}, "")
	fr.inner.create(c)
	if w.Code != http.StatusCreated {
		t.Errorf("fuel request above the last fill-up: %d %s", w.Code, w.Body.String())
	}
}

// A PATCH carrying an entry unit looks up the record's vehicle (unitsIfTyped):
// on an hour-meter vehicle minutes become hours and miles are refused, and the
// refusal writes nothing. Same for the bulk PATCH path.
func TestIntegration_PatchEntryUnitsFollowVehicleFamily(t *testing.T) {
	pool, cleanup := testdb.Pool(t)
	defer cleanup()
	repo := store.NewRepository(pool)
	ctx := context.Background()

	hv := remediationVehicle("ZZ HOURS 1")
	hv.MeterUnit = "h"
	v, err := repo.Vehicles.Add(ctx, hv)
	if err != nil {
		t.Fatal(err)
	}
	mx := &Resource[models.MaintenanceItem, *models.MaintenanceItem]{
		Repo: repo, Collection: repo.Maintenance, Entity: "maintenance_item", IDPrefix: "MX",
		EntryUnits:   []EntryUnitSpec{OdoEntryUnits("odo")}, // as router.go
		BeforeCreate: MaintenanceUnitsHook(repo), BeforeUpdate: MaintenanceUnitsHook(repo),
	}
	c, w := entryCtx(http.MethodPost, "/api/maintenance", map[string]any{"vehicleId": v.ID, "date": "2026-12-01", "type": "Routine",
		"service": "Oil", "status": "Scheduled", "priority": "Normal", "workshop": "Yard", "odo": 100}, "")
	mx.create(c)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var made models.MaintenanceItem
	_ = json.Unmarshal(w.Body.Bytes(), &made)

	c, w = entryCtx(http.MethodPatch, "/api/maintenance/"+made.ID, map[string]any{"odo": 90, "odoUnit": "min"}, made.ID)
	mx.patch(c)
	if got, _ := repo.Maintenance.Get(ctx, made.ID); w.Code != http.StatusOK || !near(got.Odo, 1.5, 0.001) {
		t.Fatalf("90 min on an hour meter: %d odo %v, want 1.5 h (%s)", w.Code, got.Odo, w.Body.String())
	}
	c, w = entryCtx(http.MethodPatch, "/api/maintenance/"+made.ID, map[string]any{"odo": 5, "odoUnit": "mi"}, made.ID)
	mx.patch(c)
	if got, _ := repo.Maintenance.Get(ctx, made.ID); w.Code != http.StatusBadRequest || !near(got.Odo, 1.5, 0.001) {
		t.Fatalf("miles on an hour meter: %d odo %v, want 400 and 1.5 unchanged (%s)", w.Code, got.Odo, w.Body.String())
	}
	c, w = entryCtx(http.MethodPatch, "/api/maintenance/bulk", map[string]any{"ids": []string{made.ID}, "patch": map[string]any{"odo": 5, "odoUnit": "mi"}}, "")
	mx.bulkPatch(c)
	if got, _ := repo.Maintenance.Get(ctx, made.ID); w.Code != http.StatusBadRequest || !near(got.Odo, 1.5, 0.001) {
		t.Fatalf("bulk miles on an hour meter: %d odo %v, want 400 and 1.5 unchanged (%s)", w.Code, got.Odo, w.Body.String())
	}
}
