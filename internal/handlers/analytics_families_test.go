package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/models"
)

// Hours and kWh never join km and litres in the fleet figures.
func TestAnalyticsKeepsFamiliesApart(t *testing.T) {
	vehicles := []models.Vehicle{
		{ID: "truck", Plate: "T1", Odo: 1100},
		{ID: "tractor", Plate: "TR1", MeterUnit: "h", Odo: 4200},
		{ID: "ev", Plate: "EV1", FuelUnit: "kWh", Odo: 300},
	}
	fuel := []models.FuelRecord{
		{VehicleID: "truck", Date: "2026-12-01", Odo: 1000, Litres: 0, Total: 1},
		{VehicleID: "truck", Date: "2026-12-10", Odo: 1100, Litres: 20, Total: 1},
		{VehicleID: "tractor", Date: "2026-12-01", Odo: 4000, Litres: 50},
		{VehicleID: "tractor", Date: "2026-12-10", Odo: 4200, Litres: 50},
		{VehicleID: "ev", Date: "2026-12-01", Odo: 200, Litres: 0},
		{VehicleID: "ev", Date: "2026-12-10", Odo: 300, Litres: 18},
	}
	k := computeAnalyticsKpis(vehicles, fuel)
	if k.TotalOdo != 1100+300 {
		t.Errorf("TotalOdo = %v, want km only (1400)", k.TotalOdo)
	}
	l, kwh := computeFuelEfficiency(vehicles, fuel)
	if len(l) != 1 || l[0].VehicleID != "truck" || !near(l[0].LPer100km, 20, 0.001) {
		t.Errorf("L/100km list = %+v, want the truck only", l)
	}
	if len(kwh) != 1 || kwh[0].VehicleID != "ev" || !near(kwh[0].KWhPer100km, 18, 0.001) {
		t.Errorf("kWh/100km list = %+v, want the EV only", kwh)
	}
	trips := []models.Trip{
		{VehicleID: "truck", DriverID: "d", DistanceKm: 100, FuelL: 10},
		{VehicleID: "ev", DriverID: "d", DistanceKm: 100, FuelL: 18},
		{VehicleID: "tractor", DriverID: "d", DistanceKm: 5, FuelL: 40},
	}
	scores := computeDriverScores([]models.Driver{{ID: "d", Name: "D"}}, trips, vehicles)
	if len(scores) != 1 || scores[0].Trips != 3 || !near(scores[0].LPer100km, 10, 0.001) {
		t.Errorf("driver score = %+v, want 3 trips and 10 L/100km (truck only)", scores)
	}
}

func TestGetUnitsEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/units", nil)
	(&Platform{}).getUnits(c)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var out struct {
		Meter []unitChoice      `json:"meter"`
		Fuel  []unitChoice      `json:"fuel"`
		Bases map[string]string `json:"bases"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	fam := func(l []unitChoice) map[string]bool {
		m := map[string]bool{}
		for _, u := range l {
			m[u.Family] = true
		}
		return m
	}
	if m := fam(out.Meter); !m["length"] || !m["time"] || len(m) != 2 {
		t.Errorf("meter families: %v", m)
	}
	if m := fam(out.Fuel); !m["volume"] || !m["energy"] || len(m) != 2 {
		t.Errorf("fuel families: %v", m)
	}
	if out.Bases["time"] != "h" || out.Bases["energy"] != "kWh" {
		t.Errorf("bases: %v", out.Bases)
	}
	_ = time.Now
}
