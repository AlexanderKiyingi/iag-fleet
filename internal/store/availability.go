package store

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/iag/fleet-tool/backend/internal/models"
)

// Vehicle availability (0073): for a date range and a team, which vehicles may
// that team book, and why not when it may not. Every app's vehicle picker reads
// this, and a trip is checked against it when it is saved.
//
// A vehicle is BLOCKED for everyone when it is
//   - retired     its lifecycle is not Active (sold, scrapped, written off);
//   - not roadworthy  status maintenance/offline, or mech status grounded /
//                 out-of-service (the same rule the request /assign uses);
//   - in the workshop  a work order in progress, or one scheduled or overdue
//                 on a day in the range.
//
// It is NOT IN YOUR POOL when
//   - team logistics / distribution / other: it is not in an open pool of
//     that team for the whole range;
//   - team fleet: it is in another team's pool on any day of the range.
//     Fleet's own trips use vehicles nobody else holds.
//
// WARNINGS never block: service due or overdue (decision V5), and other trips
// already booked on it in the range (a vehicle runs several trips a day).

// Reason codes. Stable: the apps show their own words for them.
const (
	ReasonRetired       = "retired"
	ReasonNotRoadworthy = "not_roadworthy"
	ReasonInWorkshop    = "in_workshop"
	ReasonNotInPool     = "not_in_pool"
	ReasonOtherPool     = "in_other_pool"
	WarnServiceDue      = "service_due"
	WarnHasTrips        = "has_trips"
)

// PoolRef names the pool a vehicle is in during the range.
type PoolRef struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Team     string `json:"team"`
	Area     string `json:"area,omitempty"`
	StartsOn string `json:"startsOn"`
	EndsOn   string `json:"endsOn,omitempty"`
}

// VehicleAvailability is one vehicle's answer for a team and range.
type VehicleAvailability struct {
	VehicleID    string   `json:"vehicleId"`
	Plate        string   `json:"plate"`
	Type         string   `json:"type,omitempty"`
	VehicleClass string   `json:"vehicleClass,omitempty"`
	Capacity     string   `json:"capacity,omitempty"`
	Available    bool     `json:"available"`
	Blocked      []string `json:"blocked"`
	Warnings     []string `json:"warnings"`
	// Words for the reasons above, for an app that shows them as they are.
	Reasons []string `json:"reasons"`
	Pool    *PoolRef `json:"pool,omitempty"`
	// Trips already booked on the vehicle in the range (not completed or cancelled).
	Trips int `json:"trips"`
}

// vehicleFacts is what the decision needs about one vehicle; gathered by
// VehicleAvailability and CheckVehicleForTrip, decided by decideAvailability.
type vehicleFacts struct {
	Vehicle    models.Vehicle
	WorkOrders int
	ServiceDue bool
	Trips      int
	// Pools the vehicle is in on some day of the range (open pools only).
	Pools []poolSpan
}

type poolSpan struct {
	PoolRef
	MemberStarts time.Time
	MemberEnds   *time.Time
}

// covers reports whether the membership covers every day of [from, to].
func (p poolSpan) covers(from, to time.Time) bool {
	if p.MemberStarts.After(from) {
		return false
	}
	return p.MemberEnds == nil || !p.MemberEnds.Before(to)
}

func vehicleRetired(v models.Vehicle) bool {
	s := strings.ToLower(strings.TrimSpace(v.LifecycleState))
	return s != "" && s != "active"
}

func vehicleNotRoadworthy(v models.Vehicle) bool {
	switch v.Status {
	case "offline", "maintenance":
		return true
	}
	switch v.MechStatus {
	case "grounded", "out-of-service":
		return true
	}
	return false
}

