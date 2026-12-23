package handlers

import (
	"encoding/json"
	"net/http"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/cache"
	fuelmetrics "github.com/iag/fleet-tool/backend/internal/fuel"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
)

// Analytics owns the /api/analytics/summary aggregator. Mirrors the shape
// the /analytics page used to derive client-side from the full vehicle /
// fuel / driver / trip / request / compliance lists. Putting the math in
// the backend keeps the page snappy as the dataset grows past a few k
// fuel rows (the client-side O(n²) groupings start to bite around there).
type Analytics struct {
	Repo  *store.Repository
	Cache cache.Cache
	TTL   time.Duration
}

func (a *Analytics) Register(rg *gin.RouterGroup) {
	rg.GET("/analytics/summary", auth.RequireAnyFleetView(), a.summary)
}

// ────────────────────── Response shape ──────────────────────────────

type analyticsKpis struct {
	VehiclesTotal int     `json:"vehiclesTotal"`
	Moving        int     `json:"moving"`
	UtilPct       int     `json:"utilPct"`
	TotalOdo      float64 `json:"totalOdo"`
	// Cost/km uses fuel_records ODO deltas over the last 30 days (see fuel.ComputeCostMetrics).
	// Cost/t-km divides by the configured payload-tonne heuristic (default 8 t).
	CostPerKm  int     `json:"costPerKm"`
	CostPerTKm int     `json:"costPerTKm"`
	FuelCost30d float64 `json:"fuelCost30d"`
}

type analyticsDayBucket struct {
	Date string  `json:"date"` // YYYY-MM-DD
	UGX  float64 `json:"ugx"`
}

type analyticsDriverScore struct {
	DriverID    string  `json:"driverId"`
	Name        string  `json:"name"`
	Trips       int     `json:"trips"`
	LPer100km   float64 `json:"lPer100km"`   // 0 when no fuel/distance recorded
	SafetyScore float64 `json:"safetyScore"`
}

type analyticsFuelEff struct {
	VehicleID string  `json:"vehicleId"`
	Plate     string  `json:"plate"`
	LPer100km float64 `json:"lPer100km"`
}

// analyticsEnergyEff is the electric counterpart of analyticsFuelEff: kWh per
// 100 km for vehicles with an odometer and a battery. Litres and kWh are never
// added together or ranked on one list.
type analyticsEnergyEff struct {
	VehicleID   string  `json:"vehicleId"`
	Plate       string  `json:"plate"`
	KWhPer100km float64 `json:"kWhPer100km"`
}

type analyticsDeptCount struct {
	Department string `json:"department"`
	Count      int    `json:"count"`
}

type analyticsCompliance struct {
	Valid   int `json:"valid"`
	Expiring int `json:"expiring"`
	AtRisk  int `json:"atRisk"`
}

type analyticsSummary struct {
	GeneratedAt    string                 `json:"generatedAt"`
	Kpis           analyticsKpis          `json:"kpis"`
	Daily14d       []analyticsDayBucket   `json:"daily14d"`
	DriverScores   []analyticsDriverScore `json:"driverScores"`
	FuelEfficiency []analyticsFuelEff     `json:"fuelEfficiency"`
	// EnergyEfficiency lists electric vehicles (kWh/100 km), apart from
	// FuelEfficiency (L/100 km). Hour-meter vehicles appear on neither.
	EnergyEfficiency []analyticsEnergyEff `json:"energyEfficiency"`
	RequestsByDept []analyticsDeptCount   `json:"requestsByDept"`
	Compliance     analyticsCompliance    `json:"compliance"`
}

// ────────────────────── Handler ─────────────────────────────────────

