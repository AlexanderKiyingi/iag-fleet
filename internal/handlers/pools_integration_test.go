package handlers

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	platformauth "github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/iag/fleet-tool/backend/internal/ctxkeys"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

// Vehicle pools and availability (0073), end to end against the database:
// the one-open-pool-per-day trigger, the availability answer per team, and the
// trip check with and without a pool or an override.

func callerWith(perms ...string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/", nil)
	c.Set(ctxkeys.Claims, &platformauth.Claims{PrincipalType: platformauth.PrincipalUser, Permissions: perms})
	c.Set(ctxkeys.Permissions, perms)
	c.Set(ctxkeys.UserID, uuid.New())
	return c
}

type poolFixture struct {
	repo                       *store.Repository
	pooledVan, freeVan, inShop string
	driver, pool               string
	day                        string
}

func seedPools(t *testing.T, ctx context.Context, repo *store.Repository) poolFixture {
	t.Helper()
	day := time.Now().UTC().AddDate(0, 0, 3).Format("2006-01-02")
	vehicle := func(plate string) string {
		v, err := repo.Vehicles.Add(ctx, models.Vehicle{ID: uuid.NewString(), Plate: plate, Make: "Toyota", Model: "Hiace",
			Status: "idle", MechStatus: "operational"})
		if err != nil {
			t.Fatalf("seed vehicle %s: %v", plate, err)
		}
		return v.ID
	}
	f := poolFixture{repo: repo, day: day,
		pooledVan: vehicle("UBP 001A"), freeVan: vehicle("UBP 002B"), inShop: vehicle("UBP 003C")}
	d, err := repo.Drivers.Add(ctx, models.Driver{ID: uuid.NewString(), Name: "Pool Driver", PermitExpiry: "2030-01-01"})
	if err != nil {
		t.Fatalf("seed driver: %v", err)
	}
	f.driver = d.ID

	c := callerWith()
	pool := models.VehiclePool{ID: uuid.NewString(), Name: "East vans", Team: "distribution",
		StartsOn: time.Now().UTC().Format("2006-01-02")}
	if err := validatePool(c, &pool); err != nil {
		t.Fatalf("validate pool: %v", err)
	}
	if _, err := repo.VehiclePools.Add(ctx, pool); err != nil {
		t.Fatalf("add pool: %v", err)
	}
	f.pool = pool.ID
	m := models.VehiclePoolMember{ID: uuid.NewString(), PoolID: pool.ID, VehicleID: f.pooledVan}
	if err := validatePoolMember(c, repo, &m); err != nil {
		t.Fatalf("validate member: %v", err)
	}
	if _, err := repo.VehiclePoolMembers.Add(ctx, m); err != nil {
		t.Fatalf("add member: %v", err)
	}
	if _, err := repo.Maintenance.Add(ctx, models.MaintenanceItem{ID: uuid.NewString(), VehicleID: f.inShop,
		Date: day, Status: "in-progress", Type: "Repair"}); err != nil {
		t.Fatalf("seed work order: %v", err)
	}
	return f
}

func availabilityOf(t *testing.T, repo *store.Repository, team, day, vehicleID string) store.VehicleAvailability {
	t.Helper()
	d, _ := time.Parse("2006-01-02", day)
	list, err := repo.VehicleAvailability(context.Background(), team, d, d, vehicleID)
	if err != nil || len(list) != 1 {
		t.Fatalf("availability %s/%s: %v (%d rows)", team, vehicleID, err, len(list))
	}
	return list[0]
}

func TestIntegration_PoolsAndAvailability(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := store.NewRepository(pool)
	f := seedPools(t, ctx, repo)

	// A vehicle sits in one open pool per day.
	other := models.VehiclePool{ID: uuid.NewString(), Name: "Upcountry trucks", Team: "logistics", StartsOn: f.day, Status: "open"}
	if _, err := repo.VehiclePools.Add(ctx, other); err != nil {
		t.Fatalf("add second pool: %v", err)
	}
	clash := models.VehiclePoolMember{ID: uuid.NewString(), PoolID: other.ID, VehicleID: f.pooledVan, StartsOn: f.day}
	if _, err := repo.VehiclePoolMembers.Add(ctx, clash); err == nil {
		t.Fatal("a vehicle went into two open pools on the same day")
	} else if msg, ok := exclusionViolation(err); !ok || msg == "" {
		t.Fatalf("want an exclusion violation naming the pool, got %v", err)
	}

	// Distribution books its own van, not an unpooled one.
	if a := availabilityOf(t, repo, "distribution", f.day, f.pooledVan); !a.Available || a.Pool == nil || a.Pool.Name != "East vans" {
		t.Errorf("distribution/pooled van = %+v, want available in East vans", a)
	}
	if a := availabilityOf(t, repo, "distribution", f.day, f.freeVan); a.Available || a.Blocked[0] != store.ReasonNotInPool {
		t.Errorf("distribution/free van = %+v, want not_in_pool", a)
	}
	// Fleet's own trips use what nobody else holds.
	if a := availabilityOf(t, repo, "fleet", f.day, f.pooledVan); a.Available || a.Blocked[0] != store.ReasonOtherPool {
		t.Errorf("fleet/pooled van = %+v, want in_other_pool", a)
	}
	if a := availabilityOf(t, repo, "fleet", f.day, f.freeVan); !a.Available {
		t.Errorf("fleet/free van = %+v, want available", a)
	}
	if a := availabilityOf(t, repo, "fleet", f.day, f.inShop); a.Available || a.Blocked[0] != store.ReasonInWorkshop {
		t.Errorf("fleet/van in the workshop = %+v, want in_workshop", a)
	}

	// Closing the pool frees its vehicles.
	if _, err := repo.VehiclePools.Update(ctx, f.pool, func(p *models.VehiclePool) { p.Status = "closed" }); err != nil {
		t.Fatalf("close pool: %v", err)
	}
	if a := availabilityOf(t, repo, "fleet", f.day, f.pooledVan); !a.Available {
		t.Errorf("after closing the pool, fleet/pooled van = %+v, want available", a)
	}
	if _, err := repo.VehiclePoolMembers.Add(ctx, clash); err != nil {
		t.Errorf("after closing the first pool the van should join another: %v", err)
	}
}

