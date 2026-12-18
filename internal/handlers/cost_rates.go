package handlers

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
)

// Charging departments for vehicle use (0075).
//
// Fleet keeps rates per vehicle category (and one default) and prices each
// trip as distance x per km + days x per day. The report groups the priced
// trips by the trip's department, so Finance and each department can see what
// their use of Fleet's vehicles cost. Nothing is posted to Finance from here.

var errInvalidCostRate = errors.New("invalid vehicle rate")

// RegisterCostRates wires the rates and the use-by-department report.
func RegisterCostRates(api *gin.RouterGroup, repo *store.Repository) {
	(&Resource[models.VehicleCostRate, *models.VehicleCostRate]{
		Repo: repo, Collection: repo.VehicleCostRates, Entity: "vehicle_cost_rate", IDPrefix: "VCR",
		BeforeCreate: func(c *gin.Context, r *models.VehicleCostRate) error { return validateCostRate(c, repo, r) },
		BeforeUpdate: func(c *gin.Context, r *models.VehicleCostRate) error { return validateCostRate(c, repo, r) },
	}).Register(api, "/vehicle-cost-rates")

	api.GET("/reports/vehicle-use-by-department",
		auth.RequirePerm("view_vehicle_cost_rate"),
		func(c *gin.Context) { vehicleUseByDepartment(c, repo) })
}

func validateCostRate(c *gin.Context, repo *store.Repository, r *models.VehicleCostRate) error {
	r.Name = strings.TrimSpace(r.Name)
	r.CategoryID = strings.TrimSpace(r.CategoryID)
	r.Currency = strings.ToUpper(strings.TrimSpace(r.Currency))
	if r.Currency == "" {
		r.Currency = "UGX"
	}
	r.Status = strings.ToLower(strings.TrimSpace(r.Status))
	if r.Status == "" {
		r.Status = "open"
	}
	switch {
	case r.Name == "":
		return fmt.Errorf("%w: name — a rate needs a name", errInvalidCostRate)
	case len(r.Currency) != 3:
		return fmt.Errorf("%w: currency must be a three-letter code such as UGX", errInvalidCostRate)
	case r.PerKm < 0 || r.PerDay < 0 || math.IsNaN(r.PerKm) || math.IsNaN(r.PerDay):
		return fmt.Errorf("%w: rates cannot be negative", errInvalidCostRate)
	case r.PerKm == 0 && r.PerDay == 0:
		return fmt.Errorf("%w: give a rate per km, per day, or both", errInvalidCostRate)
	case r.Status != "open" && r.Status != "closed":
		return fmt.Errorf("%w: status must be open or closed", errInvalidCostRate)
	case r.StartsOn == "":
		return fmt.Errorf("%w: startsOn — a rate needs a start date", errInvalidCostRate)
	case r.EndsOn != "" && r.EndsOn < r.StartsOn:
		return fmt.Errorf("%w: endsOn is before startsOn", errInvalidCostRate)
	}
	if r.CategoryID != "" && c != nil && repo != nil {
		if _, err := repo.VehicleCategories.Get(c.Request.Context(), r.CategoryID); err != nil {
			return fmt.Errorf("%w: vehicle category not found", errInvalidCostRate)
		}
	}
	return nil
}

type vehicleUseTotal struct {
	Currency string  `json:"currency"`
	Trips    int64   `json:"trips"`
	Km       float64 `json:"km"`
	Days     int64   `json:"days"`
	Cost     float64 `json:"cost"`
}

// GET /api/reports/vehicle-use-by-department?from=&to=
//
// from/to: dates, default this month to today; at most 366 days apart.
func vehicleUseByDepartment(c *gin.Context, repo *store.Repository) {
	now := time.Now().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	from, err := time.Parse(dateLayout, c.DefaultQuery("from", monthStart.Format(dateLayout)))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "from must be a date (YYYY-MM-DD)"})
		return
	}
	to, err := time.Parse(dateLayout, c.DefaultQuery("to", now.Format(dateLayout)))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "to must be a date (YYYY-MM-DD)"})
		return
	}
	if to.Before(from) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "to is before from"})
		return
	}
	if to.Sub(from) > 366*24*time.Hour {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ask for at most 366 days at a time"})
		return
	}
	rows, unrated, err := repo.VehicleUseByDepartment(c.Request.Context(), from, to)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"from": from.Format(dateLayout), "to": to.Format(dateLayout),
		"rows": rows, "totals": vehicleUseTotals(rows), "unrated": unrated,
	})
}

// vehicleUseTotals sums the rows per currency, in first-seen order.
func vehicleUseTotals(rows []store.VehicleUseRow) []vehicleUseTotal {
	out := []vehicleUseTotal{}
	at := map[string]int{}
	for _, r := range rows {
		i, ok := at[r.Currency]
		if !ok {
			i = len(out)
			at[r.Currency] = i
			out = append(out, vehicleUseTotal{Currency: r.Currency})
		}
		out[i].Trips += r.Trips
		out[i].Km += r.Km
		out[i].Days += r.Days
		out[i].Cost += r.Cost
	}
	return out
}