// decideAvailability is the rule. Pure, so it is tested without a database.
func decideAvailability(team string, from, to time.Time, f vehicleFacts) VehicleAvailability {
	v := f.Vehicle
	out := VehicleAvailability{
		VehicleID: v.ID, Plate: v.Plate, Type: v.Type, VehicleClass: v.VehicleClass,
		Capacity: v.Capacity, Trips: f.Trips,
		Blocked: []string{}, Warnings: []string{}, Reasons: []string{},
	}
	block := func(code, words string) {
		out.Blocked = append(out.Blocked, code)
		out.Reasons = append(out.Reasons, words)
	}
	warn := func(code, words string) {
		out.Warnings = append(out.Warnings, code)
		out.Reasons = append(out.Reasons, words)
	}

	if vehicleRetired(v) {
		block(ReasonRetired, "retired ("+v.LifecycleState+")")
	}
	if vehicleNotRoadworthy(v) {
		state := v.Status
		if v.MechStatus == "grounded" || v.MechStatus == "out-of-service" {
			state = v.MechStatus
		}
		block(ReasonNotRoadworthy, "not roadworthy ("+state+")")
	}
	if f.WorkOrders > 0 {
		block(ReasonInWorkshop, "in the workshop")
	}

	// The pool it is in during the range, if any. One open pool per day is
	// enforced by the database, but a range can span two pools back to back;
	// the first one is reported.
	var mine *poolSpan
	for i := range f.Pools {
		p := f.Pools[i]
		if out.Pool == nil {
			ref := p.PoolRef
			out.Pool = &ref
		}
		if p.Team == team && mine == nil {
			mine = &f.Pools[i]
			ref := p.PoolRef
			out.Pool = &ref
		}
	}

	switch team {
	case "fleet", "":
		for _, p := range f.Pools {
			if p.Team != "fleet" {
				block(ReasonOtherPool, fmt.Sprintf("in %s's pool %q", p.Team, p.Name))
				break
			}
		}
	default:
		if mine == nil || !mine.covers(from, to) {
			if len(f.Pools) > 0 && (mine == nil) {
				block(ReasonOtherPool, fmt.Sprintf("in %s's pool %q", f.Pools[0].Team, f.Pools[0].Name))
			} else {
				block(ReasonNotInPool, "not in your pool for these dates")
			}
		}
	}

	if f.ServiceDue {
		warn(WarnServiceDue, "service due")
	}
	if f.Trips > 0 {
		warn(WarnHasTrips, fmt.Sprintf("%d other trip(s) booked", f.Trips))
	}
	out.Available = len(out.Blocked) == 0
	return out
}

// VehicleAvailability answers for every vehicle, for team over [from, to]
// (dates, inclusive). Retired vehicles are left out of the list: nobody picks
// them. vehicleID narrows the answer to one vehicle when not empty.
func (r *Repository) VehicleAvailability(ctx context.Context, team string, from, to time.Time, vehicleID string) ([]VehicleAvailability, error) {
	facts, err := r.vehicleFactsFor(ctx, from, to, vehicleID)
	if err != nil {
		return nil, err
	}
	out := make([]VehicleAvailability, 0, len(facts))
	for _, f := range facts {
		if vehicleID == "" && vehicleRetired(f.Vehicle) {
			continue
		}
		out = append(out, decideAvailability(team, from, to, f))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Available != out[j].Available {
			return out[i].Available
		}
		return out[i].Plate < out[j].Plate
	})
	return out, nil
}