func (a *Analytics) summary(c *gin.Context) {
	ctx := c.Request.Context()

	if a.Cache != nil && a.TTL > 0 {
		if blob, ok, _ := a.Cache.Get(ctx, cache.KeyAnalytics); ok && len(blob) > 0 {
			c.Data(http.StatusOK, "application/json", blob)
			return
		}
	}

	vehicles, err := a.Repo.Vehicles.List(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	drivers, err := a.Repo.Drivers.List(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	trips, err := a.Repo.Trips.List(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	fuel, err := a.Repo.Fuel.List(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	requests, err := a.Repo.Requests.List(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	compliance, err := a.Repo.Compliance.List(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	out := analyticsSummary{GeneratedAt: nowISO()}
	out.Kpis = computeAnalyticsKpis(vehicles, fuel)
	out.Daily14d = computeDaily14d(fuel)
	out.DriverScores = computeDriverScores(drivers, trips, vehicles)
	out.FuelEfficiency, out.EnergyEfficiency = computeFuelEfficiency(vehicles, fuel)
	out.RequestsByDept = computeRequestsByDept(requests)
	out.Compliance = computeComplianceHealth(compliance)

	blob, err := json.Marshal(out)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if a.Cache != nil && a.TTL > 0 {
		_ = a.Cache.Set(ctx, cache.KeyAnalytics, blob, a.TTL)
	}
	c.Data(http.StatusOK, "application/json", blob)
}

// ────────────────────── Aggregation helpers ─────────────────────────

func computeAnalyticsKpis(vehicles []models.Vehicle, fuel []models.FuelRecord) analyticsKpis {
	k := analyticsKpis{VehiclesTotal: len(vehicles)}
	for _, v := range vehicles {
		// Kilometres only: an hour meter's hours never add to the fleet's km.
		if v.TracksDistance() {
		k.TotalOdo += v.Odo
		}
		if v.Status == "moving" {
			k.Moving++
		}
	}
	if len(vehicles) > 0 {
		k.UtilPct = int((float64(k.Moving) / float64(len(vehicles))) * 100.0)
	}

	cutoff := fuelmetrics.CutoffDaysAgo(30)
	metrics := fuelmetrics.ComputeCostMetricsFor(fuel, cutoff, fuelmetrics.DefaultPayloadTonnes, odometerVehicles(vehicles))
	k.FuelCost30d = metrics.TotalCost
	k.CostPerKm = metrics.CostPerKm
	k.CostPerTKm = metrics.CostPerTKm
	return k
}

func computeDaily14d(fuel []models.FuelRecord) []analyticsDayBucket {
	out := make([]analyticsDayBucket, 14)
	now := time.Now().UTC()
	idx := make(map[string]int, 14)
	for i := range out {
		d := now.AddDate(0, 0, -(13 - i)).Format("2006-01-02")
		out[i] = analyticsDayBucket{Date: d}
		idx[d] = i
	}
	for _, f := range fuel {
		if i, ok := idx[f.Date]; ok {
			out[i].UGX += f.Total
		}
	}
	return out
}

func computeDriverScores(drivers []models.Driver, trips []models.Trip, vehicles []models.Vehicle) []analyticsDriverScore {
	// L/100 km needs km and litres: trips on hour-meter or electric vehicles
	// are left out of it.
	litresPerKm := make(map[string]bool, len(vehicles))
	for _, v := range vehicles {
		litresPerKm[v.ID] = v.TracksDistance() && v.BurnsVolume()
	}
	type agg struct {
		trips     int
		distance  float64
		fuel      float64
	}
	byDriver := make(map[string]*agg, len(drivers))
	for _, t := range trips {
		a := byDriver[t.DriverID]
		if a == nil {
			a = &agg{}
			byDriver[t.DriverID] = a
		}
		a.trips++
		if ok, known := litresPerKm[t.VehicleID]; known && !ok {
			continue
		}
		a.distance += t.DistanceKm
		a.fuel += t.FuelL
	}
	out := make([]analyticsDriverScore, 0, len(drivers))
	for _, d := range drivers {
		// External (transporter) drivers are ranked separately — match the
		// frontend's existing exclusion so the leaderboard stays IAG-only.
		if d.External {
			continue
		}
		a := byDriver[d.ID]
		score := analyticsDriverScore{
			DriverID:    d.ID,
			Name:        d.Name,
			SafetyScore: d.SafetyScore,
		}
		if a != nil {
			score.Trips = a.trips
			if a.distance > 0 {
				// L/100km, rounded to one decimal at format time.
				score.LPer100km = a.fuel / a.distance * 100
			}
		}
		out = append(out, score)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].SafetyScore > out[j].SafetyScore })
	return out
}

func computeFuelEfficiency(vehicles []models.Vehicle, fuel []models.FuelRecord) ([]analyticsFuelEff, []analyticsEnergyEff) {
	// Per-vehicle totals: sum litres, track first/last ODO seen. Sort by
	// date first so first/last reflect chronological ordering rather than
	// insertion order.
	sort.SliceStable(fuel, func(i, j int) bool { return fuel[i].Date < fuel[j].Date })

	type windowF struct {
		litres   float64
		first    float64
		last     float64
		hasFirst bool
	}
	byVeh := make(map[string]*windowF)
	for _, f := range fuel {
		w := byVeh[f.VehicleID]
		if w == nil {
			w = &windowF{}
			byVeh[f.VehicleID] = w
		}
		w.litres += f.Litres
		if f.Odo > 0 {
			if !w.hasFirst {
				w.first = f.Odo
				w.hasFirst = true
			}
			w.last = f.Odo
		}
	}
	byID := make(map[string]models.Vehicle, len(vehicles))
	for _, v := range vehicles {
		byID[v.ID] = v
	}
	out := make([]analyticsFuelEff, 0, len(byVeh))
	energy := []analyticsEnergyEff{}
	for vid, w := range byVeh {
		veh, ok := byID[vid]
		if !ok {
			continue // orphan — vehicle was deleted but fuel rows survive
		}
		if !veh.TracksDistance() {
			continue // an hour meter has no km to divide by
		}
		if !w.hasFirst || w.last <= w.first {
			continue // not enough ODO data to compute efficiency
		}
		km := w.last - w.first
		if veh.BurnsVolume() {
			out = append(out, analyticsFuelEff{VehicleID: vid, Plate: veh.Plate, LPer100km: w.litres / km * 100})
		} else {
			energy = append(energy, analyticsEnergyEff{VehicleID: vid, Plate: veh.Plate, KWhPer100km: w.litres / km * 100})
		}
	}
	// Worst → best: highest L/100km first, so operators see thirstiest
	// vehicles at the top of the bar chart.
	sort.SliceStable(out, func(i, j int) bool { return out[i].LPer100km > out[j].LPer100km })
	sort.SliceStable(energy, func(i, j int) bool { return energy[i].KWhPer100km > energy[j].KWhPer100km })
	return out, energy
}

func computeRequestsByDept(requests []models.ServiceRequest) []analyticsDeptCount {
	counts := make(map[string]int)
	for _, r := range requests {
		counts[r.RequesterDept]++
	}
	out := make([]analyticsDeptCount, 0, len(counts))
	for dept, n := range counts {
		out = append(out, analyticsDeptCount{Department: dept, Count: n})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Count > out[j].Count })
	return out
}

func computeComplianceHealth(items []models.ComplianceItem) analyticsCompliance {
	var c analyticsCompliance
	for _, it := range items {
		switch it.Status {
		case "valid":
			c.Valid++
		case "expiring":
			c.Expiring++
		case "expired", "missing":
			c.AtRisk++
		}
	}
	return c
}

// odometerVehicles answers "does this vehicle read distance?" for the totals
// that are in km. A vehicle id that is not found (deleted vehicle) counts as
// yes, as before.
func odometerVehicles(vehicles []models.Vehicle) func(string) bool {
	hours := make(map[string]bool, len(vehicles))
	for _, v := range vehicles {
		if !v.TracksDistance() {
			hours[v.ID] = true
		}
	}
	return func(id string) bool { return !hours[id] }
}
