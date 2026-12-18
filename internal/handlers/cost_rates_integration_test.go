package handlers

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"testing"

	platformauth "github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/iag/fleet-tool/backend/internal/ctxkeys"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

func TestValidateCostRate(t *testing.T) {
	good := models.VehicleCostRate{Name: "Vans", PerKm: 1200, StartsOn: "2026-12-01"}
	if err := validateCostRate(nil, nil, &good); err != nil {
		t.Fatalf("good rate: %v", err)
	}
	if good.Currency != "UGX" || good.Status != "open" {
		t.Errorf("defaults: %+v", good)
	}
	for name, bad := range map[string]models.VehicleCostRate{
		"no name":     {PerKm: 1, StartsOn: "2026-12-01"},
		"no amounts":  {Name: "x", StartsOn: "2026-12-01"},
		"negative":    {Name: "x", PerKm: -1, PerDay: 5, StartsOn: "2026-12-01"},
		"no start":    {Name: "x", PerKm: 1},
		"ends before": {Name: "x", PerKm: 1, StartsOn: "2026-12-10", EndsOn: "2026-12-01"},
		"currency":    {Name: "x", PerKm: 1, StartsOn: "2026-12-01", Currency: "shillings"},
		"status":      {Name: "x", PerKm: 1, StartsOn: "2026-12-01", Status: "draft"},
	} {
		if err := validateCostRate(nil, nil, &bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func rateRouter(repo *store.Repository, perms ...string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxkeys.Claims, &platformauth.Claims{PrincipalType: platformauth.PrincipalUser, Name: "Rate Keeper", Permissions: perms})
		c.Set(ctxkeys.Permissions, perms)
		c.Set(ctxkeys.UserID, uuid.New())
		c.Next()
	})
	RegisterCostRates(r.Group("/api"), repo)
	return r
}

