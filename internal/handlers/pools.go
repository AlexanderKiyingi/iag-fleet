package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
)

// Vehicle pools and availability (0073).
//
// Fleet owns the vehicles. It gives each team (Logistics, Distribution) a pool
// of vehicles for a period; the team books freely inside it. Every app's
// vehicle picker reads GET /api/vehicle-availability, and every trip saved for
// a day from today on is checked against the same rule:
//
//   - a vehicle that is retired, not roadworthy or in the workshop is refused;
//   - a trip naming a pool must use a vehicle in that pool on that day;
//   - a trip without a pool (Fleet's own) may not take a vehicle in another
//     team's pool.
//
// A Fleet planner holding override_vehicle_availability may book anyway by
// giving availabilityOverride (why); it is kept on the trip and in the audit
// log. Past trips are records of what happened and are not checked.

var (
	errVehicleUnavailable = errors.New("vehicle not available")
	errInvalidPool        = errors.New("invalid vehicle pool")
	errInvalidRequestSrc  = errors.New("invalid vehicle request")
)

const dateLayout = "2006-01-02"

// RegisterPools wires pools, pool members and the availability read.
func RegisterPools(api *gin.RouterGroup, repo *store.Repository) {
	(&Resource[models.VehiclePool, *models.VehiclePool]{
		Repo: repo, Collection: repo.VehiclePools, Entity: "vehicle_pool", IDPrefix: "VPL",
		BeforeCreate: validatePool,
		BeforeUpdate: validatePool,
	}).Register(api, "/vehicle-pools")

	(&Resource[models.VehiclePoolMember, *models.VehiclePoolMember]{
		Repo: repo, Collection: repo.VehiclePoolMembers, Entity: "vehicle_pool_member", IDPrefix: "VPM",
		BeforeCreate: func(c *gin.Context, m *models.VehiclePoolMember) error { return validatePoolMember(c, repo, m) },
		BeforeUpdate: func(c *gin.Context, m *models.VehiclePoolMember) error { return validatePoolMember(c, repo, m) },
	}).Register(api, "/vehicle-pool-members")

	api.GET("/vehicle-availability",
		auth.RequireAnyPerm("view_vehicle_availability", "view_vehicle"),
		func(c *gin.Context) { vehicleAvailability(c, repo) })
}

func validatePool(_ *gin.Context, p *models.VehiclePool) error {
	p.Name = strings.TrimSpace(p.Name)
	p.Team = strings.ToLower(strings.TrimSpace(p.Team))
	p.Status = strings.ToLower(strings.TrimSpace(p.Status))
	if p.Status == "" {
		p.Status = "open"
	}
	switch {
	case p.Name == "":
		return fmt.Errorf("%w: name — a pool needs a name", errInvalidPool)
	case !containsString(models.PoolTeams, p.Team):
		return fmt.Errorf("%w: team must be one of %s", errInvalidPool, strings.Join(models.PoolTeams, ", "))
	case p.Status != "open" && p.Status != "closed":
		return fmt.Errorf("%w: status must be open or closed", errInvalidPool)
	case p.StartsOn == "":
		return fmt.Errorf("%w: startsOn — a pool needs a start date", errInvalidPool)
	case p.EndsOn != "" && p.EndsOn < p.StartsOn:
		return fmt.Errorf("%w: endsOn is before startsOn", errInvalidPool)
	}
	return nil
}

func validatePoolMember(c *gin.Context, repo *store.Repository, m *models.VehiclePoolMember) error {
	ctx := c.Request.Context()
	if strings.TrimSpace(m.PoolID) == "" {
		return fmt.Errorf("%w: poolId — which pool", errInvalidPool)
	}
	if strings.TrimSpace(m.VehicleID) == "" {
		return fmt.Errorf("%w: vehicleId — which vehicle", errInvalidPool)
	}
	pool, err := repo.VehiclePools.Get(ctx, m.PoolID)
	if err != nil {
		return fmt.Errorf("%w: pool not found", errInvalidPool)
	}
	if pool.Status != "open" {
		return fmt.Errorf("%w: pool %q is closed", errInvalidPool, pool.Name)
	}
	v, err := repo.Vehicles.Get(ctx, m.VehicleID)
	if err != nil {
		return fmt.Errorf("%w: vehicle not found", errInvalidPool)
	}
	if s := strings.ToLower(strings.TrimSpace(v.LifecycleState)); s != "" && s != "active" {
		return fmt.Errorf("%w: %s is %s", errInvalidPool, v.Plate, v.LifecycleState)
	}
	// The member's dates default to the pool's and must sit inside them.
	if m.StartsOn == "" {
		m.StartsOn = pool.StartsOn
	}
	if m.EndsOn == "" {
		m.EndsOn = pool.EndsOn
	}
	if m.StartsOn < pool.StartsOn || (pool.EndsOn != "" && (m.EndsOn == "" || m.EndsOn > pool.EndsOn)) {
		return fmt.Errorf("%w: the vehicle's dates must be inside the pool's (%s to %s)", errInvalidPool, pool.StartsOn, orOpen(pool.EndsOn))
	}
	if m.EndsOn != "" && m.EndsOn < m.StartsOn {
		return fmt.Errorf("%w: endsOn is before startsOn", errInvalidPool)
	}
	return nil
}

