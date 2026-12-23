package fuel

import (
	"testing"

	"github.com/iag/fleet-tool/backend/internal/models"
)

func TestCostMetricsLeaveHourMetersOut(t *testing.T) {
	recs := []models.FuelRecord{
		{VehicleID: "truck", Date: "2026-12-01", Odo: 1000, Total: 100},
		{VehicleID: "truck", Date: "2026-12-10", Odo: 1100, Total: 100},
		// An hour meter's readings (hours) must not become kilometres.
		{VehicleID: "tractor", Date: "2026-12-01", Odo: 500, Total: 1000},
		{VehicleID: "tractor", Date: "2026-12-10", Odo: 600, Total: 1000},
	}
	all := ComputeCostMetrics(recs, "", 8)
	if all.TotalKm != 200 {
		t.Fatalf("without a filter every reading counts: %v", all.TotalKm)
	}
	m := ComputeCostMetricsFor(recs, "", 8, func(id string) bool { return id != "tractor" })
	if m.TotalKm != 100 {
		t.Errorf("TotalKm = %v, want 100 (truck only)", m.TotalKm)
	}
	if m.TotalCost != 2200 {
		t.Errorf("TotalCost = %v, want all spend 2200", m.TotalCost)
	}
	if m.CostPerKm != 2 { // 200 UGX of truck fuel over 100 km
		t.Errorf("CostPerKm = %v, want 2", m.CostPerKm)
	}
}

func TestAnomalyContextForVehicle(t *testing.T) {
	var c AnomalyContext
	c.AvgKmPerLitre, c.AvgKmPerLitreSamples = 8, 5
	c.ForVehicle(models.Vehicle{MeterUnit: "km", FuelUnit: "kWh"})
	if !c.NoEfficiency || c.AvgKmPerLitreSamples != 0 || !c.NoPriceCheck || c.FuelUnit != "kWh" {
		t.Errorf("electric: %+v", c)
	}
	c = AnomalyContext{AvgKmPerLitre: 8, AvgKmPerLitreSamples: 5}
	c.ForVehicle(models.Vehicle{MeterUnit: "h", FuelUnit: "L"})
	if !c.NoEfficiency || c.NoPriceCheck {
		t.Errorf("hour meter: %+v", c)
	}
	c = AnomalyContext{AvgKmPerLitre: 8, AvgKmPerLitreSamples: 5}
	c.ForVehicle(models.Vehicle{})
	if c.NoEfficiency || c.AvgKmPerLitreSamples != 5 || c.FuelUnit != "L" {
		t.Errorf("default vehicle must be unchanged: %+v", c)
	}
}