func TestIntegration_VehicleCostRatesAndUseReport(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	repo := store.NewRepository(pool)
	ctx := context.Background()

	admin := rateRouter(repo, "fleet.view_vehicle_cost_rate", "fleet.add_vehicle_cost_rate", "fleet.change_vehicle_cost_rate")
	viewer := rateRouter(repo, "fleet.view_vehicle")

	cat, err := repo.VehicleCategories.Add(ctx, models.VehicleCategory{ID: uuid.NewString(), Name: "Trucks", Code: "TRK-T", Active: true})
	if err != nil {
		t.Fatalf("seed category: %v", err)
	}
	vehicle := func(plate, category string) string {
		v, err := repo.Vehicles.Add(ctx, models.Vehicle{ID: uuid.NewString(), Plate: plate, Make: "Isuzu", Model: "FRR",
			Status: "idle", MechStatus: "operational", CategoryID: category})
		if err != nil {
			t.Fatalf("seed vehicle %s: %v", plate, err)
		}
		return v.ID
	}
	truck, van := vehicle("UCR 001A", cat.ID), vehicle("UCR 002B", "")
	d, err := repo.Drivers.Add(ctx, models.Driver{ID: uuid.NewString(), Name: "Rate Driver", PermitExpiry: "2030-01-01"})
	if err != nil {
		t.Fatalf("seed driver: %v", err)
	}

	post := func(body map[string]any) (int, models.VehicleCostRate) {
		w := do(admin, http.MethodPost, "/api/vehicle-cost-rates", body)
		var r models.VehicleCostRate
		_ = json.Unmarshal(w.Body.Bytes(), &r)
		if w.Code >= 300 {
			t.Logf("post %v: %d %s", body["name"], w.Code, w.Body.String())
		}
		return w.Code, r
	}
	if code, _ := post(map[string]any{"name": "Default", "perKm": 1000, "perDay": 20000, "startsOn": "2026-11-01"}); code != http.StatusCreated {
		t.Fatalf("default rate: %d", code)
	}
	code, truckRate := post(map[string]any{"name": "Trucks", "categoryId": cat.ID, "perKm": 3000, "startsOn": "2026-11-01"})
	if code != http.StatusCreated {
		t.Fatalf("truck rate: %d", code)
	}
	// Another open truck rate over the same dates is refused.
	if code, _ := post(map[string]any{"name": "Trucks again", "categoryId": cat.ID, "perKm": 5, "startsOn": "2026-12-01"}); code != http.StatusConflict {
		t.Errorf("overlapping open rate: %d, want 409", code)
	}
	if w := do(viewer, http.MethodGet, "/api/reports/vehicle-use-by-department?from=2026-12-01&to=2026-12-31", nil); w.Code != http.StatusForbidden {
		t.Errorf("report without the rate permission: %d, want 403", w.Code)
	}

	distPool := models.VehiclePool{ID: uuid.NewString(), Name: "Distribution vans", Team: "distribution", StartsOn: "2026-11-01", Status: "open"}
	if _, err := repo.VehiclePools.Add(ctx, distPool); err != nil {
		t.Fatalf("seed pool: %v", err)
	}
	poolTrip := ""
	trip := func(vehicleID, date, dept, status string, km float64) {
		_, err := repo.Trips.Add(ctx, models.Trip{ID: uuid.NewString(), DriverID: d.ID, VehicleID: vehicleID, Date: date,
			StartLocation: "Kampala", EndLocation: "Jinja", DistanceKm: km, Status: status, Department: dept, Kind: "goods",
			PoolID: poolTrip})
		if err != nil {
			t.Fatalf("seed trip: %v", err)
		}
	}
	trip(truck, "2026-12-05", "Production", "completed", 100) // 100 x 3000 = 300,000
	trip(van, "2026-12-06", "Production", "completed", 50)    // 50 x 1000 + 20,000 = 70,000
	trip(van, "2026-12-06", "Production", "completed", 20)    // same van, same day: 20,000 for km, no second day
	trip(van, "2026-12-07", "", "completed", 10)              // 10,000 + 20,000 = 30,000, Not set
	trip(van, "2026-12-08", "Production", "cancelled", 999)   // not charged
	trip(van, "2026-10-08", "Production", "completed", 5)     // outside the window
	poolTrip = distPool.ID
	trip(van, "2026-12-09", "", "completed", 1) // booked from Distribution's pool, no department: 1,000 + 20,000
	poolTrip = ""

	report := func(from, to string) map[string]any {
		w := do(admin, http.MethodGet, "/api/reports/vehicle-use-by-department?from="+from+"&to="+to, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("report: %d %s", w.Code, w.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	out := report("2026-12-01", "2026-12-31")
	rows := out["rows"].([]any)
	if len(rows) != 3 {
		t.Fatalf("rows = %v", rows)
	}
	dist, first, last := rows[0].(map[string]any), rows[1].(map[string]any), rows[2].(map[string]any)
	if dist["department"] != "Distribution" || math.Abs(dist["cost"].(float64)-21000) > 0.01 {
		t.Errorf("pool trip row = %v", dist)
	}
	if first["department"] != "Production" || first["trips"].(float64) != 3 || first["days"].(float64) != 2 ||
		math.Abs(first["cost"].(float64)-390000) > 0.01 {
		t.Errorf("Production row = %v", first)
	}
	if last["department"] != "Not set" || math.Abs(last["cost"].(float64)-30000) > 0.01 {
		t.Errorf("Not set row = %v", last)
	}
	totals := out["totals"].([]any)
	if len(totals) != 1 || math.Abs(totals[0].(map[string]any)["cost"].(float64)-441000) > 0.01 {
		t.Errorf("totals = %v", totals)
	}

	// Closing the truck rate keeps pricing the days it covered.
	if w := do(admin, http.MethodPatch, "/api/vehicle-cost-rates/"+truckRate.ID, map[string]any{"status": "closed"}); w.Code != http.StatusOK {
		t.Fatalf("close rate: %d %s", w.Code, w.Body.String())
	}
	if got := report("2026-12-01", "2026-12-31")["totals"].([]any); math.Abs(got[0].(map[string]any)["cost"].(float64)-441000) > 0.01 {
		t.Errorf("after closing, totals = %v", got)
	}

	// Trips no rate covers are counted apart.
	out = report("2026-10-01", "2026-10-31")
	if un := out["unrated"].(map[string]any); un["trips"].(float64) != 1 || un["km"].(float64) != 5 {
		t.Errorf("unrated = %v", un)
	}
	if w := do(admin, http.MethodGet, "/api/reports/vehicle-use-by-department?from=2025-01-01&to=2026-12-31", nil); w.Code != http.StatusBadRequest {
		t.Errorf("over a year: %d, want 400", w.Code)
	}
}