func orOpen(d string) string {
	if d == "" {
		return "open-ended"
	}
	return d
}

// GET /api/vehicle-availability?team=&from=&to=&vehicleId=
//
// team: logistics | distribution | other | fleet (default fleet). from/to:
// dates, default today; at most 92 days apart.
func vehicleAvailability(c *gin.Context, repo *store.Repository) {
	team := strings.ToLower(strings.TrimSpace(c.DefaultQuery("team", "fleet")))
	if !containsString(models.PoolTeams, team) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "team must be one of " + strings.Join(models.PoolTeams, ", ")})
		return
	}
	today := time.Now().UTC().Format(dateLayout)
	from, err := time.Parse(dateLayout, c.DefaultQuery("from", today))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "from must be a date (YYYY-MM-DD)"})
		return
	}
	to, err := time.Parse(dateLayout, c.DefaultQuery("to", from.Format(dateLayout)))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "to must be a date (YYYY-MM-DD)"})
		return
	}
	if to.Before(from) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "to is before from"})
		return
	}
	if to.Sub(from) > 92*24*time.Hour {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ask for at most 92 days at a time"})
		return
	}
	items, err := repo.VehicleAvailability(c.Request.Context(), team, from, to, strings.TrimSpace(c.Query("vehicleId")))
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"team": team, "from": from.Format(dateLayout), "to": to.Format(dateLayout),
		"items": items, "total": len(items),
	})
}

// checkTripVehicle applies the availability rule to a trip being saved.
// before is nil on create.
func checkTripVehicle(c *gin.Context, repo *store.Repository, t *models.Trip, before *models.Trip) error {
	if before != nil && before.VehicleID == t.VehicleID && before.Date == t.Date &&
		before.PoolID == t.PoolID && before.AvailabilityOverride == t.AvailabilityOverride {
		return nil // nothing the rule looks at changed
	}
	st := strings.ToLower(strings.TrimSpace(t.Status))
	if st == "completed" || st == "cancelled" {
		return nil
	}
	date, err := time.Parse(dateLayout, firstDate(t.Date))
	if err != nil {
		return nil // RequireTripRefs / the column cast own date validity
	}
	today, _ := time.Parse(dateLayout, time.Now().UTC().Format(dateLayout))
	if date.Before(today) {
		return nil // a record of a past trip, not a booking
	}

	t.AvailabilityOverride = strings.TrimSpace(t.AvailabilityOverride)
	if t.AvailabilityOverride != "" && !auth.HasPerm(c, "override_vehicle_availability") {
		return fmt.Errorf("%w: only a Fleet planner may book a vehicle that is not free", errVehicleUnavailable)
	}

	check, err := repo.CheckVehicleForTrip(c.Request.Context(), t.VehicleID, date, t.PoolID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("%w: vehicle not found", errVehicleNotFound)
		}
		return err
	}
	plate := check.Availability.Plate
	if plate == "" {
		plate = "the vehicle"
	}
	if check.PoolMismatch {
		// A pool booking is never overridden: book it as Fleet's own trip instead.
		return fmt.Errorf("%w: %s is not in that pool on %s", errVehicleUnavailable, plate, date.Format(dateLayout))
	}
	if check.Availability.Available {
		return nil
	}
	if t.AvailabilityOverride != "" && t.PoolID == "" {
		repo.LogBest(c.Request.Context(), "override_availability", "trip", t.ID,
			plate+": "+strings.Join(check.Availability.Reasons, "; ")+" — "+t.AvailabilityOverride, currentUser(c, repo))
		return nil
	}
	// Blocks are listed before warnings, so the first reasons are the blocks.
	blocked := check.Availability.Reasons[:len(check.Availability.Blocked)]
	return fmt.Errorf("%w: %s on %s: %s", errVehicleUnavailable, plate, date.Format(dateLayout), strings.Join(blocked, "; "))
}

// firstDate trims a timestamp to its date part.
func firstDate(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 10 {
		return s[:10]
	}
	return s
}

// validateRequestSource checks the 0073 fields on a vehicle request.
func validateRequestSource(r *models.ServiceRequest) error {
	r.SourceApp = strings.ToLower(strings.TrimSpace(r.SourceApp))
	r.SourceRef = strings.TrimSpace(r.SourceRef)
	r.TripKind = strings.ToLower(strings.TrimSpace(r.TripKind))
	if r.SourceApp != "" && !containsString(models.RequestSourceApps, r.SourceApp) {
		return fmt.Errorf("%w: sourceApp must be one of %s", errInvalidRequestSrc, strings.Join(models.RequestSourceApps, ", "))
	}
	if r.SourceApp != "" && r.SourceApp != "fleet" && r.SourceRef == "" {
		return fmt.Errorf("%w: sourceRef — the asking record's number", errInvalidRequestSrc)
	}
	if r.TripKind != "" && !containsString(TripKinds, r.TripKind) {
		return fmt.Errorf("%w: tripKind must be one of %s", errInvalidRequestSrc, strings.Join(TripKinds, ", "))
	}
	if r.WeightKg != nil && *r.WeightKg < 0 {
		return fmt.Errorf("%w: weightKg cannot be negative", errInvalidRequestSrc)
	}
	return nil
}