func (r *Repository) vehicleFactsFor(ctx context.Context, from, to time.Time, vehicleID string) ([]vehicleFacts, error) {
	var vehicles []models.Vehicle
	if vehicleID != "" {
		v, err := r.Vehicles.Get(ctx, vehicleID)
		if err != nil {
			return nil, err
		}
		vehicles = []models.Vehicle{v}
	} else {
		var err error
		if vehicles, err = r.Vehicles.List(ctx); err != nil {
			return nil, err
		}
	}
	byID := make(map[string]*vehicleFacts, len(vehicles))
	order := make([]string, 0, len(vehicles))
	for _, v := range vehicles {
		byID[v.ID] = &vehicleFacts{Vehicle: v}
		order = append(order, v.ID)
	}
	fromS, toS := from.Format("2006-01-02"), to.Format("2006-01-02")

	// Work orders that keep the vehicle in the workshop during the range.
	rows, err := r.pool.Query(ctx, `
		SELECT vehicle_id::text, count(*)
		  FROM maintenance_items
		 WHERE vehicle_id IS NOT NULL
		   AND (status = 'in-progress'
		        OR (status IN ('scheduled', 'overdue') AND date BETWEEN $1::date AND $2::date))
		 GROUP BY 1`, fromS, toS)
	if err != nil {
		return nil, fmt.Errorf("availability: work orders: %w", err)
	}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return nil, err
		}
		if f := byID[id]; f != nil {
			f.WorkOrders = n
		}
	}
	rows.Close()

	// Trips already booked in the range.
	rows, err = r.pool.Query(ctx, `
		SELECT vehicle_id::text, count(*)
		  FROM trips
		 WHERE date BETWEEN $1::date AND $2::date
		   AND lower(status) NOT IN ('completed', 'cancelled')
		 GROUP BY 1`, fromS, toS)
	if err != nil {
		return nil, fmt.Errorf("availability: trips: %w", err)
	}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return nil, err
		}
		if f := byID[id]; f != nil {
			f.Trips = n
		}
	}
	rows.Close()

	// Open pools the vehicle is in on some day of the range.
	rows, err = r.pool.Query(ctx, `
		SELECT m.vehicle_id::text, p.id::text, p.name, p.team, p.area,
		       p.starts_on::text, COALESCE(p.ends_on::text, ''),
		       m.starts_on, m.ends_on
		  FROM vehicle_pool_members m
		  JOIN vehicle_pools p ON p.id = m.pool_id
		 WHERE p.status = 'open'
		   AND m.starts_on <= $2::date AND (m.ends_on IS NULL OR m.ends_on >= $1::date)
		   AND p.starts_on <= $2::date AND (p.ends_on IS NULL OR p.ends_on >= $1::date)
		 ORDER BY m.starts_on`, fromS, toS)
	if err != nil {
		return nil, fmt.Errorf("availability: pools: %w", err)
	}
	for rows.Next() {
		var vid string
		var ps poolSpan
		var mEnds *time.Time
		if err := rows.Scan(&vid, &ps.ID, &ps.Name, &ps.Team, &ps.Area, &ps.StartsOn, &ps.EndsOn, &ps.MemberStarts, &mEnds); err != nil {
			rows.Close()
			return nil, err
		}
		ps.MemberEnds = mEnds
		if f := byID[vid]; f != nil {
			f.Pools = append(f.Pools, ps)
		}
	}
	rows.Close()

	// Service due or overdue (warn only).
	if due, err := r.ListDuePMSchedules(ctx, 0, 0); err == nil {
		for _, d := range due {
			if f := byID[d.Schedule.VehicleID]; f != nil {
				f.ServiceDue = true
			}
		}
	}

	out := make([]vehicleFacts, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out, nil
}

// TripVehicleCheck is the answer for one trip's vehicle on its date.
type TripVehicleCheck struct {
	Availability VehicleAvailability
	// PoolID names a pool the vehicle is NOT in on that date (or a closed or
	// unknown pool), when the trip gave one.
	PoolMismatch bool
}

// CheckVehicleForTrip decides whether a trip may use vehicleID on date. With a
// poolID the vehicle must be in that open pool on that date and the answer is
// for the pool's team; without one the answer is for Fleet's own trips.
func (r *Repository) CheckVehicleForTrip(ctx context.Context, vehicleID string, date time.Time, poolID string) (TripVehicleCheck, error) {
	team := "fleet"
	if poolID != "" {
		p, err := r.VehiclePools.Get(ctx, poolID)
		if err != nil {
			return TripVehicleCheck{PoolMismatch: true}, nil
		}
		if p.Status != "open" {
			return TripVehicleCheck{PoolMismatch: true}, nil
		}
		team = p.Team
	}
	list, err := r.VehicleAvailability(ctx, team, date, date, vehicleID)
	if err != nil {
		return TripVehicleCheck{}, err
	}
	if len(list) == 0 {
		return TripVehicleCheck{}, ErrNotFound
	}
	check := TripVehicleCheck{Availability: list[0]}
	if poolID != "" && (list[0].Pool == nil || list[0].Pool.ID != poolID) {
		check.PoolMismatch = true
	}
	return check, nil
}