func TestIntegration_TripVehicleCheck(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := store.NewRepository(pool)
	f := seedPools(t, ctx, repo)
	create := TripBeforeCreate(repo)

	trip := func(vehicle, poolID, override string) *models.Trip {
		return &models.Trip{ID: uuid.NewString(), VehicleID: vehicle, DriverID: f.driver, Date: f.day,
			StartLocation: "Depot", EndLocation: "Jinja", Status: "planned", Kind: "delivery",
			PoolID: poolID, AvailabilityOverride: override}
	}
	refused := func(err error) bool { return errors.Is(err, errVehicleUnavailable) }

	cases := []struct {
		name    string
		perms   []string
		trip    *models.Trip
		refused bool
	}{
		{"distribution books its pooled van", []string{"fleet.add_trip"}, trip(f.pooledVan, f.pool, ""), false},
		{"distribution books a van outside its pool", []string{"fleet.add_trip"}, trip(f.freeVan, f.pool, ""), true},
		{"fleet books a free van", []string{"fleet.add_trip"}, trip(f.freeVan, "", ""), false},
		{"fleet books distribution's van", []string{"fleet.add_trip"}, trip(f.pooledVan, "", ""), true},
		{"fleet books a van in the workshop", []string{"fleet.add_trip"}, trip(f.inShop, "", ""), true},
		{"override without the permission", []string{"fleet.add_trip"}, trip(f.inShop, "", "Urgent: short run"), true},
		{"Fleet planner overrides with a note", []string{"fleet.add_trip", "fleet.override_vehicle_availability"},
			trip(f.inShop, "", "Workshop cleared it for a short run"), false},
		{"a pool booking is never overridden", []string{"fleet.add_trip", "fleet.override_vehicle_availability"},
			trip(f.freeVan, f.pool, "please"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := create(callerWith(tc.perms...), tc.trip)
			if refused(err) != tc.refused {
				t.Fatalf("err = %v, want refused=%v", err, tc.refused)
			}
			if !tc.refused && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}

	// A record of a past trip is not a booking: never checked.
	past := trip(f.inShop, "", "")
	past.Date = time.Now().UTC().AddDate(0, 0, -5).Format("2006-01-02")
	if err := create(callerWith("fleet.add_trip"), past); err != nil {
		t.Errorf("past trip refused: %v", err)
	}
}

func TestIntegration_ReleasingARequestBooksTheTrip(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := store.NewRepository(pool)
	f := seedPools(t, ctx, repo)

	req := models.ServiceRequest{
		ID: uuid.NewString(), RequesterName: "Logistics planner", RequesterDept: "Logistics",
		Purpose: "Deliveries", Destination: "Jinja", FromLocation: "Depot", StartDate: f.day,
		Urgency: "normal", Status: "approved", SourceApp: "logistics", SourceRef: "SHP-2026-0042", TripKind: "delivery",
		AssignedVehicleID: f.freeVan, AssignedDriverID: f.driver,
	}
	if err := validateRequestSource(&req); err != nil {
		t.Fatalf("validate: %v", err)
	}
	created, err := repo.Requests.Add(ctx, req)
	if err != nil {
		t.Fatalf("add request: %v", err)
	}
	tr, err := repo.Trips.Add(ctx, tripForRequest(created))
	if err != nil {
		t.Fatalf("book trip: %v", err)
	}
	if tr.Kind != "delivery" || tr.VehicleID != f.freeVan || tr.Date[:10] != f.day {
		t.Errorf("trip = %+v", tr)
	}
	updated, err := repo.Requests.Update(ctx, created.ID, func(r *models.ServiceRequest) { r.TripID = tr.ID })
	if err != nil || updated.TripID != tr.ID {
		t.Fatalf("link trip: %v (%q)", err, updated.TripID)
	}
	found, total, err := repo.Requests.ListFiltered(ctx, store.ListFilter{Filters: map[string]string{
		"source_app": "logistics", "source_ref": "SHP-2026-0042"}})
	if err != nil || total != 1 || found[0].TripID != tr.ID {
		t.Fatalf("search by source: %v total=%d", err, total)
	}
}
