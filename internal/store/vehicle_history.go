package store

import (
	"context"

	"github.com/google/uuid"
)

// vehicleHistoryTables are the records that make a vehicle part of the
// fleet's history. Other services learn about a vehicle only through these
// (fuel requests and records reach procurement and finance, trips and
// journeys reach DMS), so a vehicle with none of them is referenced nowhere
// and may be deleted; one with any of them is disposed of instead.
// Configuration that goes with the vehicle (PM schedules, device bindings,
// geofence and overspeed state, driver pairing) is not history.
var vehicleHistoryTables = []struct{ table, column, noun string }{
	{"fuel_records", "vehicle_id", "fuel records"},
	{"fuel_requests", "vehicle_id", "fuel requests"},
	{"fuel_events", "vehicle_id", "fuel events"},
	{"trips", "vehicle_id", "trips"},
	{"jmps", "vehicle_id", "journeys"},
	{"maintenance_items", "vehicle_id", "maintenance records"},
	{"vehicle_inspections", "vehicle_id", "inspections"},
	{"safety_events", "vehicle_id", "safety events"},
	{"compliance_items", "vehicle_id", "compliance documents"},
	{"tyres", "vehicle_id", "tyres"},
	{"service_requests", "assigned_vehicle_id", "service requests"},
}

// VehicleHistory names the kinds of history a vehicle has, empty when it has
// none. An id that is not a UUID has no history (and no row).
func (r *Repository) VehicleHistory(ctx context.Context, vehicleID string) ([]string, error) {
	id, err := uuid.Parse(vehicleID)
	if err != nil {
		return nil, nil
	}
	var found []string
	for _, t := range vehicleHistoryTables {
		var exists bool
		// Table and column names come from the fixed list above, never from input.
		if err := r.pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM `+t.table+` WHERE `+t.column+` = $1)`, id).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			found = append(found, t.noun)
		}
	}
	return found, nil
}
